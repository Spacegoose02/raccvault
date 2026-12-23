package main

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

// v3: in-app settings, OIDC identities, user quotas & roles, audit log,
// file versions, malware scan status and thumbnails.
const migrationV3 = `
ALTER TABLE users ADD COLUMN quota_mb INTEGER;
ALTER TABLE users ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0;

CREATE TABLE user_identities (
	provider_id TEXT NOT NULL,
	subject TEXT NOT NULL,
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (provider_id, subject)
);

CREATE TABLE audit (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	at INTEGER NOT NULL,
	user_id INTEGER,
	username TEXT NOT NULL DEFAULT '',
	ip TEXT NOT NULL DEFAULT '',
	action TEXT NOT NULL,
	target TEXT NOT NULL DEFAULT '',
	detail TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_audit_at ON audit(at);

ALTER TABLE files ADD COLUMN version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE files ADD COLUMN scan_status TEXT NOT NULL DEFAULT '';
ALTER TABLE files ADD COLUMN scan_detail TEXT NOT NULL DEFAULT '';
ALTER TABLE files ADD COLUMN thumb INTEGER NOT NULL DEFAULT 0;
CREATE INDEX idx_files_sha ON files(sha256);
CREATE INDEX idx_files_thumb ON files(thumb);
CREATE INDEX idx_files_scan ON files(scan_status);

CREATE TABLE file_versions (
	id TEXT PRIMARY KEY,
	file_id TEXT NOT NULL REFERENCES files(id) ON DELETE CASCADE,
	version INTEGER NOT NULL,
	size INTEGER NOT NULL,
	sha256 TEXT NOT NULL,
	mime TEXT NOT NULL,
	uploader TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE INDEX idx_versions_file ON file_versions(file_id);
CREATE INDEX idx_versions_sha ON file_versions(sha256);
`

func init() { migrations = append(migrations, migrationV3) }

var (
	errNoAccount = errors.New("no account")
	errDisabled  = errors.New("account disabled")
	errNotLinked = errors.New("existing account isn't linked")
)

// ---------- settings ----------

func (s *Store) getSetting(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *Store) setSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// ---------- users ----------

func (s *Store) getUser(id int64) (*User, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users u WHERE u.id=?`, id))
}

func (s *Store) listUsers() ([]*User, error) {
	rows, err := s.db.Query(`SELECT ` + userCols + ` FROM users u ORDER BY u.username COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) createUser(username, password, email string, admin bool, quota *int64) (*User, error) {
	// Sign-in matches usernames case-insensitively, so "Bob" and "bob" must
	// not both exist.
	var taken int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE username=? COLLATE NOCASE`, username).Scan(&taken); err != nil {
		return nil, err
	}
	if taken > 0 {
		return nil, errUsernameTaken
	}
	hash := "!"
	if password != "" {
		b, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return nil, err
		}
		hash = string(b)
	}
	res, err := s.db.Exec(`INSERT INTO users(username,password_hash,is_admin,created_at,email,auth_source,quota_mb) VALUES(?,?,?,?,?,'local',?)`,
		username, hash, admin, now(), email, nullInt(quota))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, errUsernameTaken
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return s.getUser(id)
}

type userUpdate struct {
	IsAdmin  *bool   `json:"is_admin"`
	Disabled *bool   `json:"disabled"`
	QuotaMB  *int64  `json:"quota_mb"` // -1 = use default
	Password *string `json:"password"`
	Email    *string `json:"email"`
	Username *string `json:"username"`
	Display  *string `json:"display_name"`
	Reset2FA bool    `json:"reset_2fa"`
}

var errUsernameTaken = errors.New("that username is taken")

func (s *Store) updateUser(id int64, up userUpdate) error {
	if up.Username != nil {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE username=? COLLATE NOCASE AND id!=?`, *up.Username, id).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return errUsernameTaken
		}
		if _, err := s.db.Exec(`UPDATE users SET username=? WHERE id=?`, *up.Username, id); err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return errUsernameTaken
			}
			return err
		}
	}
	if up.Display != nil {
		if _, err := s.db.Exec(`UPDATE users SET display_name=? WHERE id=?`, strings.TrimSpace(*up.Display), id); err != nil {
			return err
		}
	}
	if up.IsAdmin != nil {
		if _, err := s.db.Exec(`UPDATE users SET is_admin=? WHERE id=?`, *up.IsAdmin, id); err != nil {
			return err
		}
	}
	if up.Disabled != nil {
		if _, err := s.db.Exec(`UPDATE users SET disabled=? WHERE id=?`, *up.Disabled, id); err != nil {
			return err
		}
		if *up.Disabled {
			s.db.Exec(`DELETE FROM sessions WHERE user_id=?`, id)
		}
	}
	if up.QuotaMB != nil {
		var q any = *up.QuotaMB
		if *up.QuotaMB < 0 {
			q = nil
		}
		if _, err := s.db.Exec(`UPDATE users SET quota_mb=? WHERE id=?`, q, id); err != nil {
			return err
		}
	}
	if up.Email != nil {
		if _, err := s.db.Exec(`UPDATE users SET email=? WHERE id=?`, strings.TrimSpace(*up.Email), id); err != nil {
			return err
		}
	}
	if up.Password != nil && *up.Password != "" {
		b, err := bcrypt.GenerateFromPassword([]byte(*up.Password), bcrypt.DefaultCost)
		if err != nil {
			return err
		}
		if _, err := s.db.Exec(`UPDATE users SET password_hash=? WHERE id=?`, string(b), id); err != nil {
			return err
		}
	}
	return nil
}

