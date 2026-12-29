package syncclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// MetaDir holds the sync state inside the synced folder. It is never synced.
const MetaDir = ".raccvault-sync"

// Config is saved in <local>/.raccvault-sync/config.json.
type Config struct {
	Server   string `json:"server"`
	Token    string `json:"token"`
	Remote   string `json:"remote"`    // folder path on the server, e.g. "Laptop/Documents"
	RemoteID string `json:"remote_id"` // resolved folder id
	// User is only needed when Remote is "" (everything), which has no id of
	// its own to tell one account's files from another's.
	User string `json:"user,omitempty"`
}

// sameTarget reports whether both configs sync with the same server folder.
func (c Config) sameTarget(o Config) bool {
	if c.RemoteID != "" || o.RemoteID != "" {
		return c.RemoteID == o.RemoteID // ids are random, so the address doesn't matter
	}
	return c.Remote == o.Remote && c.User != "" && c.User == o.User &&
		strings.TrimRight(c.Server, "/") == strings.TrimRight(o.Server, "/")
}

// entry is what we knew about a path after the last successful sync.
type entry struct {
	SHA      string `json:"sha256"`
	Size     int64  `json:"size"`
	MTime    int64  `json:"mtime_ns"`
	RemoteID string `json:"remote_id"`
}

type state struct {
	Files map[string]*entry `json:"files"`
	// Dirs are the folders both sides had after the last sync, so a folder
	// missing on one side can be told apart from one that's new on the other.
	Dirs []string `json:"dirs,omitempty"`
}

// Engine syncs one local folder with one remote folder.
type Engine struct {
	Local  string
	Client *Client
	Config Config
	Host   string // used in conflict file names
	Log    func(format string, args ...any)
	// AllowMassDelete skips the safety check that refuses to delete more
	// than half the files in one go (e.g. when a drive isn't mounted).
	AllowMassDelete bool

	ignore *Ignore
	st     state
	dirIDs map[string]string
}

// MassDeleteError means a run stopped because so many files are missing here
// that it looks like a mistake.
type MassDeleteError struct{ Gone, Total int }

func (e *MassDeleteError) Error() string {
	return fmt.Sprintf("%d of %d synced files are missing here; refusing to delete them on the server. If that's intended, run again with -allow-mass-delete", e.Gone, e.Total)
}

// Result summarises one sync run.
type Result struct {
	Uploaded, Downloaded, DeletedLocal, DeletedRemote, Conflicts, Linked int
	Skipped                                                              int // couldn't be read, left alone on both sides
	Errors                                                               []string
}

func (r Result) String() string {
	s := fmt.Sprintf("%d up, %d down, %d deleted here, %d deleted on server, %d conflicts",
		r.Uploaded+r.Linked, r.Downloaded, r.DeletedLocal, r.DeletedRemote, r.Conflicts)
	if r.Skipped > 0 {
		s += fmt.Sprintf(", %d skipped (couldn't be read)", r.Skipped)
	}
	if len(r.Errors) > 0 {
		s += fmt.Sprintf(", %d errors", len(r.Errors))
	}
	return s
}

func (e *Engine) meta(parts ...string) string {
	return filepath.Join(append([]string{e.Local, MetaDir}, parts...)...)
}

func (e *Engine) logf(format string, args ...any) {
	if e.Log != nil {
		e.Log(format, args...)
	}
}

// LoadConfig reads <local>/.raccvault-sync/config.json.
func LoadConfig(local string) (Config, error) {
	var c Config
	b, err := os.ReadFile(filepath.Join(local, MetaDir, "config.json"))
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal(b, &c)
}

