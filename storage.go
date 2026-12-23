package main

import (
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
)

// migrateBlobs moves files from the old per-id layout (files/<id>) into
// content-addressed blobs (blobs/ab/<sha256>), dropping duplicates.
func (a *App) migrateBlobs() error {
	old := filepath.Join(a.cfg.DataDir, "files")
	entries, err := os.ReadDir(old)
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(entries) == 0) {
		return nil
	}
	if err != nil {
		return err
	}
	shas, err := a.store.allFileBlobs()
	if err != nil {
		return err
	}
	moved, dupes := 0, 0
	for _, e := range entries {
		sha, ok := shas[e.Name()]
		src := filepath.Join(old, e.Name())
		if !ok {
			continue // orphan; leave it for the admin to inspect
		}
		dst := a.blobPath(sha)
		if _, err := os.Stat(dst); err == nil {
			os.Remove(src)
			dupes++
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return err
		}
		if err := os.Rename(src, dst); err != nil {
			return err
		}
		moved++
	}
	if moved+dupes > 0 {
		log.Printf("storage: moved %d files into content-addressed blobs, removed %d duplicates", moved, dupes)
	}
	os.Remove(old) // only succeeds when empty
	return nil
}

// storeBlob moves a finished temp file into the blob store. If identical
// content already exists, the temp file is discarded (deduplication).
func (a *App) storeBlob(tmp, sha string) error {
	dst := a.blobPath(sha)
	if _, err := os.Stat(dst); err == nil {
		return os.Remove(tmp)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// blobGuard keeps file records and stored content in step. mu covers every
// step that adds, renames or releases content, so a blob can't be deleted
// between an upload finding it and recording it. While hold is above zero (a
// backup or check is reading) deletions wait in deferred.
type blobGuard struct {
	mu       sync.Mutex
	hold     int
	deferred map[string]bool
}

// holdBlobs postpones deleting stored content until the returned function is
// called, so a backup can copy everything its database snapshot refers to.
func (a *App) holdBlobs() func() {
	g := &a.blobs
	g.mu.Lock()
	g.hold++
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.hold--; g.hold > 0 {
			return
		}
		due := g.deferred
		g.deferred = nil
		for sha := range due {
			a.releaseBlobLocked(sha)
		}
	}
}

// releaseBlob deletes a blob once nothing references it any more.
func (a *App) releaseBlob(sha string) {
	a.blobs.mu.Lock()
	defer a.blobs.mu.Unlock()
	a.releaseBlobLocked(sha)
}

// releaseBlobLocked is releaseBlob for callers already holding blobs.mu.
func (a *App) releaseBlobLocked(sha string) {
	if sha == "" {
		return
	}
	if a.blobs.hold > 0 {
		if a.blobs.deferred == nil {
			a.blobs.deferred = map[string]bool{}
		}
		a.blobs.deferred[sha] = true
		return
	}
	inUse, err := a.store.blobInUse(sha)
	if err != nil || inUse {
		return
	}
	if err := os.Remove(a.blobPath(sha)); err != nil && !os.IsNotExist(err) {
		log.Printf("remove blob %s: %v", sha, err)
	}
	os.Remove(filepath.Join(a.cfg.DataDir, "thumbs", sha+".jpg"))
}

// quotaBytes returns a user's limit in bytes, or 0 for unlimited.
func (a *App) quotaBytes(u *User) int64 {
	if u.QuotaMB != nil {
		return *u.QuotaMB << 20
	}
	return a.settings().DefaultQuotaMB << 20
}

// checkQuota refuses an upload of size bytes that would exceed the owner's quota.
func (a *App) checkQuota(w http.ResponseWriter, ownerID, size int64) bool {
	u, err := a.store.getUser(ownerID)
	if err != nil || u == nil {
		serverError(w, errors.New("owner not found"))
		return false
	}
	limit := a.quotaBytes(u)
	if limit == 0 {
		return true
	}
	used, err := a.store.usedBytes(ownerID)
	if err != nil {
		serverError(w, err)
		return false
	}
	if used+size > limit {
		httpError(w, http.StatusInsufficientStorage, "not enough storage left: "+humanSize(limit-used)+" free of "+humanSize(limit))
		return false
	}
	return true
}

// commitFile stores a finished upload: as a new version of a same-named file
// in the same folder, or as a new file. Uploads through request links never
// replace existing content (a stranger must not be able to change what your
// share links serve); they get a unique name instead.
func (a *App) commitFile(tmp string, f *File) (*File, error) {
	a.blobs.mu.Lock()
	defer a.blobs.mu.Unlock()
	if err := a.storeBlob(tmp, f.SHA256); err != nil {
		return nil, err
	}
	s := a.settings()
	if s.ClamAV.Enabled {
		f.Scan = "pending"
	}
	f.Preview = previewKind(f.Name, f.Mime)
	f.Shares = []*Share{}
	existing, err := a.store.findSibling(f.OwnerID, f.FolderID, f.Name)
	if err != nil {
		return nil, err
	}
	if existing != nil && (f.RequestID != nil || f.keepBoth) {
		if f.Name, err = a.store.freeFileName(f.OwnerID, f.FolderID, f.Name); err != nil {
			return nil, err
		}
		existing = nil
	}
	if existing != nil && existing.SHA256 == f.SHA256 {
		existing.unchanged = true
		return existing, nil // identical re-upload: nothing to do
	}
	if existing != nil {
		dropped, err := a.store.pushVersion(existing, f.Size, f.SHA256, f.Mime, f.Uploader, s.MaxVersions)
		if err != nil {
			return nil, err
		}
		for _, sha := range dropped {
			a.releaseBlobLocked(sha)
		}
		if f.Scan == "pending" {
			a.store.setScan(existing.ID, "pending", "")
		}
		a.kick()
		return a.store.getFile(existing.ID)
	}
	if err := a.store.insertFile(f); err != nil {
		a.releaseBlobLocked(f.SHA256)
		return nil, err
	}
	a.kick()
	return f, nil
}

// kick wakes the background workers.
func (a *App) kick() {
	select {
	case a.work <- struct{}{}:
	default:
	}
}

// emptyTemp makes an empty temp file (for commitFile when the blob is
// already stored).
func (a *App) emptyTemp() (string, error) {
	f, err := os.CreateTemp(filepath.Join(a.cfg.DataDir, "tmp"), "stream-*")
	if err != nil {
		return "", err
	}
	f.Close()
	return f.Name(), nil
}

func pathExists(p string) bool { _, err := os.Stat(p); return err == nil }
