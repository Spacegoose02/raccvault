package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/net/webdav"
)

// WebDAV access at /dav/: mount your RaccVault files as a network drive
// (Windows "Map network drive", macOS Finder "Connect to Server", Linux file
// managers, rclone, phone file apps). Sign in with your username and an API
// token (or your password if you don't use two-factor sign-in). Read-only
// tokens give a read-only drive.

const davPrefix = "/dav"

type davUserKey struct{}

type davUser struct {
	u        *User
	readOnly bool
	failed   int // status to report when storing an upload fails (0 = the default)
}

// davWriter reports why it refused an upload here, because the webdav
// package answers every write error with 405.
type davResponse struct {
	http.ResponseWriter
	du *davUser
}

func (w davResponse) WriteHeader(code int) {
	if code >= 400 && w.du.failed != 0 {
		code = w.du.failed
	}
	w.ResponseWriter.WriteHeader(code)
}

var (
	errDavQuota      = errors.New("not enough storage left")
	errDavIncomplete = errors.New("upload didn't finish")
)

func (a *App) davHandler() http.Handler {
	h := &webdav.Handler{
		Prefix:     davPrefix,
		FileSystem: &davFS{a: a},
		LockSystem: webdav.NewMemLS(),
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		du := a.davAuth(r)
		if du == nil {
			w.Header().Set("WWW-Authenticate", `Basic realm="RaccVault", charset="UTF-8"`)
			http.Error(w, "sign in with your username and an API token", http.StatusUnauthorized)
			return
		}
		switch r.Method {
		case "GET", "HEAD", "OPTIONS", "PROPFIND":
		default:
			if du.readOnly {
				http.Error(w, "this token is read-only", http.StatusForbidden)
				return
			}
		}
		if r.Method == "PUT" {
			if max := a.settings().maxUploadBytes(); max > 0 {
				if r.ContentLength > max {
					http.Error(w, "file is larger than the upload limit", http.StatusRequestEntityTooLarge)
					return
				}
				r.Body = http.MaxBytesReader(w, r.Body, max)
			}
			if r.ContentLength > 0 {
				used, _ := a.store.usedBytes(du.u.ID)
				if q := a.quotaBytes(du.u); q > 0 && used+r.ContentLength > q {
					http.Error(w, "not enough storage left", http.StatusInsufficientStorage)
					return
				}
			}
		}
		h.ServeHTTP(davResponse{w, du}, r.WithContext(context.WithValue(r.Context(), davUserKey{}, du)))
	})
}

// davAuth checks Basic credentials: username plus an API token, or the
// account password when the account doesn't use 2FA. File managers send
// credentials with every request, so good ones are remembered briefly
// (only failures count towards the rate limit).
func (a *App) davAuth(r *http.Request) *davUser {
	name, secret, ok := r.BasicAuth()
	if !ok || name == "" || secret == "" {
		return nil
	}
	key := "dav:" + clientIP(r)
	if a.limiter.blocked(key) {
		return nil
	}
	if strings.HasPrefix(secret, tokenPrefix) { // cheap to check, and revocation takes effect at once
		du := a.davCheck(name, secret)
		if du == nil {
			a.limiter.allow(key)
		}
		return du
	}
	sum := sha256.Sum256([]byte(strings.ToLower(name) + "\x00" + secret))
	cacheKey := hex.EncodeToString(sum[:])
	a.davMu.Lock()
	c, hit := a.davCache[cacheKey]
	a.davMu.Unlock()
	if hit && time.Since(c.at) < 2*time.Minute {
		if u, err := a.store.getUser(c.id); err == nil && u != nil && !u.Disabled {
			return &davUser{u: u, readOnly: c.readOnly}
		}
	}
	du := a.davCheck(name, secret)
	if du == nil {
		a.limiter.allow(key)
		return nil
	}
	a.davMu.Lock()
	if a.davCache == nil || len(a.davCache) > 1000 {
		a.davCache = map[string]davCached{}
	}
	a.davCache[cacheKey] = davCached{id: du.u.ID, readOnly: du.readOnly, at: time.Now()}
	a.davMu.Unlock()
	return du
}

type davCached struct {
	id       int64
	readOnly bool
	at       time.Time
}

