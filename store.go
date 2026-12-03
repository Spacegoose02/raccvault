package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"time"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS users (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	username TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	is_admin INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
	token_hash TEXT PRIMARY KEY,
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS files (
	id TEXT PRIMARY KEY,
	owner_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	size INTEGER NOT NULL,
	sha256 TEXT NOT NULL,
	mime TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	expires_at INTEGER
);
CREATE TABLE IF NOT EXISTS shares (
	id TEXT PRIMARY KEY,
	token TEXT NOT NULL UNIQUE,
	file_id TEXT NOT NULL REFERENCES files(id) ON DELETE CASCADE,
	password_hash TEXT,
	expires_at INTEGER,
	max_downloads INTEGER,
	download_count INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_files_owner ON files(owner_id);
CREATE INDEX IF NOT EXISTS idx_shares_file ON shares(file_id);
`

func openStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite: serialize writers, avoids SQLITE_BUSY
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func now() int64 { return time.Now().Unix() }

// secret returns a persistent server secret used to sign share-unlock cookies.
func (s *Store) secret() ([]byte, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key='secret'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		v = randomHex(32)
		if _, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES('secret',?)`, v); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return hex.DecodeString(v)
}

func (s *Store) ensureAdmin(username, password string) error {
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		if password != "" {
			// Allow resetting the admin password via env on restart.
			hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
			if err != nil {
				return err
			}
			_, err = s.db.Exec(`UPDATE users SET password_hash=? WHERE username=?`, string(hash), username)
			return err
		}
		return nil
	}
	if password == "" {
		password = randomToken(12)
		log.Printf("ADMIN_PASSWORD not set; generated admin password for %q: %s", username, password)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO users(username,password_hash,is_admin,created_at) VALUES(?,?,1,?)`, username, string(hash), now())
	return err
}

type User struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	IsAdmin  bool   `json:"is_admin"`
}

func (s *Store) checkPassword(username, password string) (*User, error) {
	var u User
	var hash string
	err := s.db.QueryRow(`SELECT id, username, is_admin, password_hash FROM users WHERE username=?`, username).
		Scan(&u.ID, &u.Username, &u.IsAdmin, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		// Spend similar time as a real check to avoid user enumeration by timing.
		_ = bcrypt.CompareHashAndPassword([]byte("$2a$10$7EqJtq98hPqEX7fNZaFWoOhi5BWX4Z2Pd6QZ0OQx1BYpZSm3E0u1u"), []byte(password))
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return nil, nil
	}
	return &u, nil
}

func (s *Store) createSession(userID int64, ttl time.Duration) (string, error) {
	token := randomToken(32)
	_, err := s.db.Exec(`INSERT INTO sessions(token_hash,user_id,expires_at) VALUES(?,?,?)`,
		hashToken(token), userID, time.Now().Add(ttl).Unix())
	return token, err
}

func (s *Store) sessionUser(token string) (*User, error) {
	var u User
	err := s.db.QueryRow(`SELECT u.id, u.username, u.is_admin FROM sessions s JOIN users u ON u.id=s.user_id
		WHERE s.token_hash=? AND s.expires_at>?`, hashToken(token), now()).Scan(&u.ID, &u.Username, &u.IsAdmin)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &u, err
}

func (s *Store) deleteSession(token string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash=?`, hashToken(token))
	return err
}

type File struct {
	ID        string   `json:"id"`
	OwnerID   int64    `json:"-"`
	Name      string   `json:"name"`
	Size      int64    `json:"size"`
	SHA256    string   `json:"sha256"`
	Mime      string   `json:"mime"`
	CreatedAt int64    `json:"created_at"`
	ExpiresAt *int64   `json:"expires_at"`
	Shares    []*Share `json:"shares"`
}

type Share struct {
	ID            string `json:"id"`
	Token         string `json:"token"`
	FileID        string `json:"file_id"`
	PasswordHash  string `json:"-"`
	HasPassword   bool   `json:"has_password"`
	ExpiresAt     *int64 `json:"expires_at"`
	MaxDownloads  *int64 `json:"max_downloads"`
	DownloadCount int64  `json:"download_count"`
	CreatedAt     int64  `json:"created_at"`
}

// Active reports whether the share can still be used for downloads.
func (sh *Share) Active() bool {
	if sh.ExpiresAt != nil && *sh.ExpiresAt <= now() {
		return false
	}
	if sh.MaxDownloads != nil && sh.DownloadCount >= *sh.MaxDownloads {
		return false
	}
	return true
}

func (s *Store) insertFile(f *File) error {
	_, err := s.db.Exec(`INSERT INTO files(id,owner_id,name,size,sha256,mime,created_at,expires_at) VALUES(?,?,?,?,?,?,?,?)`,
		f.ID, f.OwnerID, f.Name, f.Size, f.SHA256, f.Mime, f.CreatedAt, f.ExpiresAt)
	return err
}