// endSessions signs a user out everywhere, except in the session whose
// cookie value is keep ("" = no exception).
func (s *Store) endSessions(userID int64, keep string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE user_id=? AND token_hash!=?`, userID, hashToken(keep))
	return err
}

func (s *Store) countAdmins() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE is_admin=1 AND disabled=0`).Scan(&n)
	return n, err
}

// userFileIDs lists every file (live or trashed) owned by a user.
func (s *Store) userFileIDs(id int64) ([]string, error) {
	return s.ids(`SELECT id FROM files WHERE owner_id=?`, id)
}

func (s *Store) deleteUser(id int64) error {
	_, err := s.db.Exec(`DELETE FROM users WHERE id=?`, id)
	return err
}

// oidcIdentity is who a provider says has signed in.
type oidcIdentity struct {
	Provider, Subject     string
	Username, Email, Name string
	EmailVerified         bool
	Admin                 bool // in one of the provider's admin groups
}

// resolveOIDCUser maps an OIDC identity to a local account: an existing
// link, else a user with the same verified email, else (if allowed) a new
// account. A user with the same username or an unverified email only counts
// with matchAny: at many providers people pick those themselves, so anyone
// could claim to be "admin".
func (s *Store) resolveOIDCUser(id oidcIdentity, autoCreate, matchAny bool) (*User, error) {
	provider, sub, username, email, name, admin := id.Provider, id.Subject, id.Username, id.Email, id.Name, id.Admin
	var uid int64
	err := s.db.QueryRow(`SELECT user_id FROM user_identities WHERE provider_id=? AND subject=?`, provider, sub).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		var byEmail bool
		err = s.db.QueryRow(`SELECT id, ?!='' AND email=? COLLATE NOCASE AS by_email FROM users
			WHERE (?!='' AND username=? COLLATE NOCASE) OR by_email ORDER BY by_email DESC, id LIMIT 1`,
			email, email, username, username).Scan(&uid, &byEmail)
		if err == nil && !matchAny && !(byEmail && id.EmailVerified) {
			return nil, errNotLinked
		}
		if errors.Is(err, sql.ErrNoRows) {
			if !autoCreate {
				return nil, errNoAccount
			}
			base := firstNonEmpty(username, strings.Split(email, "@")[0], "user")
			uname := base
			for i := 2; ; i++ {
				var exists int
				s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE username=? COLLATE NOCASE`, uname).Scan(&exists)
				if exists == 0 {
					break
				}
				uname = fmt.Sprintf("%s%d", base, i)
			}
			res, err := s.db.Exec(`INSERT INTO users(username,password_hash,is_admin,created_at,email,display_name,auth_source) VALUES(?,'!',0,?,?,?,'oidc')`,
				uname, now(), email, name)
			if err != nil {
				return nil, err
			}
			uid, _ = res.LastInsertId()
		} else if err != nil {
			return nil, err
		}
		if _, err := s.db.Exec(`INSERT INTO user_identities(provider_id,subject,user_id,created_at) VALUES(?,?,?,?)`, provider, sub, uid, now()); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	s.db.Exec(`UPDATE users SET
		email=CASE WHEN ?!='' THEN ? ELSE email END,
		display_name=CASE WHEN ?!='' THEN ? ELSE display_name END,
		is_admin=CASE WHEN ? THEN 1 ELSE is_admin END WHERE id=?`, email, email, name, name, admin, uid)
	u, err := s.getUser(uid)
	if err == nil && u != nil && u.Disabled {
		return nil, errDisabled
	}
	return u, err
}

// ---------- quotas & stats ----------

// usedBytes counts everything a user stores: files, trash and old versions.
func (s *Store) usedBytes(userID int64) (int64, error) {
	var files, versions, pending int64
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(size),0) FROM files WHERE owner_id=?`, userID).Scan(&files); err != nil {
		return 0, err
	}
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(v.size),0) FROM file_versions v JOIN files f ON f.id=v.file_id WHERE f.owner_id=?`, userID).Scan(&versions); err != nil {
		return 0, err
	}
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(size),0) FROM uploads WHERE owner_id=?`, userID).Scan(&pending); err != nil {
		return 0, err
	}
	return files + versions + pending, nil
}