func (a *App) davCheck(name, secret string) *davUser {
	if strings.HasPrefix(secret, tokenPrefix) {
		u, readOnly, err := a.store.tokenUser(secret)
		if err != nil || u == nil || u.Disabled || subtle.ConstantTimeCompare([]byte(strings.ToLower(u.Username)), []byte(strings.ToLower(name))) != 1 {
			return nil
		}
		return &davUser{u: u, readOnly: readOnly}
	}
	if !a.settings().PasswordLogin {
		return nil
	}
	u, err := a.store.checkPassword(name, secret)
	if err != nil || u == nil || u.Disabled || a.store.has2FA(u.ID) {
		return nil
	}
	return &davUser{u: u}
}

// ---------- file system ----------

type davFS struct{ a *App }

func davCtxUser(ctx context.Context) *User { return ctx.Value(davUserKey{}).(*davUser).u }

// item is a resolved path: a folder (nil Folder = the root) or a file.
type davItem struct {
	folder *Folder
	file   *File
	root   bool
}

func splitDav(name string) []string {
	name = strings.Trim(path.Clean("/"+name), "/")
	if name == "" {
		return nil
	}
	return strings.Split(name, "/")
}

// junk files that desktop file managers write everywhere.
func davJunk(name string) bool {
	return name == ".DS_Store" || strings.HasPrefix(name, "._") || strings.EqualFold(name, "desktop.ini") || strings.EqualFold(name, "Thumbs.db")
}

func (fsys *davFS) lookup(ctx context.Context, name string) (*davItem, error) {
	u := davCtxUser(ctx)
	parts := splitDav(name)
	var parent *string
	for i, part := range parts {
		last := i == len(parts)-1
		id, err := fsys.a.store.childFolder(u.ID, parent, part)
		if err != nil {
			return nil, err
		}
		if id != "" {
			parent = &id
			continue
		}
		if !last {
			return nil, os.ErrNotExist
		}
		f, err := fsys.fileIn(u.ID, parent, part)
		if err != nil {
			return nil, err
		}
		if f == nil {
			return nil, os.ErrNotExist
		}
		return &davItem{file: f}, nil
	}
	if parent == nil {
		return &davItem{root: true}, nil
	}
	d, err := fsys.a.store.getFolder(*parent)
	if err != nil || d == nil {
		return nil, os.ErrNotExist
	}
	return &davItem{folder: d}, nil
}

func (fsys *davFS) fileIn(owner int64, folder *string, name string) (*File, error) {
	files, err := fsys.a.store.queryFiles(`SELECT `+fileCols+` FROM files f WHERE f.owner_id=? AND f.folder_id IS ? AND f.name=? AND f.deleted_at IS NULL
		AND (f.expires_at IS NULL OR f.expires_at > ?) LIMIT 1`, owner, folder, name, now())
	if err != nil || len(files) == 0 {
		return nil, err
	}
	return files[0], nil
}

// parentOf resolves the folder a new item goes into.
func (fsys *davFS) parentOf(ctx context.Context, name string) (*string, string, error) {
	parts := splitDav(name)
	if len(parts) == 0 {
		return nil, "", os.ErrInvalid
	}
	base := parts[len(parts)-1]
	p, err := fsys.lookup(ctx, strings.Join(parts[:len(parts)-1], "/"))
	if err != nil {
		return nil, "", err
	}
	if p.file != nil {
		return nil, "", os.ErrInvalid
	}
	if p.root {
		return nil, base, nil
	}
	return &p.folder.ID, base, nil
}

func (fsys *davFS) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	parent, base, err := fsys.parentOf(ctx, name)
	if err != nil {
		return err
	}
	if !validName(base) {
		return os.ErrInvalid
	}
	if _, err := fsys.lookup(ctx, name); err == nil {
		return os.ErrExist
	}
	u := davCtxUser(ctx)
	return fsys.a.store.insertFolder(&Folder{ID: randomToken(9), OwnerID: u.ID, ParentID: parent, Name: base, CreatedAt: now()})
}