// SaveConfig writes the config with owner-only permissions (it holds the token).
func SaveConfig(local string, c Config) error {
	dir := filepath.Join(local, MetaDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return writeAtomic(filepath.Join(dir, "config.json"), b, 0o600)
}

// Link connects local to the server folder in c. If it was linked to a
// different one before, what was synced there is forgotten first: otherwise
// everything the new folder doesn't have would look deleted on the server and
// be deleted here too.
func Link(local string, c Config) error {
	if err := os.MkdirAll(local, 0o755); err != nil {
		return err
	}
	if old, err := LoadConfig(local); err != nil || !old.sameTarget(c) {
		if err := os.Remove(filepath.Join(local, MetaDir, "state.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := SaveConfig(local, c); err != nil {
		return err
	}
	ignore := filepath.Join(local, ".syncignore")
	if _, err := os.Stat(ignore); errors.Is(err, fs.ErrNotExist) {
		return os.WriteFile(ignore, []byte("# Files and folders raccvault-sync leaves alone. One pattern per line.\n"+
			strings.Join(DefaultIgnore, "\n")+"\n.syncignore\n"), 0o644)
	}
	return nil
}

func writeAtomic(p string, b []byte, mode os.FileMode) error {
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return replaceFile(tmp, p)
}

func replaceFile(src, dst string) error {
	if err := os.Rename(src, dst); err != nil {
		// Windows can refuse to replace a file another program has open.
		return fmt.Errorf("can't write %s (is it open in another program?): %w", dst, err)
	}
	return nil
}

func (e *Engine) loadState() error {
	e.st = state{Files: map[string]*entry{}}
	b, err := os.ReadFile(e.meta("state.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &e.st); err != nil {
		return fmt.Errorf("sync state is damaged (%v); delete %s to start over", err, e.meta("state.json"))
	}
	if e.st.Files == nil {
		e.st.Files = map[string]*entry{}
	}
	return nil
}

func (e *Engine) saveState() error {
	b, _ := json.Marshal(e.st)
	return writeAtomic(e.meta("state.json"), b, 0o600)
}

type localFile struct {
	Size  int64
	MTime int64
	SHA   string
}

func hashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// scanResult is what's in the local folder.
type scanResult struct {
	files map[string]*localFile
	dirs  []string
	// unreadable holds files and folders that exist but can't be read right
	// now (open in another program, no permission). Their state is unknown,
	// which must not be mistaken for "deleted".
	unreadable map[string]bool
}

// unknown reports whether rel, or a folder above it, couldn't be read.
func (s *scanResult) unknown(rel string) bool {
	for p := rel; p != "." && p != ""; p = path.Dir(p) {
		if s.unreadable[p] {
			return true
		}
	}
	return false
}

// scan walks the local folder. Hashes are reused from the state when size
// and modification time are unchanged.
func (e *Engine) scan() (*scanResult, error) {
	res := &scanResult{files: map[string]*localFile{}, unreadable: map[string]bool{}}
	// skip notes an item that can't be read, unless it has just been deleted.
	skip := func(rel string, err error) {
		if !errors.Is(err, fs.ErrNotExist) {
			e.logf("can't read %s, leaving it alone for now: %v", rel, err)
			res.unreadable[rel] = true
		}
	}
	err := filepath.WalkDir(e.Local, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == e.Local {
				return err
			}
			rel, _ := filepath.Rel(e.Local, p)
			if rel = filepath.ToSlash(rel); rel != MetaDir && !e.ignore.Match(rel, d != nil && d.IsDir()) {
				skip(rel, err)
			}
			return nil
		}
		rel, _ := filepath.Rel(e.Local, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if rel == MetaDir || e.ignore.Match(rel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			res.dirs = append(res.dirs, rel)
			return nil
		}
		if !d.Type().IsRegular() {
			return nil // symlinks, devices
		}
		info, err := d.Info()
		if err != nil {
			skip(rel, err)
			return nil
		}
		lf := &localFile{Size: info.Size(), MTime: info.ModTime().UnixNano()}
		if old := e.st.Files[rel]; old != nil && old.Size == lf.Size && old.MTime == lf.MTime {
			lf.SHA = old.SHA
		} else {
			if lf.SHA, err = hashFile(p); err != nil {
				skip(rel, err)
				return nil
			}
		}
		res.files[rel] = lf
		return nil
	})
	return res, err
}

func (e *Engine) abs(rel string) string { return filepath.Join(e.Local, filepath.FromSlash(rel)) }

// remoteDir returns the server folder id for a relative directory, creating it.
func (e *Engine) remoteDir(ctx context.Context, dir string) (string, error) {
	if dir == "." || dir == "" {
		return e.Config.RemoteID, nil
	}
	if id, ok := e.dirIDs[dir]; ok {
		return id, nil
	}
	id, err := e.Client.Folder(ctx, e.Config.RemoteID, dir)
	if err == nil {
		e.dirIDs[dir] = id
	}
	return id, err
}

func conflictName(rel, host string, t time.Time) string {
	dir, base := path.Split(rel)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	return dir + fmt.Sprintf("%s (conflict %s %s)%s", stem, host, t.Format("2006-01-02 1504"), ext)
}

// Run does one full two-way sync.
func (e *Engine) Run(ctx context.Context) (Result, error) {
	var res Result
	if e.Config.RemoteID == "" && e.Config.Remote != "" {
		id, err := e.Client.Folder(ctx, "", e.Config.Remote)
		if err != nil {
			return res, fmt.Errorf("can't open %q on the server: %w", e.Config.Remote, err)
		}
		e.Config.RemoteID = id
		if err := SaveConfig(e.Local, e.Config); err != nil {
			return res, err
		}
	}
	if err := os.MkdirAll(e.meta("tmp"), 0o700); err != nil {
		return res, err
	}
	var err error
	if e.ignore, err = LoadIgnore(e.Local); err != nil {
		return res, err
	}
	if err := e.loadState(); err != nil {
		return res, err
	}
	e.dirIDs = map[string]string{}
	if e.Host == "" {
		e.Host, _ = os.Hostname()
	}

	scan, err := e.scan()
	if err != nil {
		return res, fmt.Errorf("can't read %s: %w", e.Local, err)
	}
	local := scan.files
	res.Skipped = len(scan.unreadable)
	tree, err := e.Client.Tree(ctx, e.Config.RemoteID)
	if err != nil {
		return res, fmt.Errorf("can't list the server folder: %w", err)
	}
	remote := map[string]RemoteFile{}
	for _, f := range tree.Files {
		if !e.ignore.Match(f.Path, false) {
			remote[f.Path] = f
		}
	}

	// Safety net: a missing or unmounted folder looks like "everything
	// was deleted". Refuse to act on that without being told to.
	if !e.AllowMassDelete {
		gone := 0
		for p := range e.st.Files {
			if _, ok := local[p]; !ok && !scan.unknown(p) {
				gone++
			}
		}
		if n := len(e.st.Files); n >= 10 && gone*2 > n {
			return res, &MassDeleteError{Gone: gone, Total: n}
		}
	}

	paths := map[string]bool{}
	for p := range local {
		paths[p] = true
	}
	for p := range remote {
		paths[p] = true
	}
	for p := range e.st.Files {
		paths[p] = true
	}
	sorted := make([]string, 0, len(paths))
	for p := range paths {
		sorted = append(sorted, p)
	}
	sort.Strings(sorted)

	// Content we already have on the server, so moved/copied files are
	// linked instead of uploaded again.
	known := map[string]bool{}
	for _, f := range remote {
		known[f.SHA256] = true
	}

	fail := func(p string, err error) {
		msg := p + ": " + err.Error()
		e.logf("error: %s", msg)
		res.Errors = append(res.Errors, msg)
	}

	for _, p := range sorted {
		if ctx.Err() != nil {
			break
		}
		if scan.unknown(p) {
			continue // try again next time
		}
		l, hasL := local[p]
		r, hasR := remote[p]
		s := e.st.Files[p]
		lsha, rsha, ssha := "", "", ""
		if hasL {
			lsha = l.SHA
		}
		if hasR {
			rsha = r.SHA256
		}
		if s != nil {
			ssha = s.SHA
		}
		switch {
		case lsha == rsha:
			if hasL {
				e.st.Files[p] = &entry{SHA: lsha, Size: l.Size, MTime: l.MTime, RemoteID: r.ID}
			} else {
				delete(e.st.Files, p)
			}
		case rsha == ssha: // only the local side changed
			if !hasL {
				if err := e.Client.Trash(ctx, r.ID); err != nil {
					fail(p, err)
					continue
				}
				e.logf("deleted on server: %s", p)
				res.DeletedRemote++
				delete(e.st.Files, p)
				continue
			}
			if err := e.push(ctx, p, l, known, &res); err != nil {
				fail(p, err)
			}
		case lsha == ssha: // only the server side changed
			if !hasR {
				if err := os.Remove(e.abs(p)); err != nil && !errors.Is(err, fs.ErrNotExist) {
					fail(p, err)
					continue
				}
				e.logf("deleted here: %s", p)
				res.DeletedLocal++
				delete(e.st.Files, p)
				continue
			}
			if err := e.pull(ctx, p, r, &res); err != nil {
				fail(p, err)
			}
		default: // both changed differently
			if !hasL { // deleted here, changed on server: keep the server's
				if err := e.pull(ctx, p, r, &res); err != nil {
					fail(p, err)
				}
				continue
			}
			if !hasR { // deleted on server, changed here: keep ours
				if err := e.push(ctx, p, l, known, &res); err != nil {
					fail(p, err)
				}
				continue
			}
			// Keep both: our copy gets a conflict name and both sides get both files.
			cp := conflictName(p, e.Host, time.Now())
			if err := os.Rename(e.abs(p), e.abs(cp)); err != nil {
				fail(p, err)
				continue
			}
			e.logf("conflict: %s changed here and on the server; kept ours as %s", p, cp)
			res.Conflicts++
			moved := *l
			if err := e.push(ctx, cp, &moved, known, &res); err != nil {
				fail(cp, err)
			}
			if err := e.pull(ctx, p, r, &res); err != nil {
				fail(p, err)
			}
		}
	}

	if ctx.Err() == nil {
		e.syncDirs(ctx, scan, tree.Folders, fail)
	}

	if err := e.saveState(); err != nil {
		return res, err
	}
	return res, ctx.Err()
}

// syncDirs mirrors folders both ways once their files are done: new ones are
// created, and ones deleted on either side are removed from the other if
// they're empty there.
func (e *Engine) syncDirs(ctx context.Context, scan *scanResult, remoteDirs []string, fail func(string, error)) {
	known, remote, local, all := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, d := range e.st.Dirs {
		known[d], all[d] = true, true
	}
	for _, d := range remoteDirs {
		if !e.ignore.Match(d, true) {
			remote[d], all[d] = true, true
		}
	}
	for d := range e.dirIDs { // made on the server while pushing files
		for ; d != "." && d != ""; d = path.Dir(d) {
			remote[d], all[d] = true, true
		}
	}
	for _, d := range scan.dirs {
		all[d] = true
	}
	for d := range all {
		// Look again: pulling files may have made folders since the scan.
		if fi, err := os.Stat(e.abs(d)); (err == nil && fi.IsDir()) || (err != nil && !errors.Is(err, fs.ErrNotExist)) {
			local[d] = true
		}
	}
	sorted := make([]string, 0, len(all))
	for d := range all {
		sorted = append(sorted, d)
	}
	sort.Strings(sorted) // parents before children

	synced := map[string]bool{}
	for _, d := range sorted { // create
		switch {
		case scan.unknown(d):
			synced[d] = known[d]
		case local[d] && remote[d]:
			synced[d] = true
		case local[d] && !known[d]:
			if _, err := e.remoteDir(ctx, d); err != nil {
				fail(d, err)
				continue
			}
			synced[d] = true
		case remote[d] && !known[d]:
			if err := os.MkdirAll(e.abs(d), 0o755); err != nil {
				fail(d, err)
				continue
			}
			synced[d] = true
		}
	}
	for i := len(sorted) - 1; i >= 0; i-- { // delete, children before parents
		d := sorted[i]
		if !known[d] || local[d] == remote[d] || scan.unknown(d) {
			continue
		}
		if local[d] {
			// Fails if ignored files are still in it; then it stays, but isn't
			// sent back to the server.
			if err := os.Remove(e.abs(d)); err != nil {
				synced[d] = true
				continue
			}
			e.logf("deleted folder here: %s", d)
			continue
		}
		switch err := e.Client.RemoveFolder(ctx, e.Config.RemoteID, d); {
		case err == nil:
			e.logf("deleted folder on server: %s", d)
		default:
			// Not empty (ignored files), or a server without this call: leave
			// it there and don't bring it back here.
			synced[d] = true
		}
	}
	e.st.Dirs = nil
	for _, d := range sorted {
		if synced[d] {
			e.st.Dirs = append(e.st.Dirs, d)
		}
	}
}

func (e *Engine) push(ctx context.Context, p string, l *localFile, known map[string]bool, res *Result) error {
	dir, name := path.Split(p)
	folder, err := e.remoteDir(ctx, strings.TrimSuffix(dir, "/"))
	if err != nil {
		return err
	}
	var f *RemoteFile
	if known[l.SHA] {
		if f, err = e.Client.Link(ctx, l.SHA, name, folder); err == nil {
			res.Linked++
			e.logf("copied on server: %s", p)
		} else if !IsNotFound(err) {
			return err
		}
	}
	if f == nil {
		if f, err = e.Client.Upload(ctx, e.abs(p), name, folder); err != nil {
			return err
		}
		res.Uploaded++
		e.logf("uploaded: %s", p)
	}
	if f.SHA256 != l.SHA {
		// The file changed while we were uploading; next run picks it up.
		e.logf("%s changed during upload; will sync again", p)
		return nil
	}
	known[l.SHA] = true
	e.st.Files[p] = &entry{SHA: l.SHA, Size: l.Size, MTime: l.MTime, RemoteID: f.ID}
	return nil
}

func (e *Engine) pull(ctx context.Context, p string, r RemoteFile, res *Result) error {
	dest := e.abs(p)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := e.Client.Download(ctx, r.ID, r.SHA256, dest, e.meta("tmp")); err != nil {
		return err
	}
	info, err := os.Stat(dest)
	if err != nil {
		return err
	}
	res.Downloaded++
	e.logf("downloaded: %s", p)
	e.st.Files[p] = &entry{SHA: r.SHA256, Size: info.Size(), MTime: info.ModTime().UnixNano(), RemoteID: r.ID}
	return nil
}