type UserUsage struct {
	UserID int64 `json:"user_id"`
	Files  int64 `json:"files"`
	Bytes  int64 `json:"bytes"`
}

func (s *Store) usageByUser() (map[int64]*UserUsage, error) {
	out := map[int64]*UserUsage{}
	rows, err := s.db.Query(`SELECT owner_id, COUNT(*), COALESCE(SUM(size),0) FROM files GROUP BY owner_id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		u := &UserUsage{}
		rows.Scan(&u.UserID, &u.Files, &u.Bytes)
		out[u.UserID] = u
	}
	rows.Close()
	rows, err = s.db.Query(`SELECT f.owner_id, COALESCE(SUM(v.size),0) FROM file_versions v JOIN files f ON f.id=v.file_id GROUP BY f.owner_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, b int64
		rows.Scan(&id, &b)
		if out[id] == nil {
			out[id] = &UserUsage{UserID: id}
		}
		out[id].Bytes += b
	}
	return out, rows.Err()
}

type SiteStats struct {
	Users           int64 `json:"users"`
	Files           int64 `json:"files"`
	Folders         int64 `json:"folders"`
	TrashFiles      int64 `json:"trash_files"`
	Versions        int64 `json:"versions"`
	LogicalBytes    int64 `json:"logical_bytes"`
	PhysicalBytes   int64 `json:"physical_bytes"`
	ActiveShares    int64 `json:"active_shares"`
	OpenRequests    int64 `json:"open_requests"`
	Downloads       int64 `json:"downloads"`
	Infected        int64 `json:"infected"`
	PendingScans    int64 `json:"pending_scans"`
	UploadsInFlight int64 `json:"uploads_in_flight"`
}

func (s *Store) stats() (*SiteStats, error) {
	st := &SiteStats{}
	t := now()
	q := []struct {
		dst *int64
		sql string
		arg []any
	}{
		{&st.Users, `SELECT COUNT(*) FROM users`, nil},
		{&st.Files, `SELECT COUNT(*) FROM files WHERE deleted_at IS NULL`, nil},
		{&st.Folders, `SELECT COUNT(*) FROM folders WHERE deleted_at IS NULL`, nil},
		{&st.TrashFiles, `SELECT COUNT(*) FROM files WHERE deleted_at IS NOT NULL`, nil},
		{&st.Versions, `SELECT COUNT(*) FROM file_versions`, nil},
		{&st.LogicalBytes, `SELECT (SELECT COALESCE(SUM(size),0) FROM files) + (SELECT COALESCE(SUM(size),0) FROM file_versions)`, nil},
		{&st.PhysicalBytes, `SELECT COALESCE(SUM(size),0) FROM (SELECT sha256, MAX(size) AS size FROM (SELECT sha256, size FROM files UNION ALL SELECT sha256, size FROM file_versions) GROUP BY sha256)`, nil},
		{&st.ActiveShares, `SELECT COUNT(*) FROM shares WHERE (expires_at IS NULL OR expires_at>?) AND (max_downloads IS NULL OR download_count<max_downloads)`, []any{t}},
		{&st.OpenRequests, `SELECT COUNT(*) FROM requests WHERE (expires_at IS NULL OR expires_at>?) AND (max_files IS NULL OR file_count<max_files)`, []any{t}},
		{&st.Downloads, `SELECT COALESCE(SUM(download_count),0) FROM shares`, nil},
		{&st.Infected, `SELECT COUNT(*) FROM files WHERE scan_status='infected'`, nil},
		{&st.PendingScans, `SELECT COUNT(*) FROM files WHERE scan_status='pending'`, nil},
		{&st.UploadsInFlight, `SELECT COUNT(*) FROM uploads`, nil},
	}
	for _, x := range q {
		if err := s.db.QueryRow(x.sql, x.arg...).Scan(x.dst); err != nil {
			return nil, err
		}
	}
	return st, nil
}

