package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"git.sgiu.net/underwood02/raccvault/internal/syncclient"
)

// syncer sets up a local folder linked to a remote folder for a user.
func (e *testEnv) syncer(t *testing.T, c *client, remote string) *syncclient.Engine {
	t.Helper()
	var tok APIToken
	c.do("POST", "/api/tokens", map[string]any{"name": "sync"}).json(t, &tok)
	dir := t.TempDir()
	cfg := syncclient.Config{Server: e.srv.URL, Token: tok.Token, Remote: remote}
	if err := syncclient.SaveConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	return &syncclient.Engine{Local: dir, Config: cfg, Host: "testpc",
		Client: &syncclient.Client{Server: e.srv.URL, Token: tok.Token}}
}

func runSync(t *testing.T, eng *syncclient.Engine) syncclient.Result {
	t.Helper()
	res, err := eng.Run(context.Background())
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if len(res.Errors) > 0 {
		t.Fatalf("sync errors: %v", res.Errors)
	}
	return res
}

func writeLocal(t *testing.T, eng *syncclient.Engine, rel, content string) {
	t.Helper()
	p := filepath.Join(eng.Local, filepath.FromSlash(rel))
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readLocal(eng *syncclient.Engine, rel string) string {
	b, err := os.ReadFile(filepath.Join(eng.Local, filepath.FromSlash(rel)))
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

// localFiles lists synced files (not the sync metadata or .syncignore).
func localFiles(eng *syncclient.Engine) string {
	var out []string
	filepath.WalkDir(eng.Local, func(p string, d os.DirEntry, err error) error {
		rel, _ := filepath.Rel(eng.Local, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() && rel == syncclient.MetaDir {
			return filepath.SkipDir
		}
		if !d.IsDir() && rel != ".syncignore" {
			out = append(out, rel)
		}
		return nil
	})
	sort.Strings(out)
	return strings.Join(out, ",")
}

func remoteFiles(t *testing.T, c *client, folder string) map[string]string {
	t.Helper()
	var tree struct {
		Files []syncEntry `json:"files"`
	}
	c.get("/api/sync/tree?folder=" + folder).json(t, &tree)
	out := map[string]string{}
	for _, f := range tree.Files {
		res := c.get("/api/files/" + f.ID + "/download")
		out[f.Path] = res.str()
	}
	return out
}

func TestSyncBothWays(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("sam")
	// Something already on the server...
	docs := c.mkdir("Laptop", "")
	sub := c.mkdir("Notes", docs.ID)
	c.upload("server.txt", []byte("from server"), sub.ID)
	// ...and something already on the computer.
	eng := e.syncer(t, c, "Laptop")
	writeLocal(t, eng, "local.txt", "from laptop")
	writeLocal(t, eng, "Deep/Er/file.md", "nested")
	writeLocal(t, eng, "Thumbs.db", "junk")              // ignored by default
	writeLocal(t, eng, "node_modules/x/index.js", "big") // ignored by default

	res := runSync(t, eng)
	if res.Uploaded != 2 || res.Downloaded != 1 {
		t.Errorf("first run = %s", res)
	}
	if got := readLocal(eng, "Notes/server.txt"); got != "from server" {
		t.Errorf("downloaded = %q", got)
	}
	r := remoteFiles(t, c, docs.ID)
	if r["local.txt"] != "from laptop" || r["Deep/Er/file.md"] != "nested" || len(r) != 3 {
		t.Errorf("server has %v", r)
	}

	// Nothing changed: nothing happens.
	if res := runSync(t, eng); res.String() != (syncclient.Result{}).String() {
		t.Errorf("idle run did work: %s", res)
	}

	// Edit locally → new version on the server (old one kept).
	writeLocal(t, eng, "local.txt", "edited on laptop")
	runSync(t, eng)
	r = remoteFiles(t, c, docs.ID)
	if r["local.txt"] != "edited on laptop" {
		t.Errorf("server copy = %q", r["local.txt"])
	}
	var vs []Version
	for _, f := range c.browse(docs.ID).Files {
		if f.Name == "local.txt" {
			c.get("/api/files/" + f.ID + "/versions").json(t, &vs)
		}
	}
	if len(vs) != 2 {
		t.Errorf("versions after edit = %d", len(vs))
	}

	// Edit on the server → downloaded.
	c.upload("server.txt", []byte("edited on server"), sub.ID)
	runSync(t, eng)
	if got := readLocal(eng, "Notes/server.txt"); got != "edited on server" {
		t.Errorf("after server edit = %q", got)
	}

	// Delete locally → trashed on the server (restorable).
	os.Remove(filepath.Join(eng.Local, "local.txt"))
	res = runSync(t, eng)
	if res.DeletedRemote != 1 {
		t.Errorf("local delete: %s", res)
	}
	var trash struct{ Files []File }
	c.get("/api/trash").json(t, &trash)
	if len(trash.Files) != 1 || trash.Files[0].Name != "local.txt" {
		t.Errorf("trash = %+v", trash.Files)
	}

	// Delete on the server → removed here.
	for _, f := range c.browse(sub.ID).Files {
		c.do("DELETE", "/api/files/"+f.ID, nil)
	}
	res = runSync(t, eng)
	if res.DeletedLocal != 1 || readLocal(eng, "Notes/server.txt") != "<missing>" {
		t.Errorf("server delete: %s", res)
	}
}

func TestSyncConflictKeepsBoth(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("sam")
	eng := e.syncer(t, c, "Shared")
	writeLocal(t, eng, "plan.txt", "v1")
	runSync(t, eng)
	folder := eng.Config.RemoteID

	writeLocal(t, eng, "plan.txt", "laptop version")
	c.upload("plan.txt", []byte("server version"), folder)
	res := runSync(t, eng)
	if res.Conflicts != 1 {
		t.Fatalf("conflict run = %s", res)
	}
	if got := readLocal(eng, "plan.txt"); got != "server version" {
		t.Errorf("plan.txt = %q", got)
	}
	files := localFiles(eng)
	if !strings.Contains(files, "plan (conflict testpc ") {
		t.Fatalf("no conflict copy: %s", files)
	}
	r := remoteFiles(t, c, folder)
	if len(r) != 2 {
		t.Errorf("server should have both copies: %v", r)
	}
	for p, body := range r {
		if strings.Contains(p, "conflict") && body != "laptop version" {
			t.Errorf("conflict copy on server = %q", body)
		}
	}
	// And it settles.
	if res := runSync(t, eng); res.String() != (syncclient.Result{}).String() {
		t.Errorf("after conflict: %s", res)
	}
}

func TestSyncTwoComputers(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("sam")
	a := e.syncer(t, c, "Team")
	b := e.syncer(t, c, "Team")
	writeLocal(t, a, "from-a.txt", "A")
	writeLocal(t, b, "from-b.txt", "B")
	runSync(t, a)
	runSync(t, b)
	runSync(t, a)
	if localFiles(a) != "from-a.txt,from-b.txt" || localFiles(b) != "from-a.txt,from-b.txt" {
		t.Fatalf("a=%s b=%s", localFiles(a), localFiles(b))
	}
	writeLocal(t, b, "from-a.txt", "A edited on B")
	runSync(t, b)
	runSync(t, a)
	if readLocal(a, "from-a.txt") != "A edited on B" {
		t.Errorf("edit didn't travel: %q", readLocal(a, "from-a.txt"))
	}
	os.Remove(filepath.Join(a.Local, "from-b.txt"))
	runSync(t, a)
	runSync(t, b)
	if localFiles(b) != "from-a.txt" {
		t.Errorf("delete didn't travel: %s", localFiles(b))
	}
}

func TestSyncMoveIsLinkedNotReuploaded(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("sam")
	eng := e.syncer(t, c, "Photos")
	big := string(payload("photo", 300_000))
	writeLocal(t, eng, "IMG_1.jpg", big)
	runSync(t, eng)
	os.MkdirAll(filepath.Join(eng.Local, "2026"), 0o755)
	os.Rename(filepath.Join(eng.Local, "IMG_1.jpg"), filepath.Join(eng.Local, "2026", "IMG_1.jpg"))
	res := runSync(t, eng)
	if res.Linked != 1 || res.Uploaded != 0 || res.DeletedRemote != 1 {
		t.Errorf("move = %+v", res)
	}
	r := remoteFiles(t, c, eng.Config.RemoteID)
	if r["2026/IMG_1.jpg"] != big || len(r) != 1 {
		t.Errorf("server after move has %d files", len(r))
	}
}

func TestSyncRefusesMassDelete(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("sam")
	eng := e.syncer(t, c, "Backup")
	for i := 0; i < 12; i++ {
		writeLocal(t, eng, "f"+itoa(int64(i))+".txt", "x"+itoa(int64(i)))
	}
	runSync(t, eng)
	for i := 0; i < 12; i++ {
		os.Remove(filepath.Join(eng.Local, "f"+itoa(int64(i))+".txt"))
	}
	if _, err := eng.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("mass delete not refused: %v", err)
	}
	if n := len(remoteFiles(t, c, eng.Config.RemoteID)); n != 12 {
		t.Errorf("server lost files: %d left", n)
	}
	eng.AllowMassDelete = true
	runSync(t, eng)
	if n := len(remoteFiles(t, c, eng.Config.RemoteID)); n != 0 {
		t.Errorf("explicit mass delete left %d", n)
	}
}

func TestSyncIgnoreFile(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("sam")
	eng := e.syncer(t, c, "Code")
	writeLocal(t, eng, ".syncignore", "*.log\nbuild/\n/secret.txt\n!keep.log\n")
	writeLocal(t, eng, "a.log", "x")
	writeLocal(t, eng, "keep.log", "kept")
	writeLocal(t, eng, "build/out.bin", "x")
	writeLocal(t, eng, "secret.txt", "x")
	writeLocal(t, eng, "sub/secret.txt", "not anchored here")
	runSync(t, eng)
	r := remoteFiles(t, c, eng.Config.RemoteID)
	var got []string
	for p := range r {
		got = append(got, p)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != ".syncignore,keep.log,sub/secret.txt" { // the rules themselves travel too
		t.Errorf("synced %v", got)
	}
}

func TestIgnoreRules(t *testing.T) {
	ig := syncclient.ParseIgnore(syncclient.DefaultIgnore)
	for _, p := range []string{"Thumbs.db", "a/b/.DS_Store", "~$report.docx", "x/node_modules/y.js", ".git/config", "dl.crdownload"} {
		if !ig.Match(p, false) {
			t.Errorf("%s not ignored", p)
		}
	}
	for _, p := range []string{"report.docx", "photos/img.jpg", "git/config", "modules/x.js"} {
		if ig.Match(p, false) {
			t.Errorf("%s ignored", p)
		}
	}
}

func TestSyncAPI(t *testing.T) {
	e := newTestEnv(t)
	alice, bob := e.newUser("alice"), e.newUser("bob")
	var out struct{ ID string }
	res := alice.do("POST", "/api/sync/folder", map[string]any{"path": "A/B/C"})
	expectStatus(t, res, http.StatusOK)
	res.json(t, &out)
	var again struct{ ID string }
	alice.do("POST", "/api/sync/folder", map[string]any{"path": "/A/B/C/"}).json(t, &again)
	if out.ID == "" || again.ID != out.ID {
		t.Errorf("folder ids %q %q", out.ID, again.ID)
	}
	expectStatus(t, alice.do("POST", "/api/sync/folder", map[string]any{"path": "A/../x"}), http.StatusBadRequest)
	expectStatus(t, bob.get("/api/sync/tree?folder="+out.ID), http.StatusNotFound)

	secret := []byte("alice's secret document")
	alice.upload("secret.txt", secret, out.ID)
	// Bob knows the hash but not the content: he must not get a copy.
	res = bob.do("POST", "/api/sync/link", map[string]any{"sha256": sha(secret), "name": "stolen.txt"})
	expectStatus(t, res, http.StatusNotFound)
	// Alice can copy her own content without re-uploading.
	res = alice.do("POST", "/api/sync/link", map[string]any{"sha256": sha(secret), "name": "copy.txt"})
	expectStatus(t, res, http.StatusCreated)
	var f File
	res.json(t, &f)
	if r := alice.get("/api/files/" + f.ID + "/download"); r.str() != string(secret) {
		t.Error("linked copy has the wrong content")
	}
	var tree struct {
		Files   []syncEntry `json:"files"`
		Folders []string    `json:"folders"`
	}
	alice.get("/api/sync/tree").json(t, &tree)
	paths := []string{}
	for _, f := range tree.Files {
		paths = append(paths, f.Path)
	}
	sort.Strings(paths)
	if strings.Join(paths, ",") != "A/B/C/secret.txt,copy.txt" || strings.Join(tree.Folders, ",") != "A,A/B,A/B/C" {
		t.Errorf("root tree = %v %v", paths, tree.Folders)
	}
}
