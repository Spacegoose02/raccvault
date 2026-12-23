package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// previewKind classifies a file for in-browser previews.
func previewKind(name, mt string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch {
	case ext == ".svg":
		return "text" // never render SVG inline: it can carry script
	case strings.HasPrefix(mt, "image/"):
		return "image"
	case strings.HasPrefix(mt, "video/"):
		return "video"
	case strings.HasPrefix(mt, "audio/"):
		return "audio"
	case mt == "application/pdf":
		return "pdf"
	case strings.HasPrefix(mt, "text/"):
		return "text"
	}
	switch ext {
	case ".txt", ".md", ".log", ".json", ".yaml", ".yml", ".toml", ".ini", ".conf", ".cfg", ".csv", ".tsv",
		".go", ".py", ".js", ".ts", ".tsx", ".jsx", ".sh", ".ps1", ".bat", ".rs", ".c", ".h", ".cpp", ".java",
		".kt", ".rb", ".php", ".sql", ".xml", ".html", ".css", ".env", ".dockerfile", ".gitignore", ".srt":
		return "text"
	}
	return ""
}

func detectMime(name string) string {
	mt := mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))
	if mt == "" {
		return "application/octet-stream"
	}
	return mt
}

func sanitizeName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == "/" || name == ".." {
		name = "file"
	}
	if len(name) > 255 {
		name = name[:255]
	}
	return name
}

// ---------- browse ----------

func (a *App) handleBrowse(w http.ResponseWriter, r *http.Request, u *User) {
	folderID := r.URL.Query().Get("folder")
	crumbs := []*Folder{}
	if folderID != "" {
		d, ok := a.ownedFolder(w, folderID, u)
		if !ok {
			return
		}
		if d.DeletedAt != nil {
			httpError(w, http.StatusNotFound, "folder is in the trash")
			return
		}
		chain, err := a.store.ancestors(folderID)
		if err != nil {
			serverError(w, err)
			return
		}
		crumbs = chain
	}
	sort, order := r.URL.Query().Get("sort"), r.URL.Query().Get("order")
	folders, err := a.store.listSubfolders(u.ID, folderID, sort, order)
	if err != nil {
		serverError(w, err)
		return
	}
	files, err := a.store.listFolderFiles(u.ID, folderID, sort, order)
	if err != nil {
		serverError(w, err)
		return
	}
	if err := a.store.attachPeopleTo(files, folders); err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"breadcrumbs": crumbs, "folders": folders, "files": files})
}

// ---------- owner file operations ----------

func (a *App) ownedFile(w http.ResponseWriter, r *http.Request, u *User) *File {
	f, err := a.store.getFile(r.PathValue("id"))
	if err != nil {
		serverError(w, err)
		return nil
	}
	if f == nil || (f.OwnerID != u.ID && !u.IsAdmin) {
		httpError(w, http.StatusNotFound, "file not found")
		return nil
	}
	return f
}

// destFolder validates an optional destination folder owned by u.
func (a *App) destFolder(w http.ResponseWriter, id string, u *User) (*string, bool) {
	if id == "" {
		return nil, true
	}
	d, ok := a.ownedFolder(w, id, u)
	if !ok {
		return nil, false
	}
	if d.DeletedAt != nil {
		httpError(w, http.StatusBadRequest, "destination folder is in the trash")
		return nil, false
	}
	return &d.ID, true
}

// handleUpload accepts classic multipart uploads (handy for curl and
// scripts). The web UI uses the chunked upload API instead.
func (a *App) handleUpload(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	hours, _ := strconv.ParseFloat(q.Get("expires_in_hours"), 64)
	expires, err := parseHours(hours)
	if err != nil {
		httpError(w, http.StatusBadRequest, "expires_in_hours must be a number of hours")
		return
	}
	folderID, ok := a.destFolder(w, q.Get("folder"), u)
	if !ok {
		return
	}
	if limit := a.settings().maxUploadBytes(); limit > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, limit+1<<20)
	}
	// The size is unknown (-1) when the client streams; the real total is
	// checked again below.
	if !a.checkQuota(w, u.ID, max(r.ContentLength, 0)) {
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		httpError(w, http.StatusBadRequest, "expected multipart/form-data")
		return
	}
	// Receive everything before storing anything, so a request that breaks
	// off halfway changes nothing.
	var parts []*stagedFile
	defer func() {
		for _, p := range parts {
			os.Remove(p.path) // no-op once stored
		}
	}()
	var size int64
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			uploadErr(w, err)
			return
		}
		if part.FormName() != "file" || part.FileName() == "" {
			part.Close()
			continue
		}
		p, err := a.stage(part, part.FileName())
		part.Close()
		if err != nil {
			uploadErr(w, err)
			return
		}
		parts = append(parts, p)
		size += p.size
	}
	if len(parts) == 0 {
		httpError(w, http.StatusBadRequest, "no file in upload (field name must be 'file')")
		return
	}
	if !a.checkQuota(w, u.ID, size) {
		return
	}
	var saved []*File
	for _, p := range parts {
		f, err := a.commitStaged(p, u.ID, folderID, expires, false)
		if err != nil {
			serverError(w, err)
			return
		}
		saved = append(saved, f)
	}
	var total int64
	for _, s := range saved {
		a.audit(r, u, "file.upload", s.Name, humanSize(s.Size))
		if !s.unchanged {
			total += s.Size
		}
	}
	a.alertQuota(u.ID, total)
	writeJSON(w, http.StatusCreated, saved)
}

func uploadErr(w http.ResponseWriter, err error) {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		httpError(w, http.StatusRequestEntityTooLarge, "file is larger than the upload limit")
		return
	}
	serverError(w, err)
}