// ---------- audit ----------

type AuditEntry struct {
	ID       int64  `json:"id"`
	At       int64  `json:"at"`
	UserID   *int64 `json:"user_id"`
	Username string `json:"username"`
	IP       string `json:"ip"`
	Action   string `json:"action"`
	Target   string `json:"target"`
	Detail   string `json:"detail"`
}

func (s *Store) addAudit(userID int64, username, ip, action, target, detail string) error {
	var uid any
	if userID != 0 {
		uid = userID
	}
	_, err := s.db.Exec(`INSERT INTO audit(at,user_id,username,ip,action,target,detail) VALUES(?,?,?,?,?,?,?)`,
		now(), uid, username, ip, action, target, detail)
	return err
}

func (s *Store) listAudit(before int64, action, user string, limit int) ([]*AuditEntry, error) {
	q := `SELECT id, at, user_id, username, ip, action, target, detail FROM audit WHERE 1=1`
	var args []any
	if before > 0 {
		q += ` AND id<?`
		args = append(args, before)
	}
	if action != "" {
		q += ` AND action LIKE ?`
		args = append(args, action+"%")
	}
	if user != "" {
		q += ` AND username=? COLLATE NOCASE`
		args = append(args, user)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		var uid sql.NullInt64
		if err := rows.Scan(&e.ID, &e.At, &uid, &e.Username, &e.IP, &e.Action, &e.Target, &e.Detail); err != nil {
			return nil, err
		}
		e.UserID = ptrInt(uid)
		out = append(out, &e)
	}
	return out, rows.Err()
}

func (s *Store) purgeAudit(before int64) (int64, error) {
	r, err := s.db.Exec(`DELETE FROM audit WHERE at<?`, before)
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}

// ---------- blobs, versions, scans, thumbs ----------

// blobInUse reports whether any file or version still points at a blob.
func (s *Store) blobInUse(sha string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM files WHERE sha256=?) + (SELECT COUNT(*) FROM file_versions WHERE sha256=?)`, sha, sha).Scan(&n)
	return n > 0, err
}

func (s *Store) allFileBlobs() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT id, sha256 FROM files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, sha string
		rows.Scan(&id, &sha)
		out[id] = sha
	}
	return out, rows.Err()
}

// findSibling returns a live file with the same name in the same folder.
func (s *Store) findSibling(ownerID int64, folderID *string, name string) (*File, error) {
	var folder any
	if folderID != nil {
		folder = *folderID
	}
	f, err := scanFile(s.db.QueryRow(`SELECT `+fileCols+` FROM files f WHERE f.owner_id=? AND f.folder_id IS ? AND f.name=? AND f.deleted_at IS NULL LIMIT 1`,
		ownerID, folder, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return f, err
}

// childFolder finds a live folder by name inside parent (nil = top level).
func (s *Store) childFolder(ownerID int64, parent *string, name string) (string, error) {
	ids, err := s.ids(`SELECT id FROM folders WHERE owner_id=? AND parent_id IS ? AND name=? AND deleted_at IS NULL LIMIT 1`,
		ownerID, parent, name)
	if err != nil || len(ids) == 0 {
		return "", err
	}
	return ids[0], nil
}

// freeName returns name, or "name (2).ext", "name (3).ext"... when taken.
func freeName(name, ext string, taken func(string) (bool, error)) (string, error) {
	base, try := strings.TrimSuffix(name, ext), name
	for i := 2; ; i++ {
		used, err := taken(try)
		if err != nil || !used {
			return try, err
		}
		try = fmt.Sprintf("%s (%d)%s", base, i, ext)
	}
}

func (s *Store) freeFileName(ownerID int64, folder *string, name string) (string, error) {
	return freeName(name, filepath.Ext(name), func(n string) (bool, error) {
		f, err := s.findSibling(ownerID, folder, n)
		return f != nil, err
	})
}

func (s *Store) freeFolderName(ownerID int64, parent *string, name string) (string, error) {
	return freeName(name, "", func(n string) (bool, error) {
		id, err := s.childFolder(ownerID, parent, n)
		return id != "", err
	})
}

type Version struct {
	ID        string `json:"id"`
	FileID    string `json:"file_id"`
	Version   int64  `json:"version"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	Mime      string `json:"mime"`
	Uploader  string `json:"uploader"`
	CreatedAt int64  `json:"created_at"`
	Current   bool   `json:"current"`
}

