package main

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
)

// Sharing with other RaccVault users ("people"). The owner keeps the
// files; recipients see them under Shared with me, can download, preview
// and zip them, and, if allowed, upload into a shared folder (counting
// against the owner's storage).

const migrationV9 = `
CREATE TABLE user_shares (
	id TEXT PRIMARY KEY,
	owner_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	recipient_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	file_id TEXT REFERENCES files(id) ON DELETE CASCADE,
	folder_id TEXT REFERENCES folders(id) ON DELETE CASCADE,
	can_edit INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	CHECK ((file_id IS NOT NULL) + (folder_id IS NOT NULL) = 1)
);
CREATE UNIQUE INDEX idx_user_shares_item ON user_shares(recipient_id, COALESCE(file_id, ''), COALESCE(folder_id, ''));
CREATE INDEX idx_user_shares_file ON user_shares(file_id);
CREATE INDEX idx_user_shares_folder ON user_shares(folder_id);
`

type PeerShare struct {
	ID        string  `json:"id"`
	OwnerID   int64   `json:"-"`
	Recipient int64   `json:"-"`
	FileID    *string `json:"file_id"`
	FolderID  *string `json:"folder_id"`
	CanEdit   bool    `json:"can_edit"`
	CreatedAt int64   `json:"created_at"`
	// Filled in for listings.
	Username    string  `json:"username,omitempty"`     // the recipient (owner's view)
	DisplayName string  `json:"display_name,omitempty"` // the recipient (owner's view)
	Owner       string  `json:"owner,omitempty"`        // the owner (recipient's view)
	File        *File   `json:"file,omitempty"`
	Folder      *Folder `json:"folder,omitempty"`
}

const peerCols = `p.id, p.owner_id, p.recipient_id, p.file_id, p.folder_id, p.can_edit, p.created_at`

func scanPeer(sc interface{ Scan(...any) error }, extra ...any) (*PeerShare, error) {
	var p PeerShare
	var file, folder sql.NullString
	dst := append([]any{&p.ID, &p.OwnerID, &p.Recipient, &file, &folder, &p.CanEdit, &p.CreatedAt}, extra...)
	if err := sc.Scan(dst...); err != nil {
		return nil, err
	}
	if file.Valid {
		p.FileID = &file.String
	}
	if folder.Valid {
		p.FolderID = &folder.String
	}
	return &p, nil
}

func (s *Store) queryPeers(q string, args ...any) ([]*PeerShare, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PeerShare{}
	for rows.Next() {
		var a, b string
		p, err := scanPeer(rows, &a, &b)
		if err != nil {
			return nil, err
		}
		p.Username, p.DisplayName = a, b
		out = append(out, p)
	}
	return out, rows.Err()
}

// itemPeers lists who an item is shared with.
func (s *Store) itemPeers(col, id string) ([]*PeerShare, error) {
	return s.queryPeers(`SELECT `+peerCols+`, u.username, u.display_name FROM user_shares p
		JOIN users u ON u.id=p.recipient_id WHERE p.`+col+`=? ORDER BY u.username`, id)
}

// folderGrant finds the share that gives recipient access to a folder (the
// folder itself or any folder above it). Trashed folders give no access.
func (s *Store) folderGrant(recipient int64, folderID string) (*PeerShare, []*Folder, error) {
	chain, err := s.ancestors(folderID)
	if err != nil || len(chain) == 0 {
		return nil, nil, err
	}
	for _, d := range chain {
		if d.DeletedAt != nil {
			return nil, nil, nil
		}
	}
	// Nearest grant wins, so the breadcrumbs start at the shared folder.
	for i := len(chain) - 1; i >= 0; i-- {
		p, err := scanPeer(s.db.QueryRow(`SELECT `+peerCols+` FROM user_shares p WHERE p.recipient_id=? AND p.folder_id=?`, recipient, chain[i].ID))
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		return p, chain[i:], nil
	}
	return nil, nil, nil
}