// stagedFile is received content in a temp file, not yet part of anyone's files.
type stagedFile struct {
	path, name, sha string
	size            int64
}

// stage streams a reader to a temp file while hashing it. The caller removes
// the temp file if it doesn't commit it.
func (a *App) stage(src io.Reader, filename string) (*stagedFile, error) {
	tmp, err := os.CreateTemp(filepath.Join(a.cfg.DataDir, "tmp"), "stream-*")
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), src)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp.Name())
		return nil, err
	}
	return &stagedFile{path: tmp.Name(), name: sanitizeName(filename), sha: hex.EncodeToString(h.Sum(nil)), size: n}, nil
}

// commitStaged records staged content as a file. With keepBoth, a file that
// already has the name is left alone and the new one gets a free name.
func (a *App) commitStaged(p *stagedFile, ownerID int64, folderID *string, expires *int64, keepBoth bool) (*File, error) {
	defer os.Remove(p.path) // no-op after successful rename
	return a.commitFile(p.path, &File{ID: randomToken(12), OwnerID: ownerID, FolderID: folderID, Name: p.name, Size: p.size,
		SHA256: p.sha, Mime: detectMime(p.name), CreatedAt: now(), ExpiresAt: expires, keepBoth: keepBoth})
}

// saveStream stages a reader and records it in one go.
func (a *App) saveStream(src io.Reader, filename string, ownerID int64, folderID *string, expires *int64) (*File, error) {
	p, err := a.stage(src, filename)
	if err != nil {
		return nil, err
	}
	return a.commitStaged(p, ownerID, folderID, expires, false)
}

func (a *App) handleUpdateFile(w http.ResponseWriter, r *http.Request, u *User) {
	f := a.ownedFile(w, r, u)
	if f == nil {
		return
	}
	var body struct {
		Name     *string `json:"name"`
		FolderID *string `json:"folder_id"` // "" = root
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	name, folder := f.Name, f.FolderID
	if body.Name != nil {
		if !validName(*body.Name) {
			httpError(w, http.StatusBadRequest, "invalid name")
			return
		}
		name = strings.TrimSpace(*body.Name)
	}
	if body.FolderID != nil {
		var ok bool
		if folder, ok = a.destFolder(w, *body.FolderID, u); !ok {
			return
		}
	}
	a.blobs.mu.Lock()
	defer a.blobs.mu.Unlock()
	if name != f.Name || !sameFolder(folder, f.FolderID) {
		other, err := a.store.findSibling(f.OwnerID, folder, name)
		if err != nil {
			serverError(w, err)
			return
		}
		if other != nil && other.ID != f.ID {
			httpError(w, http.StatusConflict, "there's already a file called \""+name+"\" there")
			return
		}
	}
	if err := a.store.updateFile(f.ID, name, folder); err != nil {
		serverError(w, err)
		return
	}
	if name != f.Name {
		a.audit(r, u, "file.rename", f.Name, "to "+name)
	} else {
		a.audit(r, u, "file.move", f.Name, "")
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleTrashFile(w http.ResponseWriter, r *http.Request, u *User) {
	f := a.ownedFile(w, r, u)
	if f == nil {
		return
	}
	if err := a.store.trashFile(f.ID); err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "file.trash", f.Name, "")
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleOwnerDownload(w http.ResponseWriter, r *http.Request, u *User) {
	if f := a.ownedFile(w, r, u); f != nil {
		if rng := r.Header.Get("Range"); rng == "" || strings.HasPrefix(rng, "bytes=0-") {
			a.audit(r, u, "file.download", f.Name, "")
		}
		a.serveFile(w, r, f, false)
	}
}

func (a *App) handleOwnerPreview(w http.ResponseWriter, r *http.Request, u *User) {
	if f := a.ownedFile(w, r, u); f != nil {
		a.serveFile(w, r, f, true)
	}
}

// openContent opens a file's bytes: its blob, or the file on disk for
// library files.
func (a *App) openContent(f *File) (*os.File, error) {
	if f.diskPath != "" {
		return os.Open(f.diskPath)
	}
	return os.Open(a.blobPath(f.SHA256))
}

// serveFile sends a file as a download, or inline for previews. Inline
// responses are sandboxed so an uploaded HTML/SVG file can never run script
// on this origin.
func (a *App) serveFile(w http.ResponseWriter, r *http.Request, f *File, inline bool) {
	if f.Scan == "infected" {
		httpError(w, http.StatusForbidden, "this file was flagged by the malware scanner ("+f.ScanInfo+") and is blocked")
		return
	}
	fh, err := a.openContent(f)
	if err != nil {
		serverError(w, err)
		return
	}
	defer fh.Close()
	h := w.Header()
	if f.SHA256 != "" {
		h.Set("X-Checksum-SHA256", f.SHA256)
	}
	if inline && f.Preview != "" {
		ct := f.Mime
		if f.Preview == "text" {
			ct = "text/plain; charset=utf-8"
		}
		h.Set("Content-Type", ct)
		h.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": f.Name}))
		if f.Preview == "pdf" {
			// Browser PDF viewers break under a sandbox CSP; PDFs can't run
			// script on our origin anyway.
			h.Del("Content-Security-Policy")
		} else {
			h.Set("Content-Security-Policy", "sandbox; default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'")
		}
		h.Set("X-Frame-Options", "SAMEORIGIN")
	} else {
		h.Set("Content-Type", f.Mime)
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.Name}))
	}
	http.ServeContent(w, r, "", time.Unix(f.CreatedAt, 0), fh)
}