// pushVersion archives the current content of a file and replaces it with a
// new blob, keeping the file id (and so its share links) stable.
func (s *Store) pushVersion(f *File, size int64, sha, mime, uploader string, maxVersions int) (dropped []string, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var cur int64
	if err := tx.QueryRow(`SELECT version FROM files WHERE id=?`, f.ID).Scan(&cur); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`INSERT INTO file_versions(id,file_id,version,size,sha256,mime,uploader,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		randomToken(9), f.ID, cur, f.Size, f.SHA256, f.Mime, f.Uploader, f.CreatedAt); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE files SET size=?, sha256=?, mime=?, uploader=?, created_at=?, version=?, thumb=0, scan_status='', scan_detail='' WHERE id=?`,
		size, sha, mime, uploader, now(), cur+1, f.ID); err != nil {
		return nil, err
	}
	if maxVersions > 0 {
		rows, err := tx.Query(`SELECT id, sha256 FROM file_versions WHERE file_id=? ORDER BY version DESC LIMIT -1 OFFSET ?`, f.ID, maxVersions)
		if err != nil {
			return nil, err
		}
		var ids []string
		for rows.Next() {
			var id, sh string
			rows.Scan(&id, &sh)
			ids = append(ids, id)
			dropped = append(dropped, sh)
		}
		rows.Close()
		for _, id := range ids {
			if _, err := tx.Exec(`DELETE FROM file_versions WHERE id=?`, id); err != nil {
				return nil, err
			}
		}
	}
	return dropped, tx.Commit()
}

func (s *Store) listVersions(fileID string) ([]*Version, error) {
	rows, err := s.db.Query(`SELECT id, file_id, version, size, sha256, mime, uploader, created_at FROM file_versions WHERE file_id=? ORDER BY version DESC`, fileID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Version{}
	for rows.Next() {
		var v Version
		if err := rows.Scan(&v.ID, &v.FileID, &v.Version, &v.Size, &v.SHA256, &v.Mime, &v.Uploader, &v.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &v)
	}
	return out, rows.Err()
}

func (s *Store) getVersion(id string) (*Version, error) {
	var v Version
	err := s.db.QueryRow(`SELECT id, file_id, version, size, sha256, mime, uploader, created_at FROM file_versions WHERE id=?`, id).
		Scan(&v.ID, &v.FileID, &v.Version, &v.Size, &v.SHA256, &v.Mime, &v.Uploader, &v.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &v, err
}

func (s *Store) deleteVersion(id string) error {
	_, err := s.db.Exec(`DELETE FROM file_versions WHERE id=?`, id)
	return err
}

func (s *Store) versionSHAs(fileID string) ([]string, error) {
	return s.ids(`SELECT sha256 FROM file_versions WHERE file_id=?`, fileID)
}

func (s *Store) setScan(fileID, status, detail string) error {
	_, err := s.db.Exec(`UPDATE files SET scan_status=?, scan_detail=? WHERE id=?`, status, detail, fileID)
	return err
}

type pendingFile struct{ ID, SHA, Name, Mime string }

func (s *Store) pendingFiles(where string, limit int) ([]pendingFile, error) {
	rows, err := s.db.Query(`SELECT id, sha256, name, mime FROM files WHERE `+where+` LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pendingFile
	for rows.Next() {
		var p pendingFile
		rows.Scan(&p.ID, &p.SHA, &p.Name, &p.Mime)
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) setThumb(fileID string, state int) error {
	_, err := s.db.Exec(`UPDATE files SET thumb=? WHERE id=?`, state, fileID)
	return err
}
