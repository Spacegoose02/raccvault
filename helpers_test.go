package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Test harness: every test gets its own data directory, database and HTTP
// server, so tests can run in parallel and never share state.

const (
	testAdmin     = "admin"
	testAdminPass = "admin-pass-123"
)

type testEnv struct {
	t   *testing.T
	app *App
	srv *httptest.Server
	dir string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	t.Setenv("FORCE_PASSWORD_LOGIN", "")
	dir := t.TempDir()
	for _, d := range []string{"blobs", "thumbs", "tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	store, err := openStore(filepath.Join(dir, "raccvault.db"))
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	if err := store.ensureAdmin(testAdmin, testAdminPass); err != nil {
		t.Fatalf("ensureAdmin: %v", err)
	}
	cfg := Config{
		DataDir:         dir,
		AdminUser:       testAdmin,
		ChunkBytes:      64 << 10,
		TrashDays:       30,
		SessionTTL:      time.Hour,
		CleanupInterval: time.Hour,
	}
	app, err := newApp(cfg, store)
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	srv := httptest.NewServer(app.routes())
	t.Cleanup(func() {
		srv.Close()
		store.Close()
	})
	return &testEnv{t: t, app: app, srv: srv, dir: dir}
}

// client is a browser-like HTTP client with its own cookie jar.
type client struct {
	env    *testEnv
	hc     *http.Client
	bearer string // API token instead of a session cookie
}

func (e *testEnv) anon() *client {
	jar, _ := cookiejar.New(nil)
	return &client{env: e, hc: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}}
}

func (e *testEnv) login(user, pass string) *client {
	e.t.Helper()
	c := e.anon()
	res := c.do("POST", "/api/login", map[string]string{"username": user, "password": pass})
	expectStatus(e.t, res, http.StatusOK)
	return c
}

func (e *testEnv) adminClient() *client { return e.login(testAdmin, testAdminPass) }

// newUser creates a regular account through the admin API and signs in as it.
func (e *testEnv) newUser(name string) *client {
	e.t.Helper()
	res := e.adminClient().do("POST", "/api/admin/users", map[string]any{"username": name, "password": name + "-password"})
	expectStatus(e.t, res, http.StatusCreated)
	return e.login(name, name+"-password")
}

type resp struct {
	*http.Response
	body []byte
}

func (r *resp) json(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("decode %s: %v (body %q)", r.Request.URL.Path, err, r.body)
	}
}

func (r *resp) str() string { return string(r.body) }

func (c *client) request(method, path string, body io.Reader, hdr map[string]string) *resp {
	c.env.t.Helper()
	req, err := http.NewRequest(method, c.env.srv.URL+path, body)
	if err != nil {
		c.env.t.Fatal(err)
	}
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	} else {
		req.Header.Set("X-Requested-With", "raccvault")
	}
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	res, err := c.hc.Do(req)
	if err != nil {
		c.env.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return &resp{Response: res, body: b}
}

// do sends v as JSON (nil sends no body).
func (c *client) do(method, path string, v any) *resp {
	c.env.t.Helper()
	var body io.Reader
	if v != nil {
		b, _ := json.Marshal(v)
		body = bytes.NewReader(b)
	}
	return c.request(method, path, body, map[string]string{"Content-Type": "application/json"})
}

func (c *client) get(path string) *resp { c.env.t.Helper(); return c.do("GET", path, nil) }

func expectStatus(t *testing.T, r *resp, want int) {
	t.Helper()
	if r.StatusCode != want {
		t.Fatalf("%s %s: status %d, want %d; body: %s", r.Request.Method, r.Request.URL.Path, r.StatusCode, want, r.body)
	}
}

// upload sends content through the chunked upload API in chunks of chunk
// bytes, the way the web UI does, and returns the resulting file.
func (c *client) upload(name string, content []byte, folderID string) *File {
	c.env.t.Helper()
	return c.uploadVia("/api/uploads", name, content, folderID, "")
}

func (c *client) uploadVia(base, name string, content []byte, folderID, uploader string) *File {
	t := c.env.t
	t.Helper()
	res := c.do("POST", base, map[string]any{"name": name, "size": len(content), "folder_id": folderID, "uploader": uploader})
	expectStatus(t, res, http.StatusCreated)
	var up struct {
		ID string `json:"id"`
	}
	res.json(t, &up)
	const chunk = 7000 // odd size so chunks never line up with buffers
	off := 0
	for {
		end := min(off+chunk, len(content))
		res = c.request("PATCH", base+"/"+up.ID, bytes.NewReader(content[off:end]),
			map[string]string{"Upload-Offset": strconv.Itoa(off), "Content-Type": "application/offset+octet-stream"})
		off = end
		if off >= len(content) {
			expectStatus(t, res, http.StatusCreated)
			var f File
			res.json(t, &f)
			return &f
		}
		expectStatus(t, res, http.StatusNoContent)
		if got := res.Header.Get("Upload-Offset"); got != strconv.Itoa(off) {
			t.Fatalf("Upload-Offset = %s, want %d", got, off)
		}
	}
}

func (c *client) mkdir(name, parent string) *Folder {
	c.env.t.Helper()
	res := c.do("POST", "/api/folders", map[string]string{"name": name, "parent_id": parent})
	expectStatus(c.env.t, res, http.StatusCreated)
	var d Folder
	res.json(c.env.t, &d)
	return &d
}

func (c *client) share(kind, id string, opts map[string]any) *Share {
	c.env.t.Helper()
	if opts == nil {
		opts = map[string]any{}
	}
	res := c.do("POST", "/api/"+kind+"/"+id+"/shares", opts)
	expectStatus(c.env.t, res, http.StatusCreated)
	var sh Share
	res.json(c.env.t, &sh)
	return &sh
}

type browseResult struct {
	Breadcrumbs []*Folder `json:"breadcrumbs"`
	Folders     []*Folder `json:"folders"`
	Files       []*File   `json:"files"`
}

func (c *client) browse(folder string) browseResult {
	c.env.t.Helper()
	res := c.get("/api/browse?folder=" + folder)
	expectStatus(c.env.t, res, http.StatusOK)
	var b browseResult
	res.json(c.env.t, &b)
	return b
}

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// payload returns n bytes of deterministic, non-repeating-looking content.
func payload(seed string, n int) []byte {
	var buf bytes.Buffer
	for i := 0; buf.Len() < n; i++ {
		fmt.Fprintf(&buf, "%s-%d;", seed, i)
	}
	return buf.Bytes()[:n]
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func countBlobs(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	filepath.WalkDir(filepath.Join(dir, "blobs"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

func names(files []*File) string {
	var out []string
	for _, f := range files {
		out = append(out, f.Name)
	}
	return strings.Join(out, ",")
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func stringsReader(s string) io.Reader { return strings.NewReader(s) }

func newServerFor(t *testing.T, app *App) *httptest.Server {
	srv := httptest.NewServer(app.routes())
	t.Cleanup(srv.Close)
	return srv
}

// TestMain silences the server's log output unless tests run with -v.
func TestMain(m *testing.M) {
	flag.Parse()
	if !testing.Verbose() {
		log.SetOutput(io.Discard)
	}
	os.Exit(m.Run())
}
