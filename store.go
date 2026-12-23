package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

// schemaV1 is the original MVP schema. Later versions are applied as
// migrations so existing installs upgrade in place.
const schemaV1 = `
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

var migrations = []string{
	// v2: folders, trash, request links, chunked uploads, SSO users, folder shares.
	`
	ALTER TABLE users ADD COLUMN email TEXT NOT NULL DEFAULT '';
	ALTER TABLE users ADD COLUMN display_name TEXT NOT NULL DEFAULT '';
	ALTER TABLE users ADD COLUMN auth_source TEXT NOT NULL DEFAULT 'local';

	CREATE TABLE folders (
		id TEXT PRIMARY KEY,
		owner_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		parent_id TEXT REFERENCES folders(id) ON DELETE CASCADE,
		name TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		deleted_at INTEGER
	);
	CREATE INDEX idx_folders_parent ON folders(owner_id, parent_id);

	ALTER TABLE files ADD COLUMN folder_id TEXT REFERENCES folders(id) ON DELETE CASCADE;
	ALTER TABLE files ADD COLUMN deleted_at INTEGER;
	ALTER TABLE files ADD COLUMN request_id TEXT;
	ALTER TABLE files ADD COLUMN uploader TEXT NOT NULL DEFAULT '';
	CREATE INDEX idx_files_folder ON files(owner_id, folder_id);

	CREATE TABLE shares_v2 (
		id TEXT PRIMARY KEY,
		token TEXT NOT NULL UNIQUE,
		file_id TEXT REFERENCES files(id) ON DELETE CASCADE,
		folder_id TEXT REFERENCES folders(id) ON DELETE CASCADE,
		password_hash TEXT,
		expires_at INTEGER,
		max_downloads INTEGER,
		download_count INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		CHECK ((file_id IS NULL) != (folder_id IS NULL))
	);
	INSERT INTO shares_v2(id,token,file_id,password_hash,expires_at,max_downloads,download_count,created_at)
		SELECT id,token,file_id,password_hash,expires_at,max_downloads,download_count,created_at FROM shares;
	DROP TABLE shares;
	ALTER TABLE shares_v2 RENAME TO shares;
	CREATE INDEX idx_shares_file ON shares(file_id);
	CREATE INDEX idx_shares_folder ON shares(folder_id);

	CREATE TABLE requests (
		id TEXT PRIMARY KEY,
		token TEXT NOT NULL UNIQUE,
		owner_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		folder_id TEXT REFERENCES folders(id) ON DELETE SET NULL,
		title TEXT NOT NULL,
		message TEXT NOT NULL DEFAULT '',
		expires_at INTEGER,
		max_files INTEGER,
		file_count INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL
	);

	CREATE TABLE uploads (
		id TEXT PRIMARY KEY,
		owner_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		request_id TEXT REFERENCES requests(id) ON DELETE CASCADE,
		folder_id TEXT,
		name TEXT NOT NULL,
		size INTEGER NOT NULL,
		received INTEGER NOT NULL DEFAULT 0,
		hash_state BLOB,
		expires_at INTEGER,
		uploader TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);
	`,
}

func openStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite: serialize writers, avoids SQLITE_BUSY
	if _, err := db.Exec(schemaV1); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) migrate() error {
	var v int
	var raw string
	if err := s.db.QueryRow(`SELECT value FROM settings WHERE key='schema_version'`).Scan(&raw); err == nil {
		fmt.Sscan(raw, &v)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if v == 0 {
		v = 1
	}
	for i := v - 1; i < len(migrations); i++ {
		target := i + 2
		log.Printf("migrating database to schema v%d", target)
		// Foreign keys must be off while tables are rebuilt.
		if _, err := s.db.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
			return err
		}
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration v%d: %w", target, err)
		}
		if _, err := tx.Exec(`INSERT INTO settings(key,value) VALUES('schema_version',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, fmt.Sprint(target)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if _, err := s.db.Exec(`PRAGMA foreign_keys=ON`); err != nil {
			return err
		}
	}
	return nil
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