const fileCols = `id, owner_id, name, size, sha256, mime, created_at, expires_at`

func scanFile(sc interface{ Scan(...any) error }) (*File, error) {
	var f File
	var exp sql.NullInt64
	if err := sc.Scan(&f.ID, &f.OwnerID, &f.Name, &f.Size, &f.SHA256, &f.Mime, &f.CreatedAt, &exp); err != nil {
		return nil, err
	}
	if exp.Valid {
		f.ExpiresAt = &exp.Int64
	}
	f.Shares = []*Share{}
	return &f, nil
}

func (s *Store) getFile(id string) (*File, error) {
	f, err := scanFile(s.db.QueryRow(`SELECT `+fileCols+` FROM files WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return f, err
}

func (s *Store) listFiles(ownerID int64) ([]*File, error) {
	rows, err := s.db.Query(`SELECT `+fileCols+` FROM files WHERE owner_id=? ORDER BY created_at DESC`, ownerID)
	if err != nil {
		return nil, err
	}
	files := []*File{}
	byID := map[string]*File{}
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		files = append(files, f)
		byID[f.ID] = f
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	srows, err := s.db.Query(`SELECT `+shareCols+` FROM shares sh JOIN files f ON f.id=sh.file_id WHERE f.owner_id=? ORDER BY sh.created_at`, ownerID)
	if err != nil {
		return nil, err
	}
	defer srows.Close()
	for srows.Next() {
		sh, err := scanShare(srows)
		if err != nil {
			return nil, err
		}
		if f := byID[sh.FileID]; f != nil {
			f.Shares = append(f.Shares, sh)
		}
	}
	return files, srows.Err()
}

func (s *Store) deleteFile(id string) error {
	_, err := s.db.Exec(`DELETE FROM files WHERE id=?`, id)
	return err
}

const shareCols = `sh.id, sh.token, sh.file_id, COALESCE(sh.password_hash,''), sh.expires_at, sh.max_downloads, sh.download_count, sh.created_at`

func scanShare(sc interface{ Scan(...any) error }) (*Share, error) {
	var sh Share
	var exp, max sql.NullInt64
	if err := sc.Scan(&sh.ID, &sh.Token, &sh.FileID, &sh.PasswordHash, &exp, &max, &sh.DownloadCount, &sh.CreatedAt); err != nil {
		return nil, err
	}
	if exp.Valid {
		sh.ExpiresAt = &exp.Int64
	}
	if max.Valid {
		sh.MaxDownloads = &max.Int64
	}
	sh.HasPassword = sh.PasswordHash != ""
	return &sh, nil
}

func (s *Store) insertShare(sh *Share) error {
	var pw any
	if sh.PasswordHash != "" {
		pw = sh.PasswordHash
	}
	_, err := s.db.Exec(`INSERT INTO shares(id,token,file_id,password_hash,expires_at,max_downloads,download_count,created_at) VALUES(?,?,?,?,?,?,0,?)`,
		sh.ID, sh.Token, sh.FileID, pw, sh.ExpiresAt, sh.MaxDownloads, sh.CreatedAt)
	return err
}

func (s *Store) getShareByToken(token string) (*Share, error) {
	sh, err := scanShare(s.db.QueryRow(`SELECT `+shareCols+` FROM shares sh WHERE sh.token=?`, token))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return sh, err
}

func (s *Store) getShare(id string) (*Share, error) {
	sh, err := scanShare(s.db.QueryRow(`SELECT `+shareCols+` FROM shares sh WHERE sh.id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return sh, err
}

// claimDownload atomically increments the download counter if the share is
// still within its limits. Returns false if the share is exhausted or expired.
func (s *Store) claimDownload(id string) (bool, error) {
	res, err := s.db.Exec(`UPDATE shares SET download_count=download_count+1
		WHERE id=? AND (expires_at IS NULL OR expires_at>?) AND (max_downloads IS NULL OR download_count<max_downloads)`, id, now())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) deleteShare(id string) error {
	_, err := s.db.Exec(`DELETE FROM shares WHERE id=?`, id)
	return err
}

// expiredFileIDs returns files whose own expiry has passed.
func (s *Store) expiredFileIDs() ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM files WHERE expires_at IS NOT NULL AND expires_at<=?`, now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) purgeExpired() (sessions, shares int64, err error) {
	r, err := s.db.Exec(`DELETE FROM sessions WHERE expires_at<=?`, now())
	if err != nil {
		return
	}
	sessions, _ = r.RowsAffected()
	// Keep expired shares for 7 days so the owner can see they lapsed.
	r, err = s.db.Exec(`DELETE FROM shares WHERE expires_at IS NOT NULL AND expires_at<=?`, now()-7*24*3600)
	if err != nil {
		return
	}
	shares, _ = r.RowsAffected()
	return
}
