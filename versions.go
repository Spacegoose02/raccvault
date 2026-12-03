package main

import (
	"net/http"
	"strconv"
)

func (a *App) handleListVersions(w http.ResponseWriter, r *http.Request, u *User) {
	f := a.ownedFile(w, r, u)
	if f == nil {
		return
	}
	vs, err := a.store.listVersions(f.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	cur := &Version{ID: "", FileID: f.ID, Version: f.Version, Size: f.Size, SHA256: f.SHA256, Mime: f.Mime,
		Uploader: f.Uploader, CreatedAt: f.CreatedAt, Current: true}
	writeJSON(w, http.StatusOK, append([]*Version{cur}, vs...))
}

// ownedVersion loads a version and its file, checking ownership.
func (a *App) ownedVersion(w http.ResponseWriter, r *http.Request, u *User) (*Version, *File) {
	v, err := a.store.getVersion(r.PathValue("id"))
	if err != nil {
		serverError(w, err)
		return nil, nil
	}
	var f *File
	if v != nil {
		if f, err = a.store.getFile(v.FileID); err != nil {
			serverError(w, err)
			return nil, nil
		}
	}
	if v == nil || f == nil || (f.OwnerID != u.ID && !u.IsAdmin) {
		httpError(w, http.StatusNotFound, "version not found")
		return nil, nil
	}
	return v, f
}

func (a *App) handleVersionDownload(w http.ResponseWriter, r *http.Request, u *User) {
	v, f := a.ownedVersion(w, r, u)
	if v == nil {
		return
	}
	old := *f
	old.SHA256, old.Size, old.Mime, old.CreatedAt, old.Scan = v.SHA256, v.Size, v.Mime, v.CreatedAt, ""
	a.serveFile(w, r, &old, false)
}

// handleVersionRestore makes an old version current again. The current
// content is kept as a version, so nothing is lost.
func (a *App) handleVersionRestore(w http.ResponseWriter, r *http.Request, u *User) {
	v, f := a.ownedVersion(w, r, u)
	if v == nil {
		return
	}
	dropped, err := a.store.pushVersion(f, v.Size, v.SHA256, v.Mime, v.Uploader, 0)
	if err != nil {
		serverError(w, err)
		return
	}
	a.store.deleteVersion(v.ID)
	if max := a.settings().MaxVersions; max > 0 {
		if vs, err := a.store.listVersions(f.ID); err == nil {
			for _, old := range vs[min(len(vs), max):] {
				a.store.deleteVersion(old.ID)
				dropped = append(dropped, old.SHA256)
			}
		}
	}
	for _, sha := range dropped {
		a.releaseBlob(sha)
	}
	if a.settings().ClamAV.Enabled {
		a.store.setScan(f.ID, "pending", "")
	}
	a.kick()
	a.audit(r, u, "file.restore_version", f.Name, "version "+strconv.FormatInt(v.Version, 10))
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleVersionDelete(w http.ResponseWriter, r *http.Request, u *User) {
	v, f := a.ownedVersion(w, r, u)
	if v == nil {
		return
	}
	if err := a.store.deleteVersion(v.ID); err != nil {
		serverError(w, err)
		return
	}
	a.releaseBlob(v.SHA256)
	a.audit(r, u, "file.delete_version", f.Name, "version "+strconv.FormatInt(v.Version, 10))
	w.WriteHeader(http.StatusNoContent)
}
