package main

import (
	"database/sql"
	"errors"
	"strings"
)

// v5: API tokens.
const migrationV5 = `
CREATE TABLE api_tokens (
	id TEXT PRIMARY KEY,
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	token_hash TEXT NOT NULL UNIQUE,
	read_only INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	last_used_at INTEGER,
	expires_at INTEGER
);
CREATE INDEX idx_tokens_user ON api_tokens(user_id);
`

func init() { migrations = append(migrations, migrationV5) }

const tokenPrefix = "rv_"

type APIToken struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ReadOnly   bool   `json:"read_only"`
	CreatedAt  int64  `json:"created_at"`
	LastUsedAt *int64 `json:"last_used_at"`
	ExpiresAt  *int64 `json:"expires_at"`
	Token      string `json:"token,omitempty"` // only when just created
}

func (s *Store) createToken(userID int64, name string, readOnly bool, expires *int64) (*APIToken, error) {
	t := &APIToken{ID: randomToken(9), Name: name, ReadOnly: readOnly, CreatedAt: now(), ExpiresAt: expires,
		Token: tokenPrefix + randomToken(32)}
	_, err := s.db.Exec(`INSERT INTO api_tokens(id,user_id,name,token_hash,read_only,created_at,expires_at) VALUES(?,?,?,?,?,?,?)`,
		t.ID, userID, name, hashToken(t.Token), readOnly, t.CreatedAt, nullInt(expires))
	return t, err
}

func (s *Store) listTokens(userID int64) ([]*APIToken, error) {
	rows, err := s.db.Query(`SELECT id, name, read_only, created_at, last_used_at, expires_at FROM api_tokens WHERE user_id=? ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*APIToken{}
	for rows.Next() {
		var t APIToken
		var last, exp sql.NullInt64
		if err := rows.Scan(&t.ID, &t.Name, &t.ReadOnly, &t.CreatedAt, &last, &exp); err != nil {
			return nil, err
		}
		t.LastUsedAt, t.ExpiresAt = ptrInt(last), ptrInt(exp)
		out = append(out, &t)
	}
	return out, rows.Err()
}

func (s *Store) deleteToken(userID int64, id string) (bool, error) {
	r, err := s.db.Exec(`DELETE FROM api_tokens WHERE id=? AND user_id=?`, id, userID)
	if err != nil {
		return false, err
	}
	n, _ := r.RowsAffected()
	return n > 0, nil
}

// tokenUser resolves a bearer token. readOnly reports the token's scope.
func (s *Store) tokenUser(token string) (u *User, readOnly bool, err error) {
	if !strings.HasPrefix(token, tokenPrefix) {
		return nil, false, nil
	}
	var id string
	var uid int64
	err = s.db.QueryRow(`SELECT id, user_id, read_only FROM api_tokens WHERE token_hash=? AND (expires_at IS NULL OR expires_at>?)`,
		hashToken(token), now()).Scan(&id, &uid, &readOnly)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	u, err = s.getUser(uid)
	if err != nil || u == nil || u.Disabled {
		return nil, false, err
	}
	s.db.Exec(`UPDATE api_tokens SET last_used_at=? WHERE id=? AND (last_used_at IS NULL OR last_used_at<?)`, now(), id, now()-60)
	return u, readOnly, nil
}

// v6: shares can point into a library (an existing folder on the server,
// such as an Unraid share) and remember who made them.
const migrationV6 = `
CREATE TABLE shares_v6 (
	id TEXT PRIMARY KEY,
	token TEXT NOT NULL UNIQUE,
	file_id TEXT REFERENCES files(id) ON DELETE CASCADE,
	folder_id TEXT REFERENCES folders(id) ON DELETE CASCADE,
	library_id TEXT,
	library_path TEXT,
	owner_id INTEGER REFERENCES users(id) ON DELETE CASCADE,
	password_hash TEXT,
	expires_at INTEGER,
	max_downloads INTEGER,
	download_count INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	CHECK ((file_id IS NOT NULL) + (folder_id IS NOT NULL) + (library_id IS NOT NULL) = 1)
);
INSERT INTO shares_v6(id,token,file_id,folder_id,owner_id,password_hash,expires_at,max_downloads,download_count,created_at)
	SELECT sh.id, sh.token, sh.file_id, sh.folder_id, COALESCE(f.owner_id, d.owner_id),
		sh.password_hash, sh.expires_at, sh.max_downloads, sh.download_count, sh.created_at
	FROM shares sh LEFT JOIN files f ON f.id=sh.file_id LEFT JOIN folders d ON d.id=sh.folder_id;
DROP TABLE shares;
ALTER TABLE shares_v6 RENAME TO shares;
CREATE INDEX idx_shares_file ON shares(file_id);
CREATE INDEX idx_shares_folder ON shares(folder_id);
CREATE INDEX idx_shares_library ON shares(library_id, library_path);
CREATE INDEX idx_shares_owner ON shares(owner_id);
`

func init() { migrations = append(migrations, migrationV6) }

// Later schema versions are defined next to their features; they are
// registered here so the order never depends on file names.
func init() { migrations = append(migrations, migrationV7, migrationV8, migrationV9) }
