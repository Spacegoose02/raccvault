package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.sgiu.net/underwood02/raccvault/internal/syncapp"
	"git.sgiu.net/underwood02/raccvault/internal/syncclient"
)

func plain(b []byte) ([]byte, error) { return b, nil }

func appStore(t *testing.T) syncapp.Store {
	return syncapp.Store{Path: filepath.Join(t.TempDir(), "app", "config.json"), Seal: plain, Unseal: plain}
}

// startApp signs in like the setup window does and runs the app.
func startApp(t *testing.T, e *testEnv, user string) *syncapp.Runner {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &syncapp.SignIn{Device: "testpc"}
	if err := s.FindServer(ctx, e.srv.URL+"/#/files"); err != nil {
		t.Fatal(err)
	}
	tok, err := s.Password(ctx, user, user+"-password")
	if err != nil {
		t.Fatal(err)
	}
	r, err := syncapp.NewRunner(appStore(t))
	if err != nil {
		t.Fatal(err)
	}
	r.Every = time.Hour // tests ask for each round
	if err := r.SignedIn(s.Server, user, tok); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return r
}

func waitFor(t *testing.T, r *syncapp.Runner, what string, ok func(syncapp.Status) bool) syncapp.Status {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if s := r.Status(); ok(s) {
			return s
		}
	}
	t.Fatalf("never got to %q: %+v", what, r.Status())
	panic("unreachable")
}

// round runs one more sync and waits for it to end in the given state.
func round(t *testing.T, r *syncapp.Runner, want syncapp.State) syncapp.Status {
	t.Helper()
	was := r.Status().Folders[0].Last
	r.SyncNow()
	return waitFor(t, r, "next round", func(s syncapp.Status) bool {
		return s.State == want && (want != syncapp.Synced || s.Folders[0].Last.After(was))
	})
}

