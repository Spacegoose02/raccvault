package main

import (
	"strings"
)

// v4: per-user email alert preferences, and an index for name search.
const migrationV4 = `
ALTER TABLE users ADD COLUMN notify_uploads INTEGER NOT NULL DEFAULT 1;
ALTER TABLE users ADD COLUMN notify_downloads INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN notify_storage INTEGER NOT NULL DEFAULT 1;
ALTER TABLE users ADD COLUMN notify_security INTEGER NOT NULL DEFAULT 1;
CREATE INDEX IF NOT EXISTS idx_files_owner_live ON files(owner_id, deleted_at);
`

func init() { migrations = append(migrations, migrationV4) }

// Notify holds which email alerts a user wants.
type Notify struct {
	Uploads   bool `json:"uploads"`   // someone uploaded through one of my request links
	Downloads bool `json:"downloads"` // one of my share links was downloaded
	Storage   bool `json:"storage"`   // I'm close to my storage quota
	Security  bool `json:"security"`  // malware found in my files (admins: in anyone's)
}

func (s *Store) setNotify(id int64, n Notify) error {
	_, err := s.db.Exec(`UPDATE users SET notify_uploads=?, notify_downloads=?, notify_storage=?, notify_security=? WHERE id=?`,
		n.Uploads, n.Downloads, n.Storage, n.Security, id)
	return err
}

func (s *Store) admins() ([]*User, error) {
	users, err := s.listUsers()
	if err != nil {
		return nil, err
	}
	var out []*User
	for _, u := range users {
		if u.IsAdmin && !u.Disabled {
			out = append(out, u)
		}
	}
	return out, nil
}

// fileOwner returns the owner id of a file, or 0.
func (s *Store) fileOwner(id string) int64 {
	var owner int64
	s.db.QueryRow(`SELECT owner_id FROM files WHERE id=?`, id).Scan(&owner)
	return owner
}

// likePattern escapes a user's search text for a LIKE ... ESCAPE '\' match.
func likePattern(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(q) + "%"
}
