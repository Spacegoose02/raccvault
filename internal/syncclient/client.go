// Package syncclient is the engine of raccvault-sync: it keeps a local
// folder and a RaccVault folder in step, in both directions.
package syncclient

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Client talks to a RaccVault server with an API token.
type Client struct {
	Server string
	Token  string
	HTTP   *http.Client
	Agent  string
}

type apiError struct {
	Status int
	Msg    string
}

func (e *apiError) Error() string { return fmt.Sprintf("server said %d: %s", e.Status, e.Msg) }

// IsNotFound reports whether err is a 404 from the server.
func IsNotFound(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

// IsUnauthorized reports whether the server no longer accepts the token.
func IsUnauthorized(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == http.StatusUnauthorized
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader, hdr map[string]string, out any) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.Server, "/")+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	ua := c.Agent
	if ua == "" {
		ua = "raccvault-sync"
	}
	req.Header.Set("User-Agent", ua)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 0}
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		var e struct{ Error string }
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		json.Unmarshal(b, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(b))
		}
		return res, &apiError{res.StatusCode, e.Error}
	}
	if out != nil {
		defer res.Body.Close()
		return res, json.NewDecoder(res.Body).Decode(out)
	}
	return res, nil
}

func (c *Client) json(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	hdr := map[string]string{}
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
		hdr["Content-Type"] = "application/json"
	}
	res, err := c.do(ctx, method, path, body, hdr, out)
	if err == nil && out == nil && res != nil {
		res.Body.Close()
	}
	return err
}

// Me checks the token and returns the username.
func (c *Client) Me(ctx context.Context) (string, error) {
	var me struct {
		User struct{ Username string } `json:"user"`
	}
	err := c.json(ctx, "GET", "/api/me", nil, &me)
	return me.User.Username, err
}

// Folder finds or creates path (with /) under parent ("" = top level).
func (c *Client) Folder(ctx context.Context, parent, path string) (string, error) {
	var out struct{ ID string }
	err := c.json(ctx, "POST", "/api/sync/folder", map[string]string{"parent_id": parent, "path": path}, &out)
	return out.ID, err
}

// RemoveFolder moves the folder at path under parent to the server's trash
// if it's empty.
func (c *Client) RemoveFolder(ctx context.Context, parent, path string) error {
	return c.json(ctx, "POST", "/api/sync/remove-folder", map[string]string{"parent_id": parent, "path": path}, nil)
}

// Folders lists the paths (with /) of all the user's folders.
func (c *Client) Folders(ctx context.Context) ([]string, error) {
	var list []struct {
		ID       string  `json:"id"`
		ParentID *string `json:"parent_id"`
		Name     string  `json:"name"`
	}
	if err := c.json(ctx, "GET", "/api/folders", nil, &list); err != nil {
		return nil, err
	}
	at := map[string]int{}
	for i, d := range list {
		at[d.ID] = i
	}
	paths := make([]string, 0, len(list))
next:
	for _, d := range list {
		p := d.Name
		for depth := 0; d.ParentID != nil; depth++ {
			i, ok := at[*d.ParentID]
			if !ok || depth > len(list) {
				continue next // inside a folder that's in the trash
			}
			d = list[i]
			p = d.Name + "/" + p
		}
		paths = append(paths, p)
	}
	sort.Slice(paths, func(i, j int) bool { return strings.ToLower(paths[i]) < strings.ToLower(paths[j]) })
	return paths, nil
}

type RemoteFile struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	Version int64  `json:"version"`
}

type Tree struct {
	Files   []RemoteFile `json:"files"`
	Folders []string     `json:"folders"`
}

func (c *Client) Tree(ctx context.Context, folder string) (*Tree, error) {
	var t Tree
	err := c.json(ctx, "GET", "/api/sync/tree?folder="+url.QueryEscape(folder), nil, &t)
	return &t, err
}

// Upload sends a local file with the resumable chunked protocol.
func (c *Client) Upload(ctx context.Context, local, name, folder string) (*RemoteFile, error) {
	fh, err := os.Open(local)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return nil, err
	}
	var up struct {
		ID         string `json:"id"`
		ChunkBytes int64  `json:"chunk_bytes"`
	}
	if err := c.json(ctx, "POST", "/api/uploads", map[string]any{"name": name, "size": st.Size(), "folder_id": folder}, &up); err != nil {
		return nil, err
	}
	chunk := up.ChunkBytes
	if chunk <= 0 {
		chunk = 16 << 20
	}
	var off int64
	retries := 0
	for {
		n := min(chunk, st.Size()-off)
		res, err := c.do(ctx, "PATCH", "/api/uploads/"+up.ID, io.NewSectionReader(fh, off, n),
			map[string]string{"Upload-Offset": strconv.FormatInt(off, 10), "Content-Type": "application/offset+octet-stream"}, nil)
		if err != nil {
			var ae *apiError
			if ctx.Err() != nil || (errors.As(err, &ae) && ae.Status != http.StatusConflict && ae.Status < 500) || retries >= 5 {
				c.json(context.Background(), "DELETE", "/api/uploads/"+up.ID, nil, nil)
				return nil, err
			}
			retries++
			time.Sleep(time.Duration(retries) * time.Second)
			// Ask the server where to resume.
			hr, herr := c.do(ctx, "HEAD", "/api/uploads/"+up.ID, nil, nil, nil)
			if herr == nil {
				off, _ = strconv.ParseInt(hr.Header.Get("Upload-Offset"), 10, 64)
				hr.Body.Close()
			}
			continue
		}
		if res.StatusCode == http.StatusCreated {
			defer res.Body.Close()
			var f RemoteFile
			return &f, json.NewDecoder(res.Body).Decode(&f)
		}
		res.Body.Close()
		off, _ = strconv.ParseInt(res.Header.Get("Upload-Offset"), 10, 64)
		retries = 0
	}
}

// Link adds a file from content the account already stores (no upload).
func (c *Client) Link(ctx context.Context, sha, name, folder string) (*RemoteFile, error) {
	var f RemoteFile
	err := c.json(ctx, "POST", "/api/sync/link", map[string]string{"sha256": sha, "name": name, "folder_id": folder}, &f)
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// Download writes a remote file to dest (via a temp file) and checks its hash.
func (c *Client) Download(ctx context.Context, id, wantSHA, dest, tmpDir string) error {
	res, err := c.do(ctx, "GET", "/api/files/"+url.PathEscape(id)+"/download", nil, nil, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	tmp, err := os.CreateTemp(tmpDir, "dl-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), res.Body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); wantSHA != "" && got != wantSHA {
		return fmt.Errorf("download of %s was corrupted (hash mismatch)", dest)
	}
	return replaceFile(tmp.Name(), dest)
}

// Trash moves a remote file to the server's trash.
func (c *Client) Trash(ctx context.Context, id string) error {
	err := c.json(ctx, "DELETE", "/api/files/"+url.PathEscape(id), nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}