func nullInt(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func ptrInt(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	return &n.Int64
}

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

// ---------- users & sessions ----------

type User struct {
	ID          int64  `json:"id"`
	Username    string `json:"username"`
	IsAdmin     bool   `json:"is_admin"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	AuthSource  string `json:"auth_source"`
	QuotaMB     *int64 `json:"quota_mb"` // nil = site default, 0 = unlimited
	Disabled    bool   `json:"disabled"`
	CreatedAt   int64  `json:"created_at"`
	HasPassword bool   `json:"has_password"`
	Notify      Notify `json:"notify"`
}

const userCols = `u.id, u.username, u.is_admin, u.email, u.display_name, u.auth_source, u.quota_mb, u.disabled, u.created_at, u.password_hash!='!', u.notify_uploads, u.notify_downloads, u.notify_storage, u.notify_security`

func scanUser(sc interface{ Scan(...any) error }) (*User, error) {
	var u User
	var q sql.NullInt64
	err := sc.Scan(&u.ID, &u.Username, &u.IsAdmin, &u.Email, &u.DisplayName, &u.AuthSource, &q, &u.Disabled, &u.CreatedAt, &u.HasPassword,
		&u.Notify.Uploads, &u.Notify.Downloads, &u.Notify.Storage, &u.Notify.Security)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u.QuotaMB = ptrInt(q)
	return &u, nil
}

// envPasswordKey stores a hash of the last ADMIN_PASSWORD that was applied.
const envPasswordKey = "admin_env_password"

func (s *Store) ensureAdmin(username, password string) error {
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE auth_source='local'`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		if password != "" {
			// Allow resetting the admin password via env on restart. A value
			// that was already applied is left alone, or every restart would
			// undo a password changed in the app.
			applied, err := s.getSetting(envPasswordKey)
			if err != nil {
				return err
			}
			if applied != "" && bcrypt.CompareHashAndPassword([]byte(applied), []byte(password)) == nil {
				return nil
			}
			hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
			if err != nil {
				return err
			}
			res, err := s.db.Exec(`UPDATE users SET password_hash=?, is_admin=1, disabled=0 WHERE username=? COLLATE NOCASE AND auth_source='local'`, string(hash), username)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				// The admin was renamed in the app: reset the first local admin
				// instead of creating a second account named ADMIN_USER.
				res, err = s.db.Exec(`UPDATE users SET password_hash=?, is_admin=1, disabled=0 WHERE id=(SELECT MIN(id) FROM users WHERE auth_source='local' AND is_admin=1)`, string(hash))
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					log.Printf("ADMIN_PASSWORD set: reset the password of the first local admin (no user named %q)", username)
				}
			}
			return s.setSetting(envPasswordKey, string(hash))
		}
		return nil
	}
	fromEnv := password != ""
	if !fromEnv {
		password = randomToken(12)
		log.Printf("ADMIN_PASSWORD not set; generated admin password for %q: %s", username, password)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO users(username,password_hash,is_admin,created_at) VALUES(?,?,1,?)
		ON CONFLICT(username) DO UPDATE SET password_hash=excluded.password_hash, is_admin=1, auth_source='local'`,
		username, string(hash), now())
	if err == nil && fromEnv {
		err = s.setSetting(envPasswordKey, string(hash))
	}
	return err
}

func (s *Store) checkPassword(username, password string) (*User, error) {
	var hash string
	err := s.db.QueryRow(`SELECT u.password_hash FROM users u WHERE u.username=? COLLATE NOCASE AND u.disabled=0`, username).Scan(&hash)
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
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users u WHERE u.username=? COLLATE NOCASE`, username))
}

