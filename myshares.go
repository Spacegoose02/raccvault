package main

import (
	"database/sql"
	"net/http"
	"os"
)

// "My shares": every share link a user has made, in one place, with what it
// points at and whether it still works.

type shareListing struct {
	*Share
	Kind     string  `json:"kind"` // "file", "folder" or "library"
	Name     string  `json:"name"`
	Size     int64   `json:"size,omitempty"`
	Location *string `json:"location"` // folder to open in the file browser ("" / nil = top level)
	Status   string  `json:"status"`   // active, expired, used_up, trashed
}

func (s *Store) listUserShares(ownerID int64) ([]*shareListing, error) {
	rows, err := s.db.Query(`SELECT `+shareCols+`,
			COALESCE(f.name, d.name, ''), COALESCE(f.size, 0),
			CASE WHEN f.id IS NOT NULL THEN f.folder_id ELSE d.id END,
			COALESCE(f.deleted_at, d.deleted_at), f.id IS NOT NULL
		FROM shares sh
		LEFT JOIN files f ON f.id=sh.file_id
		LEFT JOIN folders d ON d.id=sh.folder_id
		WHERE (sh.library_id IS NULL AND COALESCE(f.owner_id, d.owner_id)=?) OR (sh.library_id IS NOT NULL AND sh.owner_id=?)
		ORDER BY sh.created_at DESC, sh.rowid DESC`, ownerID, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*shareListing{}
	for rows.Next() {
		var l shareListing
		var loc sql.NullString
		var deleted sql.NullInt64
		var isFile bool
		sh, err := scanShare(prefixScanner2{rows, []any{&l.Name, &l.Size, &loc, &deleted, &isFile}})
		if err != nil {
			return nil, err
		}
		l.Share = sh
		if loc.Valid {
			l.Location = &loc.String
		}
		l.Kind = "folder"
		if isFile {
			l.Kind = "file"
		} else if sh.LibraryID != nil {
			l.Kind = "library"
		}
		switch {
		case deleted.Valid:
			l.Status = "trashed"
		case sh.ExpiresAt != nil && *sh.ExpiresAt <= now():
			l.Status = "expired"
		case !sh.Active():
			l.Status = "used_up"
		default:
			l.Status = "active"
		}
		out = append(out, &l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// A file or folder inside a trashed folder is unreachable too.
	for _, l := range out {
		if l.Status != "active" || l.Location == nil {
			continue
		}
		if live, err := s.folderLive(*l.Location); err == nil && !live {
			l.Status = "trashed"
		}
	}
	return out, nil
}

// prefixScanner2 scans the share columns first, then extra trailing columns.
type prefixScanner2 struct {
	rows  *sql.Rows
	extra []any
}

func (p prefixScanner2) Scan(dest ...any) error {
	return p.rows.Scan(append(dest, p.extra...)...)
}

func (a *App) handleListShares(w http.ResponseWriter, r *http.Request, u *User) {
	list, err := a.store.listUserShares(u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	for _, l := range list {
		if l.Kind != "library" {
			continue
		}
		l.Name = a.shareLabel(l.Share)
		lib := a.findLibrary(*l.LibraryID)
		if lib == nil || !lib.AllowShares {
			l.Status = "turned_off"
			continue
		}
		abs, _, err := lib.resolve(l.LibraryPath)
		if fi, serr := os.Stat(abs); err != nil || serr != nil {
			l.Status = "missing"
		} else if !fi.IsDir() {
			l.Size = fi.Size()
		}
	}
	writeJSON(w, http.StatusOK, list)
}

// handleCleanupShares deletes the caller's links that no longer work
// (expired or out of downloads). Links to trashed items are kept, since
// restoring the item brings them back.
func (a *App) handleCleanupShares(w http.ResponseWriter, r *http.Request, u *User) {
	list, err := a.store.listUserShares(u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	n := 0
	for _, l := range list {
		if l.Status == "expired" || l.Status == "used_up" {
			if err := a.store.deleteShare(l.ID); err != nil {
				serverError(w, err)
				return
			}
			n++
		}
	}
	if n > 0 {
		a.audit(r, u, "share.cleanup", "", plural(n, "link", "links")+" removed")
	}
	writeJSON(w, http.StatusOK, map[string]int{"removed": n})
}
