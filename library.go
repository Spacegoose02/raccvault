package main

import (
	"encoding/base64"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Libraries expose folders that already exist on the server (for example
// Unraid user shares mounted read-only at /library) so people can browse,
// download and share them without uploading copies. RaccVault never writes
// to a library.

type Library struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Path        string `json:"path"`         // absolute, inside LIBRARY_ROOT
	Users       string `json:"users"`        // comma-separated usernames; empty = everyone
	AllowShares bool   `json:"allow_shares"` // may people make public links into it?
}

const libListLimit = 5000   // entries shown per directory
const libTreeLimit = 20000  // files in a shared folder / zip

var errOutside = errors.New("path is outside the library")

// validateLibraries checks admin input against LIBRARY_ROOT.
func (a *App) validateLibraries(libs []Library) error {
	root, err := filepath.EvalSymlinks(a.cfg.LibraryRoot)
	if len(libs) > 0 && err != nil {
		return errors.New("libraries: " + a.cfg.LibraryRoot + " doesn't exist in the container. Map a host folder such as /mnt/user to it (read-only) first")
	}
	data, _ := filepath.EvalSymlinks(a.cfg.DataDir)
	seen := map[string]bool{}
	for i := range libs {
		l := &libs[i]
		l.Name = strings.TrimSpace(l.Name)
		if l.ID == "" {
			l.ID = strings.ToLower(randomToken(6))
		}
		if seen[l.ID] {
			return errors.New("libraries: duplicate id")
		}
		seen[l.ID] = true
		if l.Name == "" || len(l.Name) > 100 {
			return errors.New("libraries: each library needs a name")
		}
		p := strings.TrimSpace(l.Path)
		if !filepath.IsAbs(p) {
			p = filepath.Join(a.cfg.LibraryRoot, p)
		}
		real, err := filepath.EvalSymlinks(filepath.Clean(p))
		if err != nil {
			return errors.New("libraries: " + l.Name + ": folder " + p + " not found")
		}
		if fi, err := os.Stat(real); err != nil || !fi.IsDir() {
			return errors.New("libraries: " + l.Name + ": " + p + " is not a folder")
		}
		if !within(root, real) {
			return errors.New("libraries: " + l.Name + ": the folder must be inside " + a.cfg.LibraryRoot)
		}
		if data != "" && (within(data, real) || within(real, data)) {
			return errors.New("libraries: " + l.Name + ": can't include RaccVault's own data folder")
		}
		l.Path = filepath.Clean(p)
		var users []string
		for _, u := range strings.Split(l.Users, ",") {
			if u = strings.TrimSpace(u); u != "" {
				users = append(users, u)
			}
		}
		l.Users = strings.Join(users, ", ")
	}
	return nil
}

func within(root, p string) bool {
	return p == root || strings.HasPrefix(p, root+string(filepath.Separator))
}

func (a *App) findLibrary(id string) *Library {
	for _, l := range a.settings().Libraries {
		if l.ID == id {
			l := l
			return &l
		}
	}
	return nil
}

func (l *Library) allows(u *User) bool {
	if u == nil || u.Disabled {
		return false
	}
	if u.IsAdmin || strings.TrimSpace(l.Users) == "" {
		return true
	}
	return splitSet(l.Users)[strings.ToLower(u.Username)]
}

// resolve turns a library-relative path into an absolute one, refusing
// anything that escapes the library (.., symlinks) or touches hidden files.
func (l *Library) resolve(rel string) (abs, clean string, err error) {
	if strings.ContainsRune(rel, 0) {
		return "", "", errOutside
	}
	clean = strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(rel, "\\", "/")), "/")
	for _, part := range strings.Split(clean, "/") {
		if strings.HasPrefix(part, ".") {
			return "", "", errOutside
		}
	}
	root, err := filepath.EvalSymlinks(l.Path)
	if err != nil {
		return "", "", err
	}
	real, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(clean)))
	if err != nil {
		return "", "", err
	}
	if !within(root, real) {
		return "", "", errOutside
	}
	return real, clean, nil
}

func libID(rel string) string { return "L" + base64.RawURLEncoding.EncodeToString([]byte(rel)) }

func libRel(id string) (string, bool) {
	if !strings.HasPrefix(id, "L") {
		return "", false
	}
	b, err := base64.RawURLEncoding.DecodeString(id[1:])
	return string(b), err == nil
}

// libFile describes a file on disk as a File so the usual download,
// preview and share code can serve it.
func libFile(rel, abs string, fi fs.FileInfo) *File {
	name := fi.Name()
	f := &File{ID: libID(rel), Name: name, Size: fi.Size(), Mime: detectMime(name), CreatedAt: fi.ModTime().Unix(),
		Path: rel, diskPath: abs, Shares: []*Share{}}
	f.Preview = previewKind(name, f.Mime)
	return f
}