// upsertProxyUser finds or creates a user authenticated by a trusted
// forward-auth proxy (Tinyauth, Authelia, ...). Proxy users cannot log in
// with a password.
func (s *Store) upsertProxyUser(username, email, name string, admin bool) (*User, error) {
	_, err := s.db.Exec(`INSERT INTO users(username,password_hash,is_admin,created_at,email,display_name,auth_source)
		VALUES(?,'!',?,?,?,?,'proxy')
		ON CONFLICT(username) DO UPDATE SET
			email=CASE WHEN excluded.email!='' THEN excluded.email ELSE users.email END,
			display_name=CASE WHEN excluded.display_name!='' THEN excluded.display_name ELSE users.display_name END,
			is_admin=CASE WHEN excluded.is_admin=1 THEN 1 ELSE users.is_admin END`,
		username, admin, now(), email, name)
	if err != nil {
		return nil, err
	}
	u, err := scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users u WHERE u.username=?`, username))
	if err == nil && u != nil && u.Disabled {
		return nil, errDisabled
	}
	return u, err
}

func (s *Store) createSession(userID int64, ttl time.Duration) (string, error) {
	token := randomToken(32)
	_, err := s.db.Exec(`INSERT INTO sessions(token_hash,user_id,expires_at) VALUES(?,?,?)`,
		hashToken(token), userID, time.Now().Add(ttl).Unix())
	return token, err
}

func (s *Store) sessionUser(token string) (*User, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM sessions s JOIN users u ON u.id=s.user_id
		WHERE s.token_hash=? AND s.expires_at>? AND u.disabled=0`, hashToken(token), now()))
}

func (s *Store) deleteSession(token string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash=?`, hashToken(token))
	return err
}

// ---------- files ----------

type File struct {
	ID        string   `json:"id"`
	OwnerID   int64    `json:"-"`
	FolderID  *string  `json:"folder_id"`
	Name      string   `json:"name"`
	Size      int64    `json:"size"`
	SHA256    string   `json:"sha256"`
	Mime      string   `json:"mime"`
	CreatedAt int64    `json:"created_at"`
	ExpiresAt *int64   `json:"expires_at"`
	DeletedAt *int64   `json:"deleted_at,omitempty"`
	RequestID *string  `json:"request_id,omitempty"`
	Uploader  string   `json:"uploader,omitempty"`
	Preview   string   `json:"preview"`
	Version   int64    `json:"version"`
	Scan      string   `json:"scan_status"`
	ScanInfo  string   `json:"scan_detail,omitempty"`
	Thumb     int      `json:"thumb"`
	Path      string   `json:"path,omitempty"` // relative path inside a shared folder
	Shares    []*Share `json:"shares"`
	People    []string `json:"people,omitempty"` // users it's shared with
	keepBoth  bool     // commitFile: pick a free name instead of adding a version
	unchanged bool     // set by commitFile when an upload matched the existing content
	diskPath  string   // library files: served straight from this path
}

const fileCols = `f.id, f.owner_id, f.folder_id, f.name, f.size, f.sha256, f.mime, f.created_at, f.expires_at, f.deleted_at, f.request_id, f.uploader, f.version, f.scan_status, f.scan_detail, f.thumb`

func scanFile(sc interface{ Scan(...any) error }) (*File, error) {
	var f File
	var folder, req sql.NullString
	var exp, del sql.NullInt64
	if err := sc.Scan(&f.ID, &f.OwnerID, &folder, &f.Name, &f.Size, &f.SHA256, &f.Mime, &f.CreatedAt, &exp, &del, &req, &f.Uploader, &f.Version, &f.Scan, &f.ScanInfo, &f.Thumb); err != nil {
		return nil, err
	}
	if folder.Valid {
		f.FolderID = &folder.String
	}
	if req.Valid {
		f.RequestID = &req.String
	}
	f.ExpiresAt, f.DeletedAt = ptrInt(exp), ptrInt(del)
	f.Preview = previewKind(f.Name, f.Mime)
	f.Shares = []*Share{}
	return &f, nil
}

func (s *Store) insertFile(f *File) error {
	var req any
	if f.RequestID != nil {
		req = *f.RequestID
	}
	var folder any
	if f.FolderID != nil {
		folder = *f.FolderID
	}
	if f.Version == 0 {
		f.Version = 1
	}
	_, err := s.db.Exec(`INSERT INTO files(id,owner_id,folder_id,name,size,sha256,mime,created_at,expires_at,request_id,uploader,version,scan_status) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		f.ID, f.OwnerID, folder, f.Name, f.Size, f.SHA256, f.Mime, f.CreatedAt, nullInt(f.ExpiresAt), req, f.Uploader, f.Version, f.Scan)
	return err
}

