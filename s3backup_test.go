package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These tests need an S3-compatible server, for example:
//
//	moto_server -p 5055   (then create a bucket called rv-backups)
//	RACCVAULT_TEST_S3=http://127.0.0.1:5055 go test -run S3Backup
func testS3(t *testing.T) S3Settings {
	ep := os.Getenv("RACCVAULT_TEST_S3")
	if ep == "" {
		t.Skip("set RACCVAULT_TEST_S3 to an S3 endpoint with a bucket called rv-backups")
	}
	s := S3Settings{Enabled: true, Endpoint: ep, Bucket: "rv-backups", Prefix: "t-" + strings.ToLower(randomToken(6)),
		AccessKey: "test", SecretKey: "test", PathStyle: true, Keep: 2}
	if err := s.validate(); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestS3Backup(t *testing.T) {
	cfg := testS3(t)
	old := s3PartSize
	s3PartSize = 5 << 20 // S3's minimum, so the big file goes up in parts
	t.Cleanup(func() { s3PartSize = old })

	e := newTestEnv(t)
	alice := e.newUser("alice")
	small := alice.upload("notes.txt", []byte("alice's notes"), "")
	big := payload("big", 12<<20)
	alice.upload("video.bin", big, "")
	ctx := context.Background()
	nop := func(int, int) {}

	res, err := e.app.backupToS3(ctx, cfg, nop)
	if err != nil || res.Copied != 2 || res.Reused != 0 || len(res.Snapshots) != 1 {
		t.Fatalf("first: %+v %v", res, err)
	}
	// Incremental: only the new file goes up.
	gone := alice.upload("temp.txt", []byte("short-lived"), "")
	res, err = e.app.backupToS3(ctx, cfg, nop)
	if err != nil || res.Copied != 1 || res.Reused != 2 {
		t.Fatalf("second: %+v %v", res, err)
	}
	// Keep 2: the third run prunes the first snapshot; the deleted file's
	// blob disappears once no kept snapshot needs it.
	alice.do("DELETE", "/api/files/"+gone.ID, nil)
	alice.do("POST", "/api/trash/purge", map[string]any{"all": true})
	for i := 0; i < 2; i++ {
		if res, err = e.app.backupToS3(ctx, cfg, nop); err != nil {
			t.Fatal(err)
		}
	}
	if len(res.Snapshots) != 2 || res.Pruned != 1 {
		t.Fatalf("after prune: %+v", res)
	}
	c := newS3(cfg)
	blobs, _ := c.list(ctx, "blobs/")
	if len(blobs) != 2 {
		t.Fatalf("blobs in bucket: %+v", blobs)
	}
	// The big file arrived intact through multipart.
	body, err := c.get(ctx, "blobs/"+sha(big)[:2]+"/"+sha(big))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(body)
	body.Close()
	if !bytes.Equal(got, big) {
		t.Fatal("multipart upload corrupted the file")
	}

	// A damaged original is reported, not sent.
	bad := alice.upload("bad.txt", []byte("will rot"), "")
	os.WriteFile(e.app.blobPath(bad.SHA256), []byte("rotten"), 0o640)
	res, err = e.app.backupToS3(ctx, cfg, nop)
	if err != nil || len(res.Problems) != 1 || !strings.Contains(res.Problems[0], "bad.txt") {
		t.Fatalf("damage: %+v %v", res, err)
	}
	os.WriteFile(e.app.blobPath(bad.SHA256), []byte("will rot"), 0o640)
	if _, err := e.app.backupToS3(ctx, cfg, nop); err != nil {
		t.Fatal(err)
	}

	// Restore the newest snapshot into an empty data folder.
	staging := t.TempDir()
	var out bytes.Buffer
	snap, err := downloadS3Backup(ctx, cfg, "", staging, &out)
	if err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(t.TempDir(), "data")
	if err := restoreBackup(staging, snap, restored, false, false, &out); err != nil {
		t.Fatalf("restore: %v\n%s", err, out.String())
	}
	e2 := envFromDir(t, restored)
	a2 := e2.login("alice", "alice-password")
	if r := a2.get("/api/files/" + small.ID + "/download"); r.str() != "alice's notes" {
		t.Fatalf("restored: %q", r.str())
	}

	// Wrong credentials give a clear error.
	badCfg := cfg
	badCfg.Bucket = "no-such-bucket"
	if _, err := e.app.backupToS3(ctx, badCfg, nop); err == nil || !strings.Contains(err.Error(), "S3") {
		t.Fatalf("bad bucket: %v", err)
	}
}

func TestS3BackupSettings(t *testing.T) {
	e := newTestEnv(t)
	admin := e.adminClient()
	var d struct {
		Settings Settings `json:"settings"`
	}
	admin.get("/api/admin/settings").json(t, &d)
	s := d.Settings
	s.Backup.S3 = S3Settings{Enabled: true, Endpoint: "https://s3.example.com", Bucket: "b", AccessKey: "AK", SecretKey: "very-secret"}
	expectStatus(t, admin.do("PUT", "/api/admin/settings", s), http.StatusOK)
	r := admin.get("/api/admin/settings")
	if strings.Contains(r.str(), "very-secret") || !strings.Contains(r.str(), `"has_secret":true`) {
		t.Fatal("secret key must never be sent back")
	}
	if strings.Contains(admin.get("/api/admin/backup").str(), "very-secret") {
		t.Fatal("secret key leaked in backup status")
	}
	// Saving again with a blank secret keeps it.
	s.Backup.S3.SecretKey = ""
	expectStatus(t, admin.do("PUT", "/api/admin/settings", s), http.StatusOK)
	if e.app.settings().Backup.S3.SecretKey != "very-secret" {
		t.Fatal("blank secret should keep the saved one")
	}
	// A new access key needs its secret.
	s.Backup.S3.AccessKey = "AK2"
	expectStatus(t, admin.do("PUT", "/api/admin/settings", s), http.StatusBadRequest)
}