func TestSyncAppSignInTwoFactor(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("tess")
	secret, _ := enable2FA(t, c)
	ctx := context.Background()
	s := &syncapp.SignIn{Device: "LAPTOP"}
	if err := s.FindServer(ctx, e.srv.URL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Password(ctx, "tess", "nope"); err == nil || err.Error() != "wrong username or password" {
		t.Errorf("wrong password: %v", err)
	}
	if _, err := s.Password(ctx, "tess", "tess-password"); !errors.Is(err, syncapp.ErrNeedCode) {
		t.Fatalf("want a code prompt, got %v", err)
	}
	if _, err := s.Code(ctx, "000000"); err == nil || err.Error() != "wrong code" {
		t.Errorf("wrong code: %v", err)
	}
	tok, err := s.Code(ctx, totpAt(secret, time.Now().Unix()/30+1))
	if err != nil {
		t.Fatal(err)
	}
	if u, err := syncapp.CheckToken(ctx, s.Server, tok); err != nil || u != "tess" {
		t.Errorf("token belongs to %q, %v", u, err)
	}
	var list []APIToken
	c.get("/api/tokens").json(t, &list)
	if len(list) != 1 || list[0].Name != "Sync app on LAPTOP" || list[0].ReadOnly {
		t.Errorf("tokens = %+v", list)
	}
}

func TestSyncAppFindServer(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	s := &syncapp.SignIn{}
	// No scheme: a local address falls back to http.
	if err := s.FindServer(ctx, strings.TrimPrefix(e.srv.URL, "http://")); err != nil || s.Server != e.srv.URL {
		t.Errorf("got %q, %v", s.Server, err)
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("<html>hello</html>")) }))
	defer other.Close()
	if err := s.FindServer(ctx, other.URL); err == nil || !strings.Contains(err.Error(), "no RaccVault") {
		t.Errorf("some other site: %v", err)
	}
	for _, bad := range []string{"", "ftp://x", "http://"} {
		if err := s.FindServer(ctx, bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSyncAppTwoComputers(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("sam")
	ctx := context.Background()

	pc1 := startApp(t, e, "sam")
	docs := filepath.Join(t.TempDir(), "Documents")
	os.MkdirAll(docs, 0o755)
	os.WriteFile(filepath.Join(docs, "a.txt"), []byte("from pc1"), 0o644)
	if err := pc1.Add(ctx, docs, syncapp.SuggestRemote("PC1", docs)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, pc1, "synced", func(s syncapp.Status) bool { return s.State == syncapp.Synced })
	c.upload("top.txt", []byte("top level"), "")

	// The second one gets everything, and can add to it.
	pc2 := startApp(t, e, "sam")
	if got, err := pc2.RemoteFolders(ctx); err != nil || strings.Join(got, ",") != "PC1,PC1/Documents" {
		t.Errorf("folders to choose from: %v, %v", got, err)
	}
	all := filepath.Join(t.TempDir(), "RaccVault")
	if err := pc2.Add(ctx, all, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, pc2, "synced", func(s syncapp.Status) bool { return s.State == syncapp.Synced })
	for p, want := range map[string]string{"PC1/Documents/a.txt": "from pc1", "top.txt": "top level"} {
		if b, _ := os.ReadFile(filepath.Join(all, p)); string(b) != want {
			t.Errorf("%s = %q", p, b)
		}
	}
	os.WriteFile(filepath.Join(all, "PC1", "Documents", "b.txt"), []byte("from pc2"), 0o644)
	os.WriteFile(filepath.Join(all, "new.txt"), []byte("top from pc2"), 0o644)
	os.Remove(filepath.Join(all, "top.txt"))
	round(t, pc2, syncapp.Synced)
	round(t, pc1, syncapp.Synced)
	if b, _ := os.ReadFile(filepath.Join(docs, "b.txt")); string(b) != "from pc2" {
		t.Errorf("b.txt on pc1 = %q", b)
	}
	files := remoteFiles(t, c, "")
	if _, ok := files["new.txt"]; !ok || len(files) != 3 {
		t.Errorf("server has %v", files)
	}

	// The token isn't left lying around in the synced folder.
	if b, _ := os.ReadFile(filepath.Join(docs, syncclient.MetaDir, "config.json")); strings.Contains(string(b), "rv_") {
		t.Error("the token is in the synced folder")
	}
	if err := pc1.Add(ctx, filepath.Join(docs, "sub"), "x"); err == nil {
		t.Error("overlapping folder accepted")
	}
}

func TestSyncAppProblems(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("sam")
	ctx := context.Background()
	r := startApp(t, e, "sam")
	dir := filepath.Join(t.TempDir(), "Stuff")
	os.MkdirAll(dir, 0o755)
	for i := range 12 {
		os.WriteFile(filepath.Join(dir, string(rune('a'+i))+".txt"), []byte{byte(i)}, 0o644)
	}
	if err := r.Add(ctx, dir, "Stuff"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, r, "synced", func(s syncapp.Status) bool { return s.State == syncapp.Synced })

	// Drive unplugged: nothing is deleted and the folder isn't made anew.
	os.Rename(dir, dir+"-away")
	round(t, r, syncapp.Problem)
	if _, err := os.Stat(dir); err == nil {
		t.Error("the missing folder was created again")
	}
	os.Rename(dir+"-away", dir)
	round(t, r, syncapp.Synced)

	// Most files gone: ask first.
	for i := range 10 {
		os.Remove(filepath.Join(dir, string(rune('a'+i))+".txt"))
	}
	s := round(t, r, syncapp.Problem)
	if md := s.Folders[0].MassDelete; md == nil || md.Gone != 10 || md.Total != 12 {
		t.Errorf("mass delete = %+v", md)
	}
	id := r.Config().Folders[0].RemoteID
	if n := len(remoteFiles(t, c, id)); n != 12 {
		t.Errorf("%d files left on the server before confirming", n)
	}
	r.AllowDelete(dir)
	waitFor(t, r, "synced", func(s syncapp.Status) bool { return s.State == syncapp.Synced })
	if n := len(remoteFiles(t, c, id)); n != 2 {
		t.Errorf("%d files left on the server after confirming", n)
	}

	// Paused: nothing moves until resumed.
	r.SetPaused(true)
	os.WriteFile(filepath.Join(dir, "later.txt"), []byte("x"), 0o644)
	r.SyncNow()
	time.Sleep(100 * time.Millisecond)
	if s := r.Status(); s.State != syncapp.Paused || len(remoteFiles(t, c, id)) != 2 {
		t.Errorf("paused, but %+v", s)
	}
	r.SetPaused(false)
	waitFor(t, r, "synced", func(s syncapp.Status) bool { return s.State == syncapp.Synced && len(remoteFiles(t, c, id)) == 3 })

	// Token revoked: ask to sign in again, keep the folders.
	var list []APIToken
	c.get("/api/tokens").json(t, &list)
	expectStatus(t, c.do("DELETE", "/api/tokens/"+list[0].ID, nil), http.StatusNoContent)
	if s := round(t, r, syncapp.SignedOut); len(s.Folders) != 1 {
		t.Errorf("folders forgotten: %+v", s)
	}
}

// Linking a synced folder to a different server folder must merge, not treat
// everything the new one lacks as deleted.
func TestSyncAppRelinkKeepsFiles(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("sam")
	ctx := context.Background()
	r := startApp(t, e, "sam")
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("precious"), 0o644)
	for _, remote := range []string{"One", "Two", ""} {
		if err := r.Add(ctx, dir, remote); err != nil {
			t.Fatal(err)
		}
		waitFor(t, r, "synced", func(s syncapp.Status) bool { return s.State == syncapp.Synced })
		if _, err := os.Stat(filepath.Join(dir, "keep.txt")); err != nil {
			t.Fatalf("after linking to %q: %v", remote, err)
		}
		if _, ok := remoteFiles(t, c, r.Config().Folders[0].RemoteID)["keep.txt"]; !ok {
			t.Errorf("not uploaded to %q", remote)
		}
		if err := r.Remove(dir); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSyncAppRemembers(t *testing.T) {
	st := appStore(t)
	want := syncapp.Config{Server: "https://x", Username: "sam", Token: "rv_1", Folders: []syncapp.Folder{{Local: "/a", Remote: "b", RemoteID: "c"}}}
	if err := st.Save(want); err != nil {
		t.Fatal(err)
	}
	got, err := st.Load()
	if err != nil || got.Token != "rv_1" || len(got.Folders) != 1 {
		t.Errorf("got %+v, %v", got, err)
	}
	// Settings from another computer: the token can't be read, the rest can.
	st.Unseal = func([]byte) ([]byte, error) { return nil, errors.New("no key") }
	if got, err = st.Load(); err != nil || got.Token != "" || got.Server != "https://x" {
		t.Errorf("got %+v, %v", got, err)
	}
}
