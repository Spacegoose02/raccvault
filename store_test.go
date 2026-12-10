package main

import (
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// TestUpgradeFromMVP builds a database and data folder the way the original
// MVP left them, then starts the current code on top and checks nothing is
// lost: schema migrations, blob migration, and the old share link.
func TestUpgradeFromMVP(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "raccvault.db")
	old, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(schemaV1); err != nil {
		t.Fatal(err)
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte("old-password"), bcrypt.MinCost)
	content := []byte("file from the MVP days")
	old.Exec(`INSERT INTO users(username,password_hash,is_admin,created_at) VALUES('admin',?,1,?)`, string(hash), now())
	old.Exec(`INSERT INTO files(id,owner_id,name,size,sha256,mime,created_at) VALUES('oldfile',1,'old.txt',?,?,'text/plain',?)`, len(content), sha(content), now())
	old.Exec(`INSERT INTO shares(id,token,file_id,created_at) VALUES('oldshare','oldtoken','oldfile',?)`, now())
	old.Close()
	os.MkdirAll(filepath.Join(dir, "files"), 0o750)
	os.WriteFile(filepath.Join(dir, "files", "oldfile"), content, 0o640)
	for _, d := range []string{"blobs", "thumbs", "tmp"} {
		os.MkdirAll(filepath.Join(dir, d), 0o750)
	}

	store, err := openStore(dbPath)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	defer store.Close()
	v, _ := store.getSetting("schema_version")
	if want := itoa(int64(len(migrations) + 1)); v != want {
		t.Errorf("schema_version = %q, want %s", v, want)
	}
	if err := store.ensureAdmin("admin", ""); err != nil {
		t.Fatal(err)
	}
	app, err := newApp(Config{DataDir: dir, ChunkBytes: 1 << 20, SessionTTL: time.Hour}, store)
	if err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(dir, "files")) {
		t.Error("old files/ folder should be emptied and removed")
	}
	if !fileExists(app.blobPath(sha(content))) {
		t.Fatal("old file was not moved into the blob store")
	}
	srv := newServerFor(t, app)
	e := &testEnv{t: t, app: app, srv: srv, dir: dir}
	c := e.login("admin", "old-password")
	if b := c.browse(""); len(b.Files) != 1 || b.Files[0].Name != "old.txt" {
		t.Fatalf("after upgrade root = %s", names(b.Files))
	}
	res := e.anon().get("/s/oldtoken/download")
	expectStatus(t, res, http.StatusOK)
	if string(res.body) != string(content) {
		t.Error("old share link serves the wrong bytes")
	}

	// Opening an up-to-date database again is a no-op.
	store.Close()
	again, err := openStore(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	again.Close()
}

func TestCleanupExpiredFiles(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	res := c.do("POST", "/api/uploads", map[string]any{"name": "tmp.txt", "size": 3, "expires_in_hours": 1})
	var up struct{ ID string }
	res.json(t, &up)
	res = c.request("PATCH", "/api/uploads/"+up.ID, stringsReader("abc"), map[string]string{"Upload-Offset": "0"})
	expectStatus(t, res, http.StatusCreated)
	var f File
	res.json(t, &f)
	if f.ExpiresAt == nil {
		t.Fatal("expiry not set")
	}
	keep := c.upload("keep.txt", []byte("keep"), "")

	e.app.cleanup()
	if got, _ := e.app.store.getFile(f.ID); got == nil {
		t.Fatal("cleanup removed a file before it expired")
	}
	e.app.store.db.Exec(`UPDATE files SET expires_at=? WHERE id=?`, now()-1, f.ID)
	e.app.cleanup()
	if got, _ := e.app.store.getFile(f.ID); got != nil {
		t.Error("expired file not purged")
	}
	if fileExists(e.app.blobPath(f.SHA256)) {
		t.Error("expired file's blob left on disk")
	}
	if got, _ := e.app.store.getFile(keep.ID); got == nil {
		t.Error("cleanup removed a file without expiry")
	}
}

func TestCleanupEmptiesOldTrash(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	d := c.mkdir("Old", "")
	inside := c.upload("in.txt", []byte("in"), d.ID)
	recent := c.upload("recent.txt", []byte("recent"), "")
	c.do("DELETE", "/api/folders/"+d.ID, nil)
	c.do("DELETE", "/api/files/"+recent.ID, nil)
	old := now() - 31*86400
	e.app.store.db.Exec(`UPDATE folders SET deleted_at=? WHERE id=?`, old, d.ID)

	e.app.cleanup()
	if got, _ := e.app.store.getFolder(d.ID); got != nil {
		t.Error("folder trashed 31 days ago not purged")
	}
	if got, _ := e.app.store.getFile(inside.ID); got != nil {
		t.Error("file inside purged folder not purged")
	}
	if got, _ := e.app.store.getFile(recent.ID); got == nil {
		t.Error("recently trashed file purged too early")
	}
}

func TestCleanupStaleUploadsAndSessions(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	res := c.do("POST", "/api/uploads", map[string]any{"name": "abandoned.bin", "size": 100})
	var up struct{ ID string }
	res.json(t, &up)
	e.app.store.db.Exec(`UPDATE uploads SET updated_at=? WHERE id=?`, now()-8*86400, up.ID)
	e.app.store.db.Exec(`UPDATE sessions SET expires_at=?`, now()-1)

	e.app.cleanup()
	if u, _ := e.app.store.getUpload(up.ID); u != nil {
		t.Error("stale upload not cancelled")
	}
	if fileExists(e.app.partPath(up.ID)) {
		t.Error("stale part file left on disk")
	}
	var n int
	e.app.store.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&n)
	if n != 0 {
		t.Errorf("%d expired sessions left", n)
	}
	expectStatus(t, c.get("/api/me"), http.StatusUnauthorized)
}

func TestSecretIsStable(t *testing.T) {
	e := newTestEnv(t)
	a, _ := e.app.store.secret()
	b, _ := e.app.store.secret()
	if len(a) != 32 || string(a) != string(b) {
		t.Error("server secret changes between calls")
	}
}
