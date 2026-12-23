package main

import (
	"net/http"
	"strings"
)

// Endpoints used by the raccvault-sync desktop client (cmd/raccvault-sync).

type syncEntry struct {
	ID      string `json:"id"`
	Path    string `json:"path"` // relative to the synced folder, with /
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	Version int64  `json:"version"`
	Updated int64  `json:"updated"`
}

// handleSyncFolder finds or creates a folder by path ("Phone/Camera"),
// creating any missing parents, and returns its id.
func (a *App) handleSyncFolder(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct {
		ParentID string `json:"parent_id"`
		Path     string `json:"path"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	parent, ok := a.destFolder(w, body.ParentID, u)
	if !ok {
		return
	}
	for _, part := range strings.Split(strings.Trim(strings.ReplaceAll(body.Path, "\\", "/"), "/"), "/") {
		if part == "" {
			continue
		}
		if !validName(part) {
			httpError(w, http.StatusBadRequest, "invalid folder name "+part)
			return
		}
		id, err := a.ensureFolder(u.ID, parent, part)
		if err != nil {
			serverError(w, err)
			return
		}
		parent = &id
	}
	if parent == nil {
		writeJSON(w, http.StatusOK, map[string]string{"id": ""})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": *parent})
}

// handleSyncRemoveFolder moves a folder to the trash if it's empty. The sync
// app calls it for folders deleted on the computer; a folder that still holds
// something (say, a file uploaded meanwhile) is left alone.
func (a *App) handleSyncRemoveFolder(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct {
		ParentID string `json:"parent_id"`
		Path     string `json:"path"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	id, ok := a.destFolder(w, body.ParentID, u)
	if !ok {
		return
	}
	for _, part := range strings.Split(body.Path, "/") {
		child, err := a.store.childFolder(u.ID, id, part)
		if err != nil {
			serverError(w, err)
			return
		}
		if child == "" {
			httpError(w, http.StatusNotFound, "folder not found")
			return
		}
		id = &child
	}
	a.blobs.mu.Lock()
	removed, err := a.store.trashEmptyFolder(*id)
	a.blobs.mu.Unlock()
	if err != nil {
		serverError(w, err)
		return
	}
	if !removed {
		httpError(w, http.StatusConflict, "the folder isn't empty")
		return
	}
	a.audit(r, u, "folder.trash", body.Path, "empty, removed by the sync app")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Store) trashEmptyFolder(id string) (bool, error) {
	res, err := s.db.Exec(`UPDATE folders SET deleted_at=? WHERE id=? AND deleted_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM files WHERE folder_id=folders.id AND deleted_at IS NULL)
		AND NOT EXISTS (SELECT 1 FROM folders d WHERE d.parent_id=folders.id AND d.deleted_at IS NULL)`, now(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// handleSyncTree lists every live file under a folder ("" = everything at
// the top level and below) with its relative path and hash.
func (a *App) handleSyncTree(w http.ResponseWriter, r *http.Request, u *User) {
	id := r.URL.Query().Get("folder")
	var files []*File
	var folders []string
	var err error
	if id == "" {
		files, folders, err = a.store.rootTree(u.ID)
	} else {
		d, ok := a.ownedFolder(w, id, u)
		if !ok {
			return
		}
		if live, _ := a.store.folderLive(d.ID); !live {
			httpError(w, http.StatusNotFound, "folder is in the trash")
			return
		}
		files, err = a.store.treeFiles(d.ID)
		if err == nil {
			folders, err = a.store.treeFolders(d.ID)
		}
	}
	if err != nil {
		serverError(w, err)
		return
	}
	out := make([]syncEntry, 0, len(files))
	for _, f := range files {
		out = append(out, syncEntry{ID: f.ID, Path: f.Path, Size: f.Size, SHA256: f.SHA256, Version: f.Version, Updated: f.CreatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": out, "folders": folders})
}

// treeFolders lists live subfolder paths under folderID (relative, with /).
func (s *Store) treeFolders(folderID string) ([]string, error) {
	return s.ids(`WITH RECURSIVE tree(id, path) AS (
			SELECT id, '' FROM folders WHERE id=?
			UNION ALL SELECT d.id, CASE WHEN tree.path='' THEN d.name ELSE tree.path || '/' || d.name END
			FROM folders d JOIN tree ON d.parent_id=tree.id WHERE d.deleted_at IS NULL
		) SELECT path FROM tree WHERE path!='' ORDER BY path`, folderID)
}

// rootTree is treeFiles/treeFolders for a user's whole space.
func (s *Store) rootTree(ownerID int64) ([]*File, []string, error) {
	rows, err := s.db.Query(liveTree+`SELECT COALESCE(tree.path || '/', ''), `+fileCols+` FROM files f
		LEFT JOIN tree ON f.folder_id=tree.id
		WHERE f.owner_id=? AND f.deleted_at IS NULL AND (f.folder_id IS NULL OR tree.id IS NOT NULL)
		AND (f.expires_at IS NULL OR f.expires_at>?)`, ownerID, ownerID, now())
	if err != nil {
		return nil, nil, err
	}
	files := []*File{}
	for rows.Next() {
		var p string
		f, err := scanFile(prefixScanner{rows, &p})
		if err != nil {
			rows.Close()
			return nil, nil, err
		}
		f.Path = p + f.Name
		files = append(files, f)
	}
	rows.Close()
	folders, err := s.ids(liveTree+`SELECT path FROM tree ORDER BY path`, ownerID)
	return files, folders, err
}

// handleSyncLink creates a file from content the user already stores (same
// SHA-256), so moves and copies don't re-upload. Only the caller's own
// content counts, so a hash alone never unlocks someone else's file.
func (a *App) handleSyncLink(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct {
		SHA256   string `json:"sha256"`
		Name     string `json:"name"`
		FolderID string `json:"folder_id"`
	}
	if err := decodeJSON(r, &body); err != nil || len(body.SHA256) != 64 || !validName(body.Name) {
		httpError(w, http.StatusBadRequest, "sha256 and name are required")
		return
	}
	folder, ok := a.destFolder(w, body.FolderID, u)
	if !ok {
		return
	}
	size, mime, found, err := a.store.ownedBlob(u.ID, strings.ToLower(body.SHA256))
	if err != nil {
		serverError(w, err)
		return
	}
	if !found || !pathExists(a.blobPath(strings.ToLower(body.SHA256))) {
		httpError(w, http.StatusNotFound, "no such content; upload it")
		return
	}
	if !a.checkQuota(w, u.ID, size) {
		return
	}
	name := sanitizeName(body.Name)
	f := &File{ID: randomToken(12), OwnerID: u.ID, FolderID: folder, Name: name, Size: size,
		SHA256: strings.ToLower(body.SHA256), Mime: mime, CreatedAt: now()}
	if mime == "" || mime == "application/octet-stream" {
		f.Mime = detectMime(name)
	}
	// commitFile wants a temp file to move into place; the blob already
	// exists, so hand it a throwaway one that storeBlob will delete.
	tmp, err := a.emptyTemp()
	if err != nil {
		serverError(w, err)
		return
	}
	file, err := a.commitFile(tmp, f)
	if err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "file.upload", file.Name, humanSize(file.Size)+", linked")
	writeJSON(w, http.StatusCreated, file)
}

func (s *Store) ownedBlob(userID int64, sha string) (size int64, mime string, found bool, err error) {
	err = s.db.QueryRow(`SELECT size, mime FROM files WHERE owner_id=? AND sha256=? UNION ALL
		SELECT v.size, v.mime FROM file_versions v JOIN files f ON f.id=v.file_id WHERE f.owner_id=? AND v.sha256=? LIMIT 1`,
		userID, sha, userID, sha).Scan(&size, &mime)
	if err != nil {
		if strings.Contains(err.Error(), "no rows") {
			return 0, "", false, nil
		}
		return 0, "", false, err
	}
	return size, mime, true, nil
}