// libTree lists every regular file under dir (absolute), with Path relative
// to dir. Hidden entries and symlinks are skipped.
func libTree(dir string) ([]*File, bool) {
	var out []*File
	truncated := false
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if p != dir && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if len(out) >= libTreeLimit {
			truncated = true
			return filepath.SkipAll
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		out = append(out, libFile(filepath.ToSlash(rel), p, fi))
		return nil
	})
	return out, truncated
}

// ---------- owner endpoints ----------

func (a *App) userLibrary(w http.ResponseWriter, r *http.Request, u *User) *Library {
	l := a.findLibrary(r.PathValue("id"))
	if l == nil || !l.allows(u) {
		httpError(w, http.StatusNotFound, "library not found")
		return nil
	}
	return l
}

func (a *App) handleListLibraries(w http.ResponseWriter, r *http.Request, u *User) {
	out := []map[string]any{}
	for _, l := range a.settings().Libraries {
		if l.allows(u) {
			out = append(out, map[string]any{"id": l.ID, "name": l.Name, "allow_shares": l.AllowShares})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

type libEntry struct {
	Name     string   `json:"name"`
	Path     string   `json:"path"`
	Modified int64    `json:"modified"`
	Shares   []*Share `json:"shares"`
}

func (a *App) handleLibraryBrowse(w http.ResponseWriter, r *http.Request, u *User) {
	l := a.userLibrary(w, r, u)
	if l == nil {
		return
	}
	q := r.URL.Query()
	abs, rel, err := l.resolve(q.Get("path"))
	if err != nil {
		httpError(w, http.StatusNotFound, "folder not found")
		return
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		httpError(w, http.StatusNotFound, "folder not found")
		return
	}
	folders, files := []*libEntry{}, []*File{}
	truncated := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") || e.Type()&fs.ModeSymlink != 0 {
			continue
		}
		if len(folders)+len(files) >= libListLimit {
			truncated = true
			break
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		child := path.Join(rel, e.Name())
		if e.IsDir() {
			folders = append(folders, &libEntry{Name: e.Name(), Path: child, Modified: fi.ModTime().Unix(), Shares: []*Share{}})
		} else if e.Type().IsRegular() {
			files = append(files, libFile(child, filepath.Join(abs, e.Name()), fi))
		}
	}
	sortLibrary(folders, files, q.Get("sort"), q.Get("order"))
	if err := a.attachLibraryShares(l.ID, folders, files); err != nil {
		serverError(w, err)
		return
	}
	crumbs := []map[string]string{}
	if rel != "" {
		acc := ""
		for _, part := range strings.Split(rel, "/") {
			acc = path.Join(acc, part)
			crumbs = append(crumbs, map[string]string{"name": part, "path": acc})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"library": map[string]any{"id": l.ID, "name": l.Name, "allow_shares": l.AllowShares},
		"path": rel, "breadcrumbs": crumbs, "folders": folders, "files": files, "truncated": truncated})
}

func sortLibrary(folders []*libEntry, files []*File, by, order string) {
	desc := order == "desc"
	lessName := func(a, b string) bool { return strings.ToLower(a) < strings.ToLower(b) }
	sort.SliceStable(folders, func(i, j int) bool {
		if by == "added" && folders[i].Modified != folders[j].Modified {
			return (folders[i].Modified < folders[j].Modified) != desc
		}
		if by == "name" || by == "" {
			return lessName(folders[i].Name, folders[j].Name) != desc
		}
		return lessName(folders[i].Name, folders[j].Name)
	})
	sort.SliceStable(files, func(i, j int) bool {
		a, b := files[i], files[j]
		switch {
		case by == "size" && a.Size != b.Size:
			return (a.Size < b.Size) != desc
		case by == "added" && a.CreatedAt != b.CreatedAt:
			return (a.CreatedAt < b.CreatedAt) != desc
		case by == "name" || by == "":
			return lessName(a.Name, b.Name) != desc
		}
		return lessName(a.Name, b.Name)
	})
}

func (a *App) attachLibraryShares(libID string, folders []*libEntry, files []*File) error {
	shares, err := a.store.queryShares(`SELECT `+shareCols+` FROM shares sh WHERE sh.library_id=? ORDER BY sh.created_at`, libID)
	if err != nil {
		return err
	}
	byPath := map[string]*[]*Share{}
	for _, d := range folders {
		byPath[d.Path] = &d.Shares
	}
	for _, f := range files {
		byPath[f.Path] = &f.Shares
	}
	for _, sh := range shares {
		if p := byPath[sh.LibraryPath]; p != nil {
			*p = append(*p, sh)
		}
	}
	return nil
}

// libTarget resolves ?path= to a regular file.
func (a *App) libTarget(w http.ResponseWriter, r *http.Request, u *User) *File {
	l := a.userLibrary(w, r, u)
	if l == nil {
		return nil
	}
	abs, rel, err := l.resolve(r.URL.Query().Get("path"))
	fi, serr := os.Stat(abs)
	if err != nil || serr != nil || !fi.Mode().IsRegular() {
		httpError(w, http.StatusNotFound, "file not found")
		return nil
	}
	return libFile(rel, abs, fi)
}

func (a *App) handleLibraryDownload(w http.ResponseWriter, r *http.Request, u *User) {
	if f := a.libTarget(w, r, u); f != nil {
		if rng := r.Header.Get("Range"); rng == "" || strings.HasPrefix(rng, "bytes=0-") {
			a.audit(r, u, "library.download", f.Path, "")
		}
		a.serveFile(w, r, f, false)
	}
}

func (a *App) handleLibraryPreview(w http.ResponseWriter, r *http.Request, u *User) {
	if f := a.libTarget(w, r, u); f != nil {
		a.serveFile(w, r, f, true)
	}
}

func (a *App) handleLibraryZip(w http.ResponseWriter, r *http.Request, u *User) {
	l := a.userLibrary(w, r, u)
	if l == nil {
		return
	}
	abs, rel, err := l.resolve(r.URL.Query().Get("path"))
	if fi, serr := os.Stat(abs); err != nil || serr != nil || !fi.IsDir() {
		httpError(w, http.StatusNotFound, "folder not found")
		return
	}
	name := path.Base(rel)
	if rel == "" {
		name = l.Name
	}
	files, _ := libTree(abs)
	a.audit(r, u, "library.zip", rel, "")
	a.streamZipFiles(w, name, files)
}

func (a *App) handleLibraryShare(w http.ResponseWriter, r *http.Request, u *User) {
	l := a.userLibrary(w, r, u)
	if l == nil {
		return
	}
	if !l.AllowShares {
		httpError(w, http.StatusForbidden, "share links are turned off for this library")
		return
	}
	sh := &Share{ID: randomToken(9), Token: randomToken(16), CreatedAt: now(), LibraryID: &l.ID, OwnerID: &u.ID}
	var rel string
	if !a.readShareOptions(w, r, sh, &rel) {
		return
	}
	abs, clean, err := l.resolve(rel)
	if _, serr := os.Stat(abs); err != nil || serr != nil {
		httpError(w, http.StatusNotFound, "not found in the library")
		return
	}
	sh.LibraryPath = clean
	if err := a.store.insertShare(sh); err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "share.create", a.shareLabel(sh), shareDetail(sh))
	writeJSON(w, http.StatusCreated, sh)
}

// loadLibraryShare fills in a share page for a library link, or returns
// the reason it can't be used.
func (a *App) loadLibraryShare(p *sharePage) string {
	sh := p.Share
	l := a.findLibrary(*sh.LibraryID)
	if l == nil || !l.AllowShares {
		return "This link was turned off by the server's admin."
	}
	if sh.OwnerID != nil {
		if owner, _ := a.store.getUser(*sh.OwnerID); !l.allows(owner) {
			return "This link was turned off by the server's admin."
		}
	}
	abs, rel, err := l.resolve(sh.LibraryPath)
	fi, serr := os.Stat(abs)
	if err != nil || serr != nil {
		return "The shared item was moved or deleted."
	}
	if fi.IsDir() {
		name := path.Base(rel)
		if rel == "" {
			name = l.Name
		}
		p.Folder = &Folder{ID: "", Name: name, CreatedAt: fi.ModTime().Unix()}
		p.libDir = abs
	} else if fi.Mode().IsRegular() {
		p.File = libFile(rel, abs, fi)
	} else {
		return "The shared item was moved or deleted."
	}
	return ""
}

// libraryShareTarget finds {fileID} inside a shared library folder.
func libraryShareTarget(dir, id string) *File {
	rel, ok := libRel(id)
	if !ok {
		return nil
	}
	sub := &Library{Path: dir}
	abs, clean, err := sub.resolve(rel)
	if err != nil {
		return nil
	}
	fi, err := os.Stat(abs)
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	return libFile(clean, abs, fi)
}

// libraryDirs lists the folders directly under LIBRARY_ROOT, to help admins
// pick a path.
func (a *App) libraryDirs() []string {
	out := []string{}
	entries, err := os.ReadDir(a.cfg.LibraryRoot)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			out = append(out, filepath.Join(a.cfg.LibraryRoot, e.Name()))
		}
	}
	return out
}