func (s *Store) fileGrant(recipient int64, f *File) (*PeerShare, error) {
	if f == nil || f.DeletedAt != nil {
		return nil, nil
	}
	p, err := scanPeer(s.db.QueryRow(`SELECT `+peerCols+` FROM user_shares p WHERE p.recipient_id=? AND p.file_id=?`, recipient, f.ID))
	if err == nil {
		if f.FolderID != nil {
			if live, err := s.folderLive(*f.FolderID); err != nil || !live {
				return nil, err
			}
		}
		return p, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if f.FolderID == nil {
		return nil, nil
	}
	p, _, err = s.folderGrant(recipient, *f.FolderID)
	return p, err
}

// ---------- owner side ----------

// handlePeople lists the other active accounts, for the "share with" box.
func (a *App) handlePeople(w http.ResponseWriter, r *http.Request, u *User) {
	rows, err := a.store.db.Query(`SELECT username, display_name FROM users WHERE id<>? AND disabled=0 ORDER BY username`, u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	defer rows.Close()
	out := []map[string]string{}
	for rows.Next() {
		var name, display string
		if rows.Scan(&name, &display) == nil {
			out = append(out, map[string]string{"username": name, "display_name": display})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// peerItem resolves /api/files/{id}/people or /api/folders/{id}/people to
// an item the caller owns.
func (a *App) peerItem(w http.ResponseWriter, r *http.Request, u *User) (col, id, name string, owner int64, ok bool) {
	if strings.HasPrefix(r.URL.Path, "/api/folders/") {
		d, found := a.ownedFolder(w, r.PathValue("id"), u)
		if !found {
			return
		}
		return "folder_id", d.ID, d.Name, d.OwnerID, true
	}
	f := a.ownedFile(w, r, u)
	if f == nil {
		return
	}
	return "file_id", f.ID, f.Name, f.OwnerID, true
}

func (a *App) handleListPeers(w http.ResponseWriter, r *http.Request, u *User) {
	col, id, _, _, ok := a.peerItem(w, r, u)
	if !ok {
		return
	}
	peers, err := a.store.itemPeers(col, id)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, peers)
}

func (a *App) handleAddPeer(w http.ResponseWriter, r *http.Request, u *User) {
	col, id, name, owner, ok := a.peerItem(w, r, u)
	if !ok {
		return
	}
	var body struct {
		Username string `json:"username"`
		CanEdit  bool   `json:"can_edit"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	to, err := a.store.getUserByName(strings.TrimSpace(body.Username))
	if err != nil {
		serverError(w, err)
		return
	}
	if to == nil || to.Disabled {
		httpError(w, http.StatusNotFound, "there's no active user called "+strings.TrimSpace(body.Username))
		return
	}
	if to.ID == owner {
		httpError(w, http.StatusBadRequest, "that's the owner")
		return
	}
	p := &PeerShare{ID: randomToken(9), OwnerID: owner, Recipient: to.ID, CanEdit: body.CanEdit && col == "folder_id", CreatedAt: now()}
	if col == "file_id" {
		p.FileID = &id
	} else {
		p.FolderID = &id
	}
	// Sharing again with the same person just updates the permission.
	_, err = a.store.db.Exec(`INSERT INTO user_shares(id,owner_id,recipient_id,file_id,folder_id,can_edit,created_at) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(recipient_id, COALESCE(file_id, ''), COALESCE(folder_id, '')) DO UPDATE SET can_edit=excluded.can_edit`,
		p.ID, p.OwnerID, p.Recipient, p.FileID, p.FolderID, p.CanEdit, p.CreatedAt)
	if err != nil {
		serverError(w, err)
		return
	}
	detail := "with " + to.Username
	if p.CanEdit {
		detail += " (can upload)"
	}
	a.audit(r, u, "share.people", name, detail)
	peers, _ := a.store.itemPeers(col, id)
	writeJSON(w, http.StatusOK, peers)
}

// handleRemovePeer stops sharing: the owner (or an admin) can remove anyone,
// and a recipient can remove themselves.
func (a *App) handleRemovePeer(w http.ResponseWriter, r *http.Request, u *User) {
	p, err := scanPeer(a.store.db.QueryRow(`SELECT `+peerCols+` FROM user_shares p WHERE p.id=?`, r.PathValue("id")))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && p.OwnerID != u.ID && p.Recipient != u.ID && !u.IsAdmin) {
		httpError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		serverError(w, err)
		return
	}
	if _, err := a.store.db.Exec(`DELETE FROM user_shares WHERE id=?`, p.ID); err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "share.people.remove", "", "")
	w.WriteHeader(http.StatusNoContent)
}

// ---------- recipient side ----------

func (a *App) handleSharedWithMe(w http.ResponseWriter, r *http.Request, u *User) {
	peers, err := a.store.queryPeers(`SELECT `+peerCols+`, o.username, o.display_name FROM user_shares p
		JOIN users o ON o.id=p.owner_id WHERE p.recipient_id=? AND o.disabled=0 ORDER BY p.created_at DESC`, u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	out := []*PeerShare{}
	for _, p := range peers {
		p.Owner = p.DisplayName
		if p.Owner == "" {
			p.Owner = p.Username
		}
		p.Username, p.DisplayName = "", ""
		if p.FileID != nil {
			f, err := a.store.getFile(*p.FileID)
			if err != nil {
				serverError(w, err)
				return
			}
			if g, _ := a.store.fileGrant(u.ID, f); g == nil {
				continue // in the owner's trash
			}
			p.File = f
		} else {
			d, err := a.store.getFolder(*p.FolderID)
			if err != nil {
				serverError(w, err)
				return
			}
			if live, _ := a.store.folderLive(d.ID); !live {
				continue
			}
			p.Folder = d
		}
		out = append(out, p)
	}
	writeJSON(w, http.StatusOK, out)
}

// sharedFolder checks access to a folder shared with u (directly or from
// above) and returns the grant and the path from the shared folder down.
func (a *App) sharedFolder(w http.ResponseWriter, u *User, id string) (*PeerShare, []*Folder, bool) {
	g, chain, err := a.store.folderGrant(u.ID, id)
	if err != nil {
		serverError(w, err)
		return nil, nil, false
	}
	if g == nil {
		httpError(w, http.StatusNotFound, "folder not found")
		return nil, nil, false
	}
	return g, chain, true
}

func (a *App) handleSharedBrowse(w http.ResponseWriter, r *http.Request, u *User) {
	id := r.URL.Query().Get("folder")
	g, chain, ok := a.sharedFolder(w, u, id)
	if !ok {
		return
	}
	sort, order := r.URL.Query().Get("sort"), r.URL.Query().Get("order")
	d := chain[len(chain)-1]
	folders, err := a.store.listSubfolders(d.OwnerID, d.ID, sort, order)
	if err != nil {
		serverError(w, err)
		return
	}
	files, err := a.store.listFolderFiles(d.OwnerID, d.ID, sort, order)
	if err != nil {
		serverError(w, err)
		return
	}
	// Recipients don't see the owner's share links.
	for _, f := range files {
		f.Shares = nil
	}
	for _, f := range folders {
		f.Shares = nil
	}
	owner, _ := a.store.getUser(d.OwnerID)
	ownerName := ""
	if owner != nil {
		ownerName = owner.DisplayName
		if ownerName == "" {
			ownerName = owner.Username
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"breadcrumbs": chain, "folders": folders, "files": files,
		"can_edit": g.CanEdit, "owner": ownerName, "grant_id": g.ID})
}

func (a *App) sharedFile(w http.ResponseWriter, r *http.Request, u *User) *File {
	f, err := a.store.getFile(r.PathValue("id"))
	if err != nil {
		serverError(w, err)
		return nil
	}
	g, err := a.store.fileGrant(u.ID, f)
	if err != nil {
		serverError(w, err)
		return nil
	}
	if g == nil {
		httpError(w, http.StatusNotFound, "file not found")
		return nil
	}
	return f
}

func (a *App) handleSharedDownload(w http.ResponseWriter, r *http.Request, u *User) {
	if f := a.sharedFile(w, r, u); f != nil {
		a.audit(r, u, "file.download", f.Name, "shared with me")
		a.serveFile(w, r, f, false)
	}
}

func (a *App) handleSharedPreview(w http.ResponseWriter, r *http.Request, u *User) {
	if f := a.sharedFile(w, r, u); f != nil {
		a.serveFile(w, r, f, true)
	}
}

func (a *App) handleSharedZip(w http.ResponseWriter, r *http.Request, u *User) {
	_, chain, ok := a.sharedFolder(w, u, r.PathValue("id"))
	if !ok {
		return
	}
	a.streamZip(w, chain[len(chain)-1])
}

// Uploads into a folder shared with "can upload". The file belongs to the
// folder's owner; the upload remembers who started it.
func (a *App) handleSharedCreateUpload(w http.ResponseWriter, r *http.Request, u *User) {
	var body newUploadReq
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	g, chain, ok := a.sharedFolder(w, u, body.FolderID)
	if !ok {
		return
	}
	if !g.CanEdit {
		httpError(w, http.StatusForbidden, "you can view this folder but not upload to it")
		return
	}
	d := chain[len(chain)-1]
	body.Uploader = u.Username
	a.startUpload(w, body, d.OwnerID, &d.ID, nil, nil)
}

func (a *App) sharedUpload(w http.ResponseWriter, r *http.Request, u *User) *Upload {
	up, err := a.store.getUpload(r.PathValue("id"))
	if err != nil {
		serverError(w, err)
		return nil
	}
	if up == nil || up.RequestID != nil || up.OwnerID == u.ID || up.Uploader != u.Username || up.FolderID == nil {
		httpError(w, http.StatusNotFound, "upload not found")
		return nil
	}
	if g, _, err := a.store.folderGrant(u.ID, *up.FolderID); err != nil || g == nil || !g.CanEdit {
		httpError(w, http.StatusNotFound, "upload not found")
		return nil
	}
	return up
}

func (a *App) handleSharedUploadStatus(w http.ResponseWriter, r *http.Request, u *User) {
	if up := a.sharedUpload(w, r, u); up != nil {
		uploadStatus(w, up)
	}
}

func (a *App) handleSharedUploadChunk(w http.ResponseWriter, r *http.Request, u *User) {
	up := a.sharedUpload(w, r, u)
	if up == nil {
		return
	}
	a.receiveChunk(w, r, up, func(up *Upload, sum string) (*File, error) {
		f, err := a.finishUpload(up, sum, nil)
		if err == nil {
			a.audit(r, u, "file.upload", f.Name, humanSize(f.Size)+", into a folder shared with them")
		}
		return f, err
	})
}

func (a *App) handleSharedCancelUpload(w http.ResponseWriter, r *http.Request, u *User) {
	if up := a.sharedUpload(w, r, u); up != nil {
		a.cancelUpload(up.ID)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Store) getUserByName(name string) (*User, error) {
	u, err := scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users u WHERE u.username=? COLLATE NOCASE`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}
