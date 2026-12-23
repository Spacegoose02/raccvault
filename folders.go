package main

import (
	"archive/zip"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"strings"
	"time"
)

func (a *App) ownedFolder(w http.ResponseWriter, id string, u *User) (*Folder, bool) {
	d, err := a.store.getFolder(id)
	if err != nil {
		serverError(w, err)
		return nil, false
	}
	if d == nil || (d.OwnerID != u.ID && !u.IsAdmin) {
		httpError(w, http.StatusNotFound, "folder not found")
		return nil, false
	}
	return d, true
}

func (a *App) handleAllFolders(w http.ResponseWriter, r *http.Request, u *User) {
	folders, err := a.store.allFolders(u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, folders)
}

func (a *App) handleCreateFolder(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct {
		Name     string `json:"name"`
		ParentID string `json:"parent_id"`
	}
	if err := decodeJSON(r, &body); err != nil || !validName(body.Name) {
		httpError(w, http.StatusBadRequest, "invalid folder name")
		return
	}
	parent, ok := a.destFolder(w, body.ParentID, u)
	if !ok {
		return
	}
	a.blobs.mu.Lock()
	defer a.blobs.mu.Unlock()
	d := &Folder{ID: randomToken(9), OwnerID: u.ID, ParentID: parent, Name: strings.TrimSpace(body.Name), CreatedAt: now(), Shares: []*Share{}}
	if !a.folderNameFree(w, u.ID, parent, d.Name) {
		return
	}
	if err := a.store.insertFolder(d); err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "folder.create", d.Name, "")
	writeJSON(w, http.StatusCreated, d)
}