func (fsys *davFS) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) != 0 {
		parent, base, err := fsys.parentOf(ctx, name)
		if err != nil {
			return nil, err
		}
		if !validName(base) || davJunk(base) {
			return nil, os.ErrPermission
		}
		if it, err := fsys.lookup(ctx, name); err == nil && it.file == nil {
			return nil, os.ErrInvalid // a folder
		}
		tmp, err := os.CreateTemp(filepath.Join(fsys.a.cfg.DataDir, "tmp"), "dav-*")
		if err != nil {
			return nil, err
		}
		dw := &davWriter{File: tmp, fsys: fsys, du: ctx.Value(davUserKey{}).(*davUser), folder: parent, name: base, room: -1}
		if q := fsys.a.quotaBytes(dw.du.u); q > 0 {
			used, err := fsys.a.store.usedBytes(dw.du.u.ID)
			if err != nil {
				tmp.Close()
				os.Remove(tmp.Name())
				return nil, err
			}
			dw.room = max(q-used, 0)
		}
		return dw, nil
	}
	it, err := fsys.lookup(ctx, name)
	if err != nil {
		return nil, err
	}
	if it.file != nil {
		if it.file.Scan == "infected" {
			return nil, os.ErrPermission
		}
		fh, err := fsys.a.openContent(it.file)
		if err != nil {
			return nil, err
		}
		return &davReader{File: fh, info: fileInfo(it.file)}, nil
	}
	return &davDir{fsys: fsys, ctx: ctx, item: it}, nil
}

func (fsys *davFS) RemoveAll(ctx context.Context, name string) error {
	it, err := fsys.lookup(ctx, name)
	if err != nil {
		return err
	}
	switch {
	case it.root:
		return os.ErrPermission
	case it.file != nil:
		return fsys.a.store.trashFile(it.file.ID) // to the trash, like the web app
	default:
		return fsys.a.store.trashFolder(it.folder.ID)
	}
}

func (fsys *davFS) Rename(ctx context.Context, oldName, newName string) error {
	it, err := fsys.lookup(ctx, oldName)
	if err != nil {
		return err
	}
	if it.root {
		return os.ErrPermission
	}
	parent, base, err := fsys.parentOf(ctx, newName)
	if err != nil {
		return err
	}
	if !validName(base) {
		return os.ErrInvalid
	}
	if _, err := fsys.lookup(ctx, newName); err == nil {
		return os.ErrExist
	}
	if it.file != nil {
		return fsys.a.store.updateFile(it.file.ID, base, parent)
	}
	if parent != nil {
		chain, err := fsys.a.store.ancestors(*parent)
		if err != nil {
			return err
		}
		for _, c := range chain {
			if c.ID == it.folder.ID {
				return os.ErrInvalid // into itself
			}
		}
	}
	return fsys.a.store.updateFolder(it.folder.ID, base, parent)
}

func (fsys *davFS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	it, err := fsys.lookup(ctx, name)
	if err != nil {
		return nil, err
	}
	switch {
	case it.root:
		return davInfo{name: "/", dir: true, mod: time.Unix(0, 0)}, nil
	case it.file != nil:
		return fileInfo(it.file), nil
	default:
		return davInfo{name: it.folder.Name, dir: true, mod: time.Unix(it.folder.CreatedAt, 0)}, nil
	}
}

// ---------- file objects ----------

type davInfo struct {
	name string
	size int64
	mod  time.Time
	dir  bool
	etag string
	mime string
}

func (i davInfo) Name() string       { return i.name }
func (i davInfo) Size() int64        { return i.size }
func (i davInfo) ModTime() time.Time { return i.mod }
func (i davInfo) IsDir() bool        { return i.dir }
func (i davInfo) Sys() any           { return nil }
func (i davInfo) Mode() fs.FileMode {
	if i.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}

// ETag and ContentType let the webdav package skip reading the file.
func (i davInfo) ETag(ctx context.Context) (string, error) {
	if i.etag == "" {
		return "", webdav.ErrNotImplemented
	}
	return `"` + i.etag + `"`, nil
}

func (i davInfo) ContentType(ctx context.Context) (string, error) {
	if i.mime == "" {
		return "", webdav.ErrNotImplemented
	}
	return i.mime, nil
}

func fileInfo(f *File) davInfo {
	return davInfo{name: f.Name, size: f.Size, mod: time.Unix(f.CreatedAt, 0), etag: f.SHA256[:32], mime: f.Mime}
}

type davReader struct {
	*os.File
	info davInfo
}

