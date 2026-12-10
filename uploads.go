package main

import (
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
)

// Chunked, resumable uploads.
//
//	POST   /api/uploads            {"name","size","folder_id","expires_in_hours"} -> {"id","offset","chunk_bytes"}
//	HEAD   /api/uploads/{id}       -> Upload-Offset / Upload-Length headers
//	PATCH  /api/uploads/{id}       Upload-Offset: n, body = next bytes
//	                               -> 204 + Upload-Offset, or 201 + file JSON when complete
//
// The same protocol is served for file request links under /r/{token}/uploads.
// The partial SHA-256 state is stored with the upload, so a resumed upload
// never needs to re-read what is already on disk.

type newUploadReq struct {
	Name           string  `json:"name"`
	Size           int64   `json:"size"`
	FolderID       string  `json:"folder_id"`
	ExpiresInHours float64 `json:"expires_in_hours"`
	Uploader       string  `json:"uploader"`
}

func (a *App) lockUpload(id string) func() {
	m, _ := a.uploadMu.LoadOrStore(id, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (a *App) startUpload(w http.ResponseWriter, body newUploadReq, ownerID int64, folderID, requestID *string, expires *int64) {
	if body.Size < 0 || strings.TrimSpace(body.Name) == "" {
		httpError(w, http.StatusBadRequest, "name and size are required")
		return
	}
	if max := a.settings().maxUploadBytes(); max > 0 && body.Size > max {
		httpError(w, http.StatusRequestEntityTooLarge, "file is larger than the "+humanSize(max)+" upload limit")
		return
	}
	if !a.checkQuota(w, ownerID, body.Size) {
		return
	}
	state, _ := sha256.New().(encoding.BinaryMarshaler).MarshalBinary()
	up := &Upload{ID: randomToken(12), OwnerID: ownerID, RequestID: requestID, FolderID: folderID,
		Name: sanitizeName(body.Name), Size: body.Size, HashState: state, ExpiresAt: expires,
		Uploader: strings.TrimSpace(body.Uploader), CreatedAt: now()}
	if len(up.Uploader) > 100 {
		up.Uploader = up.Uploader[:100]
	}
	f, err := os.OpenFile(a.partPath(up.ID), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o640)
	if err != nil {
		serverError(w, err)
		return
	}
	f.Close()
	if err := a.store.insertUpload(up); err != nil {
		os.Remove(a.partPath(up.ID))
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": up.ID, "offset": 0, "chunk_bytes": a.cfg.ChunkBytes})
}

func uploadStatus(w http.ResponseWriter, up *Upload) {
	w.Header().Set("Upload-Offset", strconv.FormatInt(up.Offset, 10))
	w.Header().Set("Upload-Length", strconv.FormatInt(up.Size, 10))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

// receiveChunk appends the request body at the declared offset. Bytes that
// arrive before a dropped connection are kept, so the client can resume.
// onComplete runs once all bytes are in and must turn the upload into a file.
func (a *App) receiveChunk(w http.ResponseWriter, r *http.Request, up *Upload, onComplete func(*Upload, string) (*File, error)) {
	unlock := a.lockUpload(up.ID)
	defer unlock()
	// Re-read under the lock: another request may have advanced it.
	up, err := a.store.getUpload(up.ID)
	if err != nil || up == nil {
		httpError(w, http.StatusNotFound, "upload not found")
		return
	}
	off, err := strconv.ParseInt(r.Header.Get("Upload-Offset"), 10, 64)
	if err != nil || off != up.Offset {
		w.Header().Set("Upload-Offset", strconv.FormatInt(up.Offset, 10))
		httpError(w, http.StatusConflict, "offset mismatch")
		return
	}
	h := sha256.New()
	if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(up.HashState); err != nil {
		serverError(w, err)
		return
	}
	f, err := os.OpenFile(a.partPath(up.ID), os.O_WRONLY, 0)
	if err != nil {
		serverError(w, err)
		return
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		f.Close()
		serverError(w, err)
		return
	}
	remaining := up.Size - off
	n, readErr, writeErr := copyChunk(f, h, io.LimitReader(r.Body, remaining))
	if cerr := f.Close(); writeErr == nil {
		writeErr = cerr
	}
	if writeErr != nil {
		serverError(w, writeErr) // offset not advanced; client retries this chunk
		return
	}
	state, _ := h.(encoding.BinaryMarshaler).MarshalBinary()
	up.Offset = off + n
	if err := a.store.advanceUpload(up.ID, up.Offset, state); err != nil {
		serverError(w, err)
		return
	}
	w.Header().Set("Upload-Offset", strconv.FormatInt(up.Offset, 10))
	if readErr != nil {
		httpError(w, http.StatusBadRequest, "upload interrupted; resume from Upload-Offset")
		return
	}
	if up.Offset < up.Size {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	file, err := onComplete(up, hex.EncodeToString(h.Sum(nil)))
	if err != nil {
		var he httpErr
		if errors.As(err, &he) {
			httpError(w, he.status, he.msg)
			return
		}
		serverError(w, err)
		return
	}
	a.uploadMu.Delete(up.ID)
	writeJSON(w, http.StatusCreated, file)
}

type httpErr struct {
	status int
	msg    string
}

func (e httpErr) Error() string { return e.msg }

func copyChunk(dst io.Writer, h hash.Hash, src io.Reader) (n int64, readErr, writeErr error) {
	buf := make([]byte, 256<<10)
	for {
		nr, er := src.Read(buf)
		if nr > 0 {
			if _, ew := dst.Write(buf[:nr]); ew != nil {
				return n, nil, ew
			}
			h.Write(buf[:nr])
			n += int64(nr)
		}
		if er == io.EOF {
			return n, nil, nil
		}
		if er != nil {
			return n, er, nil
		}
	}
}

// finishUpload moves a completed upload into place as a file (or as a new
// version of an existing file with the same name).
func (a *App) finishUpload(up *Upload, sum string, requestID *string) (*File, error) {
	f := &File{ID: randomToken(12), OwnerID: up.OwnerID, FolderID: up.FolderID, Name: up.Name, Size: up.Size,
		SHA256: sum, Mime: detectMime(up.Name), CreatedAt: now(), ExpiresAt: up.ExpiresAt,
		RequestID: requestID, Uploader: up.Uploader}
	if f.FolderID != nil {
		if live, err := a.store.folderLive(*f.FolderID); err != nil {
			return nil, err
		} else if !live {
			f.FolderID = nil // destination was trashed meanwhile: land in the root
		}
	}
	file, err := a.commitFile(a.partPath(up.ID), f)
	if err != nil {
		return nil, err
	}
	a.store.deleteUpload(up.ID) // before the quota check: in-progress uploads count as used
	if !file.unchanged {
		a.alertQuota(file.OwnerID, up.Size)
	}
	return file, nil
}

func (a *App) cancelUpload(id string) {
	unlock := a.lockUpload(id)
	defer unlock()
	a.store.deleteUpload(id)
	os.Remove(a.partPath(id))
	a.uploadMu.Delete(id)
}

// ---------- owner endpoints ----------

func (a *App) ownedUpload(w http.ResponseWriter, r *http.Request, u *User) *Upload {
	up, err := a.store.getUpload(r.PathValue("id"))
	if err != nil {
		serverError(w, err)
		return nil
	}
	if up == nil || up.OwnerID != u.ID || up.RequestID != nil {
		httpError(w, http.StatusNotFound, "upload not found")
		return nil
	}
	return up
}

func (a *App) handleOwnerCreateUpload(w http.ResponseWriter, r *http.Request, u *User) {
	var body newUploadReq
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	expires, err := parseHours(body.ExpiresInHours)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid expiry")
		return
	}
	folderID, ok := a.destFolder(w, body.FolderID, u)
	if !ok {
		return
	}
	body.Uploader = ""
	a.startUpload(w, body, u.ID, folderID, nil, expires)
}

func (a *App) handleOwnerUploadStatus(w http.ResponseWriter, r *http.Request, u *User) {
	if up := a.ownedUpload(w, r, u); up != nil {
		uploadStatus(w, up)
	}
}

func (a *App) handleOwnerUploadChunk(w http.ResponseWriter, r *http.Request, u *User) {
	up := a.ownedUpload(w, r, u)
	if up == nil {
		return
	}
	a.receiveChunk(w, r, up, func(up *Upload, sum string) (*File, error) {
		f, err := a.finishUpload(up, sum, nil)
		if err == nil {
			detail := humanSize(f.Size)
			if f.Version > 1 {
				detail += ", version " + strconv.FormatInt(f.Version, 10)
			}
			a.audit(r, u, "file.upload", f.Name, detail)
		}
		return f, err
	})
}

func (a *App) handleOwnerCancelUpload(w http.ResponseWriter, r *http.Request, u *User) {
	if up := a.ownedUpload(w, r, u); up != nil {
		a.cancelUpload(up.ID)
		w.WriteHeader(http.StatusNoContent)
	}
}

// cancelUploadLocked is cancelUpload for callers already holding the lock.
func (a *App) cancelUploadLocked(id string) {
	a.store.deleteUpload(id)
	os.Remove(a.partPath(id))
}