func (a *App) handleUpdateFolder(w http.ResponseWriter, r *http.Request, u *User) {
	d, ok := a.ownedFolder(w, r.PathValue("id"), u)
	if !ok {
		return
	}
	var body struct {
		Name     *string `json:"name"`
		ParentID *string `json:"parent_id"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	name, parent := d.Name, d.ParentID
	if body.Name != nil {
		if !validName(*body.Name) {
			httpError(w, http.StatusBadRequest, "invalid folder name")
			return
		}
		name = strings.TrimSpace(*body.Name)
	}
	if body.ParentID != nil {
		if parent, ok = a.destFolder(w, *body.ParentID, u); !ok {
			return
		}
		if parent != nil {
			// Refuse to move a folder into itself or one of its descendants.
			chain, err := a.store.ancestors(*parent)
			if err != nil {
				serverError(w, err)
				return
			}
			for _, c := range chain {
				if c.ID == d.ID {
					httpError(w, http.StatusBadRequest, "can't move a folder into itself")
					return
				}
			}
		}
	}
	a.blobs.mu.Lock()
	defer a.blobs.mu.Unlock()
	if (name != d.Name || !sameFolder(parent, d.ParentID)) && !a.folderNameFree(w, d.OwnerID, parent, name) {
		return
	}
	if err := a.store.updateFolder(d.ID, name, parent); err != nil {
		serverError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func sameFolder(a, b *string) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

// folderNameFree refuses a name another folder in parent already has.
func (a *App) folderNameFree(w http.ResponseWriter, ownerID int64, parent *string, name string) bool {
	id, err := a.store.childFolder(ownerID, parent, name)
	if err != nil {
		serverError(w, err)
		return false
	}
	if id != "" {
		httpError(w, http.StatusConflict, "there's already a folder called \""+name+"\" there")
		return false
	}
	return true
}

// ensureFolder finds a folder by name inside parent, or creates it.
func (a *App) ensureFolder(ownerID int64, parent *string, name string) (string, error) {
	a.blobs.mu.Lock()
	defer a.blobs.mu.Unlock()
	id, err := a.store.childFolder(ownerID, parent, name)
	if err != nil || id != "" {
		return id, err
	}
	d := &Folder{ID: randomToken(9), OwnerID: ownerID, ParentID: parent, Name: name, CreatedAt: now()}
	return d.ID, a.store.insertFolder(d)
}

func (a *App) handleTrashFolder(w http.ResponseWriter, r *http.Request, u *User) {
	d, ok := a.ownedFolder(w, r.PathValue("id"), u)
	if !ok {
		return
	}
	if err := a.store.trashFolder(d.ID); err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "folder.trash", d.Name, "")
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleOwnerZip(w http.ResponseWriter, r *http.Request, u *User) {
	d, ok := a.ownedFolder(w, r.PathValue("id"), u)
	if !ok {
		return
	}
	a.streamZip(w, d)
}

// streamZip writes a folder tree as a zip, generated on the fly. Files are
// stored uncompressed: most large uploads (video, photos, archives) don't
// compress, and this keeps CPU low on NAS hardware.
func (a *App) streamZip(w http.ResponseWriter, d *Folder) {
	files, err := a.store.treeFiles(d.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	a.streamZipFiles(w, d.Name, files)
}

// streamZipFiles zips files (Path relative to the folder) under a top-level
// folder called name.
func (a *App) streamZipFiles(w http.ResponseWriter, name string, files []*File) {
	d := &Folder{Name: name}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": d.Name + ".zip"}))
	w.Header().Set("Cache-Control", "no-store")
	zw := zip.NewWriter(w)
	seen := map[string]int{}
	for _, f := range files {
		name := d.Name + "/" + f.Path
		if n := seen[strings.ToLower(name)]; n > 0 {
			ext := ""
			if i := strings.LastIndex(name, "."); i > strings.LastIndex(name, "/") {
				name, ext = name[:i], name[i:]
			}
			name = fmt.Sprintf("%s (%d)%s", name, n+1, ext)
		}
		seen[strings.ToLower(d.Name+"/"+f.Path)]++
		hw, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Modified: time.Unix(f.CreatedAt, 0)})
		if err != nil {
			log.Printf("zip: %v", err)
			return
		}
		if f.Scan == "infected" {
			continue
		}
		fh, err := a.openContent(f)
		if err != nil {
			log.Printf("zip open %s: %v", f.ID, err)
			continue
		}
		_, err = io.Copy(hw, fh)
		fh.Close()
		if err != nil {
			return // client went away
		}
	}
	zw.Close()
}

// ---------- trash ----------

func (a *App) handleListTrash(w http.ResponseWriter, r *http.Request, u *User) {
	folders, files, err := a.store.listTrash(u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"folders": folders, "files": files, "trash_days": a.settings().TrashDays})
}

type trashItems struct {
	Files   []string `json:"files"`
	Folders []string `json:"folders"`
	All     bool     `json:"all"`
}

func (a *App) handleRestore(w http.ResponseWriter, r *http.Request, u *User) {
	var body trashItems
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	a.blobs.mu.Lock()
	defer a.blobs.mu.Unlock()
	for _, id := range body.Folders {
		if d, err := a.store.getFolder(id); err == nil && d != nil && d.DeletedAt != nil && (d.OwnerID == u.ID || u.IsAdmin) {
			if err := a.store.restoreFolder(d); err != nil {
				serverError(w, err)
				return
			}
			a.audit(r, u, "folder.restore", d.Name, "")
		}
	}
	for _, id := range body.Files {
		if f, err := a.store.getFile(id); err == nil && f != nil && f.DeletedAt != nil && (f.OwnerID == u.ID || u.IsAdmin) {
			if err := a.store.restoreFile(f); err != nil {
				serverError(w, err)
				return
			}
			a.audit(r, u, "file.restore", f.Name, "")
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handlePurge(w http.ResponseWriter, r *http.Request, u *User) {
	var body trashItems
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	if body.All {
		folders, files, err := a.store.listTrash(u.ID)
		if err != nil {
			serverError(w, err)
			return
		}
		body.Folders, body.Files = nil, nil
		for _, d := range folders {
			body.Folders = append(body.Folders, d.ID)
		}
		for _, f := range files {
			body.Files = append(body.Files, f.ID)
		}
	}
	for _, id := range body.Folders {
		if d, err := a.store.getFolder(id); err == nil && d != nil && d.DeletedAt != nil && (d.OwnerID == u.ID || u.IsAdmin) {
			a.purgeFolder(id)
			a.audit(r, u, "folder.purge", d.Name, "")
		}
	}
	for _, id := range body.Files {
		if f, err := a.store.getFile(id); err == nil && f != nil && f.DeletedAt != nil && (f.OwnerID == u.ID || u.IsAdmin) {
			a.purgeFile(id)
			a.audit(r, u, "file.purge", f.Name, "")
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) purgeFile(id string) {
	f, err := a.store.getFile(id)
	if err != nil || f == nil {
		return
	}
	shas, _ := a.store.versionSHAs(id)
	if err := a.store.deleteFileRow(id); err != nil {
		log.Printf("purge file %s: %v", id, err)
		return
	}
	a.releaseBlob(f.SHA256)
	for _, sha := range shas {
		a.releaseBlob(sha)
	}
}

// purgeFolder permanently deletes a folder, its subfolders and their files.
func (a *App) purgeFolder(id string) {
	ids, err := a.store.allTreeFileIDs(id)
	if err != nil {
		log.Printf("purge folder %s: %v", id, err)
		return
	}
	for _, fid := range ids {
		a.purgeFile(fid)
	}
	if err := a.store.deleteFolderRow(id); err != nil { // cascades to subfolders and shares
		log.Printf("purge folder %s: %v", id, err)
	}
}