func (r *davReader) Stat() (os.FileInfo, error)                      { return r.info, nil }
func (r *davReader) Readdir(int) ([]os.FileInfo, error)              { return nil, os.ErrInvalid }
func (r *davReader) Write([]byte) (int, error)                       { return 0, os.ErrPermission }
func (r *davReader) ETag(ctx context.Context) (string, error)        { return r.info.ETag(ctx) }
func (r *davReader) ContentType(ctx context.Context) (string, error) { return r.info.ContentType(ctx) }

type davDir struct {
	fsys *davFS
	ctx  context.Context
	item *davItem
	read bool
}

func (d *davDir) Close() error                   { return nil }
func (d *davDir) Read([]byte) (int, error)       { return 0, os.ErrInvalid }
func (d *davDir) Write([]byte) (int, error)      { return 0, os.ErrInvalid }
func (d *davDir) Seek(int64, int) (int64, error) { return 0, nil }
func (d *davDir) Stat() (os.FileInfo, error) {
	if d.item.root {
		return davInfo{name: "/", dir: true, mod: time.Unix(0, 0)}, nil
	}
	return davInfo{name: d.item.folder.Name, dir: true, mod: time.Unix(d.item.folder.CreatedAt, 0)}, nil
}

func (d *davDir) Readdir(count int) ([]os.FileInfo, error) {
	if d.read {
		if count > 0 {
			return nil, io.EOF
		}
		return nil, nil
	}
	d.read = true
	u := davCtxUser(d.ctx)
	id := ""
	if !d.item.root {
		id = d.item.folder.ID
	}
	folders, err := d.fsys.a.store.listSubfolders(u.ID, id, "name", "asc")
	if err != nil {
		return nil, err
	}
	files, err := d.fsys.a.store.listFolderFiles(u.ID, id, "name", "asc")
	if err != nil {
		return nil, err
	}
	out := make([]os.FileInfo, 0, len(folders)+len(files))
	for _, f := range folders {
		out = append(out, davInfo{name: f.Name, dir: true, mod: time.Unix(f.CreatedAt, 0)})
	}
	for _, f := range files {
		if f.Scan != "infected" {
			out = append(out, fileInfo(f))
		}
	}
	return out, nil
}

// davWriter buffers an upload to a temp file and stores it on Close, so a
// cancelled copy never leaves a half-written file behind.
type davWriter struct {
	*os.File
	fsys   *davFS
	du     *davUser
	folder *string
	name   string
	room   int64 // bytes left in the owner's quota; -1 = unlimited
	err    error // why the content is incomplete; Close then stores nothing
}

func (w *davWriter) Write(p []byte) (int, error) {
	if w.room >= 0 {
		if int64(len(p)) > w.room {
			w.err = errDavQuota
			w.du.failed = http.StatusInsufficientStorage
			return 0, w.err
		}
		w.room -= int64(len(p))
	}
	n, err := w.File.Write(p)
	if err != nil {
		w.err = err
	}
	return n, err
}

// ReadFrom is what io.Copy uses. It notices when the source breaks off, which
// Close alone can't tell from a normal end of file.
func (w *davWriter) ReadFrom(r io.Reader) (int64, error) {
	n, err := io.Copy(struct{ io.Writer }{w}, r)
	if err != nil && w.err == nil {
		w.err = errors.Join(errDavIncomplete, err)
		w.du.failed = http.StatusBadRequest
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			w.du.failed = http.StatusRequestEntityTooLarge
		}
	}
	return n, err
}

func (w *davWriter) Readdir(int) ([]os.FileInfo, error) { return nil, os.ErrInvalid }
func (w *davWriter) Stat() (os.FileInfo, error) {
	fi, err := w.File.Stat()
	if err != nil {
		return nil, err
	}
	return davInfo{name: w.name, size: fi.Size(), mod: time.Now()}, nil
}

func (w *davWriter) Close() error {
	tmp := w.File.Name()
	defer os.Remove(tmp)
	defer w.File.Close()
	if w.err != nil {
		return w.err
	}
	if _, err := w.File.Seek(0, io.SeekStart); err != nil {
		return err
	}
	a, owner := w.fsys.a, w.du.u
	f, err := a.saveStream(w.File, w.name, owner.ID, w.folder, nil)
	if err != nil {
		return err
	}
	a.auditAs(nil, owner.ID, owner.Username, "file.upload", f.Name, humanSize(f.Size)+" via WebDAV")
	if !f.unchanged {
		a.alertQuota(owner.ID, f.Size)
	}
	return nil
}