func (s *Store) getFile(id string) (*File, error) {
	f, err := scanFile(s.db.QueryRow(`SELECT `+fileCols+` FROM files f WHERE f.id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return f, err
}

func (s *Store) queryFiles(q string, args ...any) ([]*File, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*File{}
	for rows.Next() {
		f, err := scanFile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// listFolderFiles lists live files directly inside folderID ("" = root),
// with their shares attached.
func (s *Store) listFolderFiles(ownerID int64, folderID, sort, order string) ([]*File, error) {
	files, err := s.queryFiles(`SELECT `+fileCols+` FROM files f
		WHERE f.owner_id=? AND f.folder_id IS ? AND f.deleted_at IS NULL ORDER BY `+fileOrder(sort, order),
		ownerID, nullStr(folderID))
	if err != nil {
		return nil, err
	}
	byID := map[string]*File{}
	for _, f := range files {
		byID[f.ID] = f
	}
	shares, err := s.queryShares(`SELECT `+shareCols+` FROM shares sh JOIN files f ON f.id=sh.file_id
		WHERE f.owner_id=? AND f.folder_id IS ? ORDER BY sh.created_at`, ownerID, nullStr(folderID))
	if err != nil {
		return nil, err
	}
	for _, sh := range shares {
		if f := byID[*sh.FileID]; f != nil {
			f.Shares = append(f.Shares, sh)
		}
	}
	return files, nil
}

func (s *Store) updateFile(id, name string, folderID *string) error {
	_, err := s.db.Exec(`UPDATE files SET name=?, folder_id=? WHERE id=?`, name, folderID, id)
	return err
}

func (s *Store) trashFile(id string) error {
	_, err := s.db.Exec(`UPDATE files SET deleted_at=? WHERE id=?`, now(), id)
	return err
}

func (s *Store) deleteFileRow(id string) error {
	_, err := s.db.Exec(`DELETE FROM files WHERE id=?`, id)
	return err
}

// fileLive reports whether a file is visible: not trashed, not expired, and
// no ancestor folder is trashed.
func (s *Store) fileLive(f *File) (bool, error) {
	if f.DeletedAt != nil || (f.ExpiresAt != nil && *f.ExpiresAt <= now()) {
		return false, nil
	}
	if f.FolderID == nil {
		return true, nil
	}
	return s.folderLive(*f.FolderID)
}

// ---------- folders ----------

type Folder struct {
	ID        string   `json:"id"`
	OwnerID   int64    `json:"-"`
	ParentID  *string  `json:"parent_id"`
	Name      string   `json:"name"`
	CreatedAt int64    `json:"created_at"`
	DeletedAt *int64   `json:"deleted_at,omitempty"`
	Path      string   `json:"path,omitempty"` // containing folder path, in search results
	Shares    []*Share `json:"shares"`
	People    []string `json:"people,omitempty"` // users it's shared with
}

const folderCols = `d.id, d.owner_id, d.parent_id, d.name, d.created_at, d.deleted_at`

func scanFolder(sc interface{ Scan(...any) error }) (*Folder, error) {
	var d Folder
	var parent sql.NullString
	var del sql.NullInt64
	if err := sc.Scan(&d.ID, &d.OwnerID, &parent, &d.Name, &d.CreatedAt, &del); err != nil {
		return nil, err
	}
	if parent.Valid {
		d.ParentID = &parent.String
	}
	d.DeletedAt = ptrInt(del)
	d.Shares = []*Share{}
	return &d, nil
}

func (s *Store) getFolder(id string) (*Folder, error) {
	d, err := scanFolder(s.db.QueryRow(`SELECT `+folderCols+` FROM folders d WHERE d.id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return d, err
}

func (s *Store) queryFolders(q string, args ...any) ([]*Folder, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Folder{}
	for rows.Next() {
		d, err := scanFolder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) listSubfolders(ownerID int64, parentID, sort, order string) ([]*Folder, error) {
	folders, err := s.queryFolders(`SELECT `+folderCols+` FROM folders d
		WHERE d.owner_id=? AND d.parent_id IS ? AND d.deleted_at IS NULL ORDER BY `+folderOrder(sort, order),
		ownerID, nullStr(parentID))
	if err != nil {
		return nil, err
	}
	byID := map[string]*Folder{}
	for _, d := range folders {
		byID[d.ID] = d
	}
	shares, err := s.queryShares(`SELECT `+shareCols+` FROM shares sh JOIN folders d ON d.id=sh.folder_id
		WHERE d.owner_id=? AND d.parent_id IS ? ORDER BY sh.created_at`, ownerID, nullStr(parentID))
	if err != nil {
		return nil, err
	}
	for _, sh := range shares {
		if d := byID[*sh.FolderID]; d != nil {
			d.Shares = append(d.Shares, sh)
		}
	}
	return folders, nil
}

// allFolders returns every live folder of a user (for move pickers).
func (s *Store) allFolders(ownerID int64) ([]*Folder, error) {
	return s.queryFolders(`SELECT `+folderCols+` FROM folders d WHERE d.owner_id=? AND d.deleted_at IS NULL ORDER BY d.name COLLATE NOCASE`, ownerID)
}

func (s *Store) insertFolder(d *Folder) error {
	_, err := s.db.Exec(`INSERT INTO folders(id,owner_id,parent_id,name,created_at) VALUES(?,?,?,?,?)`,
		d.ID, d.OwnerID, d.ParentID, d.Name, d.CreatedAt)
	return err
}

func (s *Store) updateFolder(id, name string, parentID *string) error {
	_, err := s.db.Exec(`UPDATE folders SET name=?, parent_id=? WHERE id=?`, name, parentID, id)
	return err
}

func (s *Store) trashFolder(id string) error {
	_, err := s.db.Exec(`UPDATE folders SET deleted_at=? WHERE id=?`, now(), id)
	return err
}

// ancestors returns the chain from the root down to folderID (inclusive).
func (s *Store) ancestors(folderID string) ([]*Folder, error) {
	rows, err := s.db.Query(`WITH RECURSIVE up(id, depth) AS (
			SELECT ?, 0
			UNION ALL SELECT d.parent_id, up.depth+1 FROM folders d JOIN up ON d.id=up.id WHERE d.parent_id IS NOT NULL
		) SELECT `+folderCols+` FROM up JOIN folders d ON d.id=up.id ORDER BY up.depth DESC`, folderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Folder
	for rows.Next() {
		d, err := scanFolder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) folderLive(folderID string) (bool, error) {
	chain, err := s.ancestors(folderID)
	if err != nil {
		return false, err
	}
	if len(chain) == 0 {
		return false, nil
	}
	for _, d := range chain {
		if d.DeletedAt != nil {
			return false, nil
		}
	}
	return true, nil
}

// treeFiles returns all live files under folderID (recursively), with Path set
// relative to that folder. Trashed subfolders and their contents are skipped.
func (s *Store) treeFiles(folderID string) ([]*File, error) {
	rows, err := s.db.Query(`WITH RECURSIVE tree(id, path) AS (
			SELECT id, '' FROM folders WHERE id=?
			UNION ALL SELECT d.id, tree.path || d.name || '/' FROM folders d JOIN tree ON d.parent_id=tree.id WHERE d.deleted_at IS NULL
		) SELECT tree.path, `+fileCols+` FROM files f JOIN tree ON f.folder_id=tree.id
		WHERE f.deleted_at IS NULL AND (f.expires_at IS NULL OR f.expires_at>?) ORDER BY tree.path, f.name COLLATE NOCASE`, folderID, now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*File{}
	for rows.Next() {
		var path string
		f, err := scanFile(prefixScanner{rows, &path})
		if err != nil {
			return nil, err
		}
		f.Path = path + f.Name
		out = append(out, f)
	}
	return out, rows.Err()
}

// prefixScanner scans one leading column into dst, then the rest as usual.
type prefixScanner struct {
	rows *sql.Rows
	dst  any
}

func (p prefixScanner) Scan(dest ...any) error {
	return p.rows.Scan(append([]any{p.dst}, dest...)...)
}

// allTreeFileIDs returns every file id under folderID, including trashed
// ones, for permanent deletion.
func (s *Store) allTreeFileIDs(folderID string) ([]string, error) {
	return s.ids(`WITH RECURSIVE tree(id) AS (
			SELECT ? UNION ALL SELECT d.id FROM folders d JOIN tree ON d.parent_id=tree.id
		) SELECT f.id FROM files f JOIN tree ON f.folder_id=tree.id`, folderID)
}

func (s *Store) ids(q string, args ...any) ([]string, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ---------- trash ----------

func (s *Store) listTrash(ownerID int64) ([]*Folder, []*File, error) {
	folders, err := s.queryFolders(`SELECT `+folderCols+` FROM folders d WHERE d.owner_id=? AND d.deleted_at IS NOT NULL ORDER BY d.deleted_at DESC`, ownerID)
	if err != nil {
		return nil, nil, err
	}
	files, err := s.queryFiles(`SELECT `+fileCols+` FROM files f WHERE f.owner_id=? AND f.deleted_at IS NOT NULL ORDER BY f.deleted_at DESC`, ownerID)
	return folders, files, err
}

// restoreTarget is where an item goes back to: its old folder, or the top
// level if that folder is gone or trashed.
func (s *Store) restoreTarget(parent *string) (*string, error) {
	if parent == nil {
		return nil, nil
	}
	d, err := s.getFolder(*parent)
	if err != nil || d == nil || d.DeletedAt != nil {
		return nil, err
	}
	return parent, nil
}

// restoreFile takes a file out of the trash, under a free name if another
// file has taken its old one.
func (s *Store) restoreFile(f *File) error {
	folder, err := s.restoreTarget(f.FolderID)
	if err != nil {
		return err
	}
	name, err := s.freeFileName(f.OwnerID, folder, f.Name)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE files SET deleted_at=NULL, folder_id=?, name=? WHERE id=?`, folder, name, f.ID)
	return err
}

func (s *Store) restoreFolder(d *Folder) error {
	parent, err := s.restoreTarget(d.ParentID)
	if err != nil {
		return err
	}
	name, err := s.freeFolderName(d.OwnerID, parent, d.Name)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE folders SET deleted_at=NULL, parent_id=?, name=? WHERE id=?`, parent, name, d.ID)
	return err
}

func (s *Store) deleteFolderRow(id string) error {
	_, err := s.db.Exec(`DELETE FROM folders WHERE id=?`, id)
	return err
}

func (s *Store) expiredTrash(before int64) (folders, files []string, err error) {
	if folders, err = s.ids(`SELECT id FROM folders WHERE deleted_at IS NOT NULL AND deleted_at<=?`, before); err != nil {
		return
	}
	files, err = s.ids(`SELECT id FROM files WHERE deleted_at IS NOT NULL AND deleted_at<=?`, before)
	return
}

// ---------- shares ----------

type Share struct {
	ID            string  `json:"id"`
	Token         string  `json:"token"`
	FileID        *string `json:"file_id"`
	FolderID      *string `json:"folder_id"`
	LibraryID     *string `json:"library_id,omitempty"`
	LibraryPath   string  `json:"library_path,omitempty"`
	OwnerID       *int64  `json:"-"`
	PasswordHash  string  `json:"-"`
	HasPassword   bool    `json:"has_password"`
	ExpiresAt     *int64  `json:"expires_at"`
	MaxDownloads  *int64  `json:"max_downloads"`
	DownloadCount int64   `json:"download_count"`
	CreatedAt     int64   `json:"created_at"`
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

const shareCols = `sh.id, sh.token, sh.file_id, sh.folder_id, COALESCE(sh.password_hash,''), sh.expires_at, sh.max_downloads, sh.download_count, sh.created_at, sh.library_id, COALESCE(sh.library_path,''), sh.owner_id`

func scanShare(sc interface{ Scan(...any) error }) (*Share, error) {
	var sh Share
	var file, folder, lib sql.NullString
	var exp, max, owner sql.NullInt64
	if err := sc.Scan(&sh.ID, &sh.Token, &file, &folder, &sh.PasswordHash, &exp, &max, &sh.DownloadCount, &sh.CreatedAt,
		&lib, &sh.LibraryPath, &owner); err != nil {
		return nil, err
	}
	if lib.Valid {
		sh.LibraryID = &lib.String
	}
	sh.OwnerID = ptrInt(owner)
	if file.Valid {
		sh.FileID = &file.String
	}
	if folder.Valid {
		sh.FolderID = &folder.String
	}
	sh.ExpiresAt, sh.MaxDownloads = ptrInt(exp), ptrInt(max)
	sh.HasPassword = sh.PasswordHash != ""
	return &sh, nil
}

func (s *Store) queryShares(q string, args ...any) ([]*Share, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Share
	for rows.Next() {
		sh, err := scanShare(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sh)
	}
	return out, rows.Err()
}

func (s *Store) insertShare(sh *Share) error {
	var lib any
	if sh.LibraryID != nil {
		lib = *sh.LibraryID
	}
	_, err := s.db.Exec(`INSERT INTO shares(id,token,file_id,folder_id,library_id,library_path,owner_id,password_hash,expires_at,max_downloads,download_count,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,0,?)`,
		sh.ID, sh.Token, sh.FileID, sh.FolderID, lib, nullStr(sh.LibraryPath), nullInt(sh.OwnerID), nullStr(sh.PasswordHash), nullInt(sh.ExpiresAt), nullInt(sh.MaxDownloads), sh.CreatedAt)
	return err
}

func (s *Store) getShareBy(col, v string) (*Share, error) {
	sh, err := scanShare(s.db.QueryRow(`SELECT `+shareCols+` FROM shares sh WHERE sh.`+col+`=?`, v))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return sh, err
}

func (s *Store) getShareByToken(token string) (*Share, error) { return s.getShareBy("token", token) }
func (s *Store) getShare(id string) (*Share, error)           { return s.getShareBy("id", id) }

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

// ---------- file requests ----------

type Request struct {
	ID        string  `json:"id"`
	Token     string  `json:"token"`
	OwnerID   int64   `json:"-"`
	FolderID  *string `json:"folder_id"`
	Title     string  `json:"title"`
	Message   string  `json:"message"`
	ExpiresAt *int64  `json:"expires_at"`
	MaxFiles  *int64  `json:"max_files"`
	FileCount int64   `json:"file_count"`
	CreatedAt int64   `json:"created_at"`
	Encrypted bool    `json:"encrypted"`
}

func (r *Request) Open() bool {
	if r.ExpiresAt != nil && *r.ExpiresAt <= now() {
		return false
	}
	return r.MaxFiles == nil || r.FileCount < *r.MaxFiles
}

const requestCols = `r.id, r.token, r.owner_id, r.folder_id, r.title, r.message, r.expires_at, r.max_files, r.file_count, r.created_at, r.encrypted`

func scanRequest(sc interface{ Scan(...any) error }) (*Request, error) {
	var r Request
	var folder sql.NullString
	var exp, max sql.NullInt64
	if err := sc.Scan(&r.ID, &r.Token, &r.OwnerID, &folder, &r.Title, &r.Message, &exp, &max, &r.FileCount, &r.CreatedAt, &r.Encrypted); err != nil {
		return nil, err
	}
	if folder.Valid {
		r.FolderID = &folder.String
	}
	r.ExpiresAt, r.MaxFiles = ptrInt(exp), ptrInt(max)
	return &r, nil
}

func (s *Store) insertRequest(r *Request) error {
	_, err := s.db.Exec(`INSERT INTO requests(id,token,owner_id,folder_id,title,message,expires_at,max_files,created_at,encrypted) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.Token, r.OwnerID, r.FolderID, r.Title, r.Message, nullInt(r.ExpiresAt), nullInt(r.MaxFiles), r.CreatedAt, r.Encrypted)
	return err
}

func (s *Store) getRequestBy(col, v string) (*Request, error) {
	r, err := scanRequest(s.db.QueryRow(`SELECT `+requestCols+` FROM requests r WHERE r.`+col+`=?`, v))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

func (s *Store) listRequests(ownerID int64) ([]*Request, error) {
	rows, err := s.db.Query(`SELECT `+requestCols+` FROM requests r WHERE r.owner_id=? ORDER BY r.created_at DESC`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Request{}
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// claimRequestSlot reserves one file slot on a request link.
func (s *Store) claimRequestSlot(id string) (bool, error) {
	res, err := s.db.Exec(`UPDATE requests SET file_count=file_count+1
		WHERE id=? AND (expires_at IS NULL OR expires_at>?) AND (max_files IS NULL OR file_count<max_files)`, id, now())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) deleteRequest(id string) error {
	_, err := s.db.Exec(`DELETE FROM requests WHERE id=?`, id)
	return err
}

// ---------- chunked uploads ----------

type Upload struct {
	ID        string  `json:"id"`
	OwnerID   int64   `json:"-"`
	RequestID *string `json:"-"`
	FolderID  *string `json:"folder_id"`
	Name      string  `json:"name"`
	Size      int64   `json:"size"`
	Offset    int64   `json:"offset"`
	HashState []byte  `json:"-"`
	ExpiresAt *int64  `json:"-"`
	Uploader  string  `json:"-"`
	CreatedAt int64   `json:"created_at"`
}

func (s *Store) insertUpload(u *Upload) error {
	_, err := s.db.Exec(`INSERT INTO uploads(id,owner_id,request_id,folder_id,name,size,received,hash_state,expires_at,uploader,created_at,updated_at) VALUES(?,?,?,?,?,?,0,?,?,?,?,?)`,
		u.ID, u.OwnerID, u.RequestID, u.FolderID, u.Name, u.Size, u.HashState, nullInt(u.ExpiresAt), u.Uploader, u.CreatedAt, u.CreatedAt)
	return err
}

func (s *Store) getUpload(id string) (*Upload, error) {
	var u Upload
	var req, folder sql.NullString
	var exp sql.NullInt64
	err := s.db.QueryRow(`SELECT id,owner_id,request_id,folder_id,name,size,received,hash_state,expires_at,uploader,created_at FROM uploads WHERE id=?`, id).
		Scan(&u.ID, &u.OwnerID, &req, &folder, &u.Name, &u.Size, &u.Offset, &u.HashState, &exp, &u.Uploader, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if req.Valid {
		u.RequestID = &req.String
	}
	if folder.Valid {
		u.FolderID = &folder.String
	}
	u.ExpiresAt = ptrInt(exp)
	return &u, nil
}

func (s *Store) advanceUpload(id string, offset int64, state []byte) error {
	_, err := s.db.Exec(`UPDATE uploads SET received=?, hash_state=?, updated_at=? WHERE id=?`, offset, state, now(), id)
	return err
}

func (s *Store) deleteUpload(id string) error {
	_, err := s.db.Exec(`DELETE FROM uploads WHERE id=?`, id)
	return err
}

func (s *Store) staleUploads(before int64) ([]string, error) {
	return s.ids(`SELECT id FROM uploads WHERE updated_at<=?`, before)
}

// ---------- expiry ----------

func (s *Store) expiredFileIDs() ([]string, error) {
	return s.ids(`SELECT id FROM files WHERE expires_at IS NOT NULL AND expires_at<=?`, now())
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

// validName rejects names that cannot be used as a file or folder name.
func validName(n string) bool {
	n = strings.TrimSpace(n)
	return n != "" && n != "." && n != ".." && !strings.ContainsAny(n, "/\\") && len(n) <= 255
}
