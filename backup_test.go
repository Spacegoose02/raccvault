package main

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// waitJob waits for a backup or integrity check started through the API.
func (e *testEnv) waitJob(t *testing.T, c *client) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var st map[string]any
		c.get("/api/admin/backup").json(t, &st)
		if st["running"] == "" {
			return st
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("job did not finish")
	return nil
}

func (e *testEnv) setBackupDir(t *testing.T, keep int) string {
	t.Helper()
	dir := t.TempDir()
	s := e.app.settings()
	s.Backup = BackupSettings{Dir: dir, Keep: keep, IntervalHours: 24}
	if err := s.Backup.validate(e.app.cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	if err := e.app.applySettings(s); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestBackupIncrementalAndPrune(t *testing.T) {
	e := newTestEnv(t)
	admin := e.adminClient()
	dir := e.setBackupDir(t, 2)
	admin.upload("a.txt", payload("a", 5000), "")
	admin.upload("b.txt", payload("b", 7000), "")

	expectStatus(t, admin.do("POST", "/api/admin/backup/backup", nil), http.StatusAccepted)
	st := e.waitJob(t, admin)
	last := st["last_backup"].(map[string]any)
	if last["copied"].(float64) != 2 || last["reused"].(float64) != 0 {
		t.Fatalf("first backup: %v", last)
	}

	// The second run only copies the new file.
	admin.upload("c.txt", payload("c", 3000), "")
	res, err := e.app.backupToDir(context.Background(), dir, 2, func(int, int) {})
	if err != nil || res.Copied != 1 || res.Reused != 2 {
		t.Fatalf("second backup: %+v %v", res, err)
	}
	if res.Snapshot == last["snapshot"] {
		t.Fatal("snapshot names must be unique")
	}

	// A file deleted for good disappears from the backup once no kept
	// snapshot needs it.
	f := admin.upload("gone.txt", payload("gone", 4000), "")
	e.app.backupToDir(context.Background(), dir, 2, func(int, int) {})
	admin.do("DELETE", "/api/files/"+f.ID, nil)
	expectStatus(t, admin.do("POST", "/api/trash/purge", map[string]any{"all": true}), http.StatusNoContent)
	for i := 0; i < 2; i++ {
		if _, err := e.app.backupToDir(context.Background(), dir, 2, func(int, int) {}); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(listSnapshots(dir)); n != 2 {
		t.Fatalf("kept %d snapshots, want 2", n)
	}
	if fileExists(filepath.Join(dir, "blobs", sha(payload("gone", 4000))[:2], sha(payload("gone", 4000)))) {
		t.Fatal("prune should remove blobs no snapshot needs")
	}
	if !fileExists(filepath.Join(dir, "blobs", sha(payload("a", 5000))[:2], sha(payload("a", 5000)))) {
		t.Fatal("prune removed a blob that's still needed")
	}

	var status struct {
		Snapshots []map[string]any `json:"snapshots"`
	}
	admin.get("/api/admin/backup").json(t, &status)
	if len(status.Snapshots) != 2 || status.Snapshots[1]["files"].(float64) != 3 {
		t.Fatalf("status snapshots: %+v", status.Snapshots)
	}
}

func TestBackupSettingsValidation(t *testing.T) {
	e := newTestEnv(t)
	bad := []BackupSettings{
		{Dir: "relative/path"},
		{Dir: "/does/not/exist/anywhere"},
		{Dir: e.app.cfg.DataDir},
		{Dir: filepath.Join(e.app.cfg.DataDir, "blobs")},
		{Dir: t.TempDir(), IntervalHours: -1},
	}
	for _, b := range bad {
		if err := b.validate(e.app.cfg.DataDir); err == nil {
			t.Errorf("%+v should be refused", b)
		}
	}
	ok := BackupSettings{Dir: t.TempDir() + "/"}
	if err := ok.validate(e.app.cfg.DataDir); err != nil || ok.Keep != 7 {
		t.Fatalf("valid settings refused: %v %+v", err, ok)
	}
	// Without a folder, starting a backup explains what to do.
	r := e.adminClient().do("POST", "/api/admin/backup/backup", nil)
	expectStatus(t, r, http.StatusBadRequest)
}

func TestIntegrityCheckFindsDamage(t *testing.T) {
	e := newTestEnv(t)
	smtp := e.withMail(t)
	admin := e.adminClient()
	setEmail(t, admin, "admin@example.com", nil)
	admin.upload("good.txt", payload("good", 4000), "")
	admin.upload("bad.txt", payload("bad", 4000), "")
	admin.upload("lost.txt", payload("lost", 4000), "")

	expectStatus(t, admin.do("POST", "/api/admin/backup/check", nil), http.StatusAccepted)
	st := e.waitJob(t, admin)
	chk := st["last_check"].(map[string]any)
	if chk["database"] != "ok" || len(chk["problems"].([]any)) != 0 || chk["blobs"].(float64) != 3 {
		t.Fatalf("clean check: %v", chk)
	}

	os.WriteFile(e.app.blobPath(sha(payload("bad", 4000))), []byte("bit rot"), 0o640)
	os.Remove(e.app.blobPath(sha(payload("lost", 4000))))
	res, err := e.app.checkIntegrity(context.Background(), func(int, int) {})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(res.Problems, "\n")
	if len(res.Problems) != 2 || !strings.Contains(joined, "damaged: ") || !strings.Contains(joined, "bad.txt") ||
		!strings.Contains(joined, "missing: ") || !strings.Contains(joined, "lost.txt") {
		t.Fatalf("problems: %v", res.Problems)
	}

	// Run through the job so admins are alerted.
	e.app.startJob("check")
	e.waitJob(t, admin)
	e.app.flushAlerts()
	found := false
	for _, m := range smtp.sent() {
		found = found || strings.Contains(m.Data, "bad.txt")
	}
	if !found {
		t.Fatalf("admin wasn't emailed about the damage: %+v", smtp.sent())
	}

	// A backup with damaged originals still saves everything else and
	// reports the problem.
	dir := e.setBackupDir(t, 3)
	br, err := e.app.backupToDir(context.Background(), dir, 3, func(int, int) {})
	if err != nil || br.Copied != 1 || len(br.Problems) != 2 {
		t.Fatalf("backup over damage: %+v %v", br, err)
	}
}

func TestBackupDownloadAndRestore(t *testing.T) {
	e := newTestEnv(t)
	admin := e.adminClient()
	alice := e.newUser("alice")
	fa := alice.upload("notes.txt", []byte("alice's notes"), "")
	admin.upload("big.bin", payload("big", 200_000), "")

	r := admin.get("/api/admin/backup/download")
	expectStatus(t, r, http.StatusOK)
	if !strings.Contains(r.Header.Get("Content-Disposition"), ".tar") {
		t.Fatalf("disposition: %q", r.Header.Get("Content-Disposition"))
	}
	names := map[string]bool{}
	tr := tar.NewReader(bytes.NewReader(r.body))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names[h.Name] = true
	}
	if !names["raccvault.db"] || !names["manifest.json"] || !names["blobs/"+sha(payload("big", 200_000))[:2]+"/"+sha(payload("big", 200_000))] {
		t.Fatalf("tar contents: %v", names)
	}
	tarPath := filepath.Join(t.TempDir(), "backup.tar")
	os.WriteFile(tarPath, r.body, 0o640)

	// Restore the download into an empty data folder and start a server on it.
	var out bytes.Buffer
	restored := filepath.Join(t.TempDir(), "data")
	if err := restoreBackup(tarPath, "", restored, false, false, &out); err != nil {
		t.Fatalf("restore: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "check out") {
		t.Fatalf("output: %s", out.String())
	}
	e2 := envFromDir(t, restored)
	a2 := e2.login("alice", "alice-password")
	got := a2.get("/api/files/" + fa.ID + "/download")
	expectStatus(t, got, http.StatusOK)
	if got.str() != "alice's notes" {
		t.Fatalf("restored content: %q", got.str())
	}

	// Restoring over an existing database needs -force and keeps the old one.
	if err := restoreBackup(tarPath, "", restored, false, false, io.Discard); err == nil {
		t.Fatal("restore over an existing database should need force")
	}

	// A folder backup with a damaged blob fails verification.
	dir := e.setBackupDir(t, 3)
	if _, err := e.app.backupToDir(context.Background(), dir, 3, func(int, int) {}); err != nil {
		t.Fatal(err)
	}
	if err := restoreBackup(dir, "", "", true, false, io.Discard); err != nil {
		t.Fatalf("verify clean backup: %v", err)
	}
	bigSHA := sha(payload("big", 200_000))
	os.WriteFile(filepath.Join(dir, "blobs", bigSHA[:2], bigSHA), []byte("damaged"), 0o640)
	out.Reset()
	if err := restoreBackup(dir, "", filepath.Join(t.TempDir(), "x"), false, false, &out); err == nil ||
		!strings.Contains(out.String(), bigSHA) {
		t.Fatalf("damaged backup should fail: %v\n%s", err, out.String())
	}
	// The next backup repairs it, because the size no longer matches.
	if _, err := e.app.backupToDir(context.Background(), dir, 3, func(int, int) {}); err != nil {
		t.Fatal(err)
	}
	if err := restoreBackup(dir, "", "", true, false, io.Discard); err != nil {
		t.Fatalf("backup should repair a damaged copy: %v", err)
	}
}

func TestBackupAdminOnly(t *testing.T) {
	e := newTestEnv(t)
	bob := e.newUser("bob")
	for _, p := range []string{"/api/admin/backup", "/api/admin/backup/download"} {
		if r := bob.get(p); r.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s as user: %d", p, r.StatusCode)
		}
	}
	if r := bob.do("POST", "/api/admin/backup/check", nil); r.StatusCode != http.StatusForbidden {
		t.Errorf("POST check as user: %d", r.StatusCode)
	}
	if r := e.anon().get("/api/admin/backup/download"); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("anonymous download: %d", r.StatusCode)
	}
	admin := e.adminClient()
	expectStatus(t, admin.do("POST", "/api/admin/backup/nonsense", nil), http.StatusNotFound)
}

// envFromDir starts a test server on an existing data folder.
func envFromDir(t *testing.T, dir string) *testEnv {
	t.Helper()
	for _, d := range []string{"blobs", "thumbs", "tmp"} {
		os.MkdirAll(filepath.Join(dir, d), 0o750)
	}
	store, err := openStore(filepath.Join(dir, "raccvault.db"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{DataDir: dir, AdminUser: testAdmin, ChunkBytes: 64 << 10, TrashDays: 30,
		SessionTTL: time.Hour, CleanupInterval: time.Hour}
	app, err := newApp(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return &testEnv{t: t, app: app, srv: newServerFor(t, app), dir: dir}
}
