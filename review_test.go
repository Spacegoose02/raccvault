package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"git.sgiu.net/underwood02/raccvault/internal/syncclient"
)

// Regression tests for the bugs found in the December 2026 code review.

// listing describes a folder as "name vN", folders with a slash.
func (c *client) listing(folder string) string {
	c.env.t.Helper()
	b := c.browse(folder)
	out := []string{}
	for _, d := range b.Folders {
		out = append(out, d.Name+"/")
	}
	for _, f := range b.Files {
		out = append(out, fmt.Sprintf("%s v%d", f.Name, f.Version))
	}
	return strings.Join(out, ", ")
}

func (e *testEnv) user(name string) *User {
	e.t.Helper()
	u, err := e.app.store.getUserByName(name)
	if err != nil || u == nil {
		e.t.Fatalf("user %s: %v, %v", name, u, err)
	}
	return u
}

func (e *testEnv) setQuota(name string, mb int64) *User {
	e.t.Helper()
	u := e.user(name)
	if err := e.app.store.updateUser(u.ID, userUpdate{QuotaMB: &mb}); err != nil {
		e.t.Fatal(err)
	}
	return u
}

func (e *testEnv) dav(method, path string, body io.Reader, user, pass string) *http.Response {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+path, body)
	req.SetBasicAuth(user, pass)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	res.Body.Close()
	return res
}

func multipartFile(name, content string) string {
	return "--X\r\nContent-Disposition: form-data; name=\"file\"; filename=\"" + name + "\"\r\n\r\n" + content + "\r\n"
}

func TestFailedMultiUploadKeepsExistingFile(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	f := c.upload("report.txt", []byte("original"), "")
	c.upload("report.txt", []byte("second"), "")
	hdr := map[string]string{"Content-Type": "multipart/form-data; boundary=X"}

	// The second file is cut off, so the whole request fails.
	body := multipartFile("report.txt", "third") + strings.TrimSuffix(multipartFile("b.txt", "partial"), "\r\n")
	if res := c.request("POST", "/api/files", strings.NewReader(body), hdr); res.StatusCode < 400 {
		t.Fatalf("cut-off upload: status %d", res.StatusCode)
	}
	if got := c.listing(""); got != "report.txt v2" {
		t.Fatalf("after failed upload: %s", got)
	}
	if got := c.get("/api/files/" + f.ID + "/download").str(); got != "second" {
		t.Fatalf("content = %q", got)
	}

	body = multipartFile("report.txt", "third") + multipartFile("b.txt", "whole") + "--X--\r\n"
	expectStatus(t, c.request("POST", "/api/files", strings.NewReader(body), hdr), http.StatusCreated)
	if got := c.listing(""); got != "b.txt v1, report.txt v3" {
		t.Fatalf("after good upload: %s", got)
	}
}

func TestSyncLeavesUnreadableFilesAlone(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can read everything")
	}
	e := newTestEnv(t)
	c := e.adminClient()
	eng := e.syncer(t, c, "R")
	writeLocal(t, eng, "locked.docx", "v1")
	writeLocal(t, eng, "private/a.txt", "a")
	runSync(t, eng)
	id := c.browse(c.browse("").Folders[0].ID).Files[0].ID

	locked, private := filepath.Join(eng.Local, "locked.docx"), filepath.Join(eng.Local, "private")
	writeLocal(t, eng, "locked.docx", "v2, longer")
	os.Chmod(locked, 0)
	os.Chmod(private, 0)
	t.Cleanup(func() { os.Chmod(private, 0o755) })
	res := runSync(t, eng)
	if res.DeletedRemote != 0 || res.Skipped != 2 || !strings.Contains(res.String(), "2 skipped") {
		t.Fatalf("sync with unreadable items: %s (%+v)", res, res)
	}

	os.Chmod(locked, 0o644)
	os.Chmod(private, 0o755)
	runSync(t, eng)
	f, err := e.app.store.getFile(id)
	if err != nil || f == nil || f.DeletedAt != nil || f.Version != 2 {
		t.Fatalf("the file should be the same one with a new version: %+v, %v", f, err)
	}
	if readLocal(eng, "private/a.txt") != "a" {
		t.Fatal("private/a.txt vanished")
	}
}

func TestSyncDeletesFolders(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	eng := e.syncer(t, c, "R")
	exists := func(rel string) bool { return fileExists(filepath.Join(eng.Local, rel)) }
	for _, p := range []string{"keep.txt", "here/deep/x.txt", "there/y.txt", "mixed/z.txt"} {
		writeLocal(t, eng, p, p)
	}
	os.MkdirAll(filepath.Join(eng.Local, "empty"), 0o755)
	runSync(t, eng)
	root := c.browse("").Folders[0].ID
	if got := c.listing(root); got != "empty/, here/, mixed/, there/, keep.txt v1" {
		t.Fatalf("first sync: %s", got)
	}
	ids := map[string]string{}
	for _, d := range c.browse(root).Folders {
		ids[d.Name] = d.ID
	}

	// Deleted on the computer: gone from the server, and stays gone here.
	os.RemoveAll(filepath.Join(eng.Local, "here"))
	runSync(t, eng)
	runSync(t, eng)
	if got := c.listing(root); got != "empty/, mixed/, there/, keep.txt v1" || exists("here") {
		t.Fatalf("after deleting here: %s, back=%v", got, exists("here"))
	}

	// Deleted on the server: gone from the computer.
	expectStatus(t, c.do("DELETE", "/api/folders/"+ids["there"], nil), http.StatusNoContent)
	runSync(t, eng)
	runSync(t, eng)
	if got := c.listing(root); got != "empty/, mixed/, keep.txt v1" || exists("there") {
		t.Fatalf("after deleting there: %s, still here=%v", got, exists("there"))
	}

	// A folder that got new files on the server meanwhile isn't deleted.
	os.RemoveAll(filepath.Join(eng.Local, "mixed"))
	c.upload("new.txt", []byte("new"), ids["mixed"])
	runSync(t, eng)
	runSync(t, eng)
	if readLocal(eng, "mixed/new.txt") != "new" || c.listing(ids["mixed"]) != "new.txt v1" {
		t.Fatalf("mixed: local %q, server %s", readLocal(eng, "mixed/new.txt"), c.listing(ids["mixed"]))
	}

	// New empty folders still appear on both sides.
	os.MkdirAll(filepath.Join(eng.Local, "newhere"), 0o755)
	c.mkdir("newthere", root)
	runSync(t, eng)
	if got := c.listing(root); got != "empty/, mixed/, newhere/, newthere/, keep.txt v1" || !exists("newthere") {
		t.Fatalf("new folders: %s", got)
	}
}

func TestSyncUpgradeFromStateWithoutFolders(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	eng := e.syncer(t, c, "R")
	writeLocal(t, eng, "sub/a.txt", "a")
	runSync(t, eng)
	p := filepath.Join(eng.Local, syncclient.MetaDir, "state.json")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]json.RawMessage
	json.Unmarshal(b, &st)
	if _, ok := st["dirs"]; !ok {
		t.Fatalf("state has no dirs: %s", b)
	}
	delete(st, "dirs")
	b, _ = json.Marshal(st)
	os.WriteFile(p, b, 0o600)
	runSync(t, eng)
	os.RemoveAll(filepath.Join(eng.Local, "sub"))
	runSync(t, eng)
	if got := c.listing(c.browse("").Folders[0].ID); got != "" {
		t.Fatalf("server still has %s", got)
	}
}

func TestDavInterruptedUploadKeepsOldVersion(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	f := c.upload("big.bin", bytes.Repeat([]byte("a"), 100000), "")
	put := func(name string) {
		req, _ := http.NewRequest("PUT", "http://x/", nil)
		req.SetBasicAuth(testAdmin, testAdminPass)
		conn, err := net.Dial("tcp", strings.TrimPrefix(e.srv.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "PUT /dav/%s HTTP/1.1\r\nHost: x\r\nAuthorization: %s\r\nContent-Length: 100000\r\n\r\n", name, req.Header.Get("Authorization"))
		conn.Write(bytes.Repeat([]byte("b"), 5000))
		conn.(*net.TCPConn).CloseWrite() // the connection drops half way
		io.Copy(io.Discard, conn)        // until the server is done with it
		conn.Close()
	}
	put("big.bin")
	put("new.bin")
	if got := c.listing(""); got != "big.bin v1" {
		t.Fatalf("after dropped uploads: %s", got)
	}
	if n := len(c.get("/api/files/" + f.ID + "/download").body); n != 100000 {
		t.Fatalf("file is now %d bytes", n)
	}
	if left, _ := os.ReadDir(filepath.Join(e.dir, "tmp")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestQuotaForUploadsOfUnknownLength(t *testing.T) {
	e := newTestEnv(t)
	bob := e.newUser("bob")
	u := e.setQuota("bob", 1)
	stream := func(prefix, suffix string) io.Reader { // no Content-Length, so sent in chunks
		return struct{ io.Reader }{io.MultiReader(strings.NewReader(prefix), bytes.NewReader(make([]byte, 3<<20)), strings.NewReader(suffix))}
	}
	if res := e.dav("PUT", "/dav/x.bin", stream("", ""), "bob", "bob-password"); res.StatusCode != http.StatusInsufficientStorage {
		t.Errorf("WebDAV over quota: status %d", res.StatusCode)
	}
	head, tail, _ := strings.Cut(multipartFile("y.bin", "@"), "@")
	res := bob.request("POST", "/api/files", stream(head, tail+"--X--\r\n"), map[string]string{"Content-Type": "multipart/form-data; boundary=X"})
	if res.StatusCode < 400 {
		t.Errorf("multipart over quota: status %d", res.StatusCode)
	}
	if used, _ := e.app.store.usedBytes(u.ID); used != 0 {
		t.Errorf("%d bytes stored past the quota", used)
	}
	if res := e.dav("PUT", "/dav/ok.txt", strings.NewReader("fits"), "bob", "bob-password"); res.StatusCode != http.StatusCreated {
		t.Errorf("small WebDAV upload: status %d", res.StatusCode)
	}
}

func TestBackupMatchesItsDatabase(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	old := c.upload("old.txt", []byte("old"), "")
	c.upload("other.txt", []byte("other"), "")
	dir, once := t.TempDir(), false
	busy := func(done, total int) { // people keep working while the backup runs
		if once {
			return
		}
		once = true
		c.upload("during.txt", []byte("uploaded during the backup"), "")
		c.do("DELETE", "/api/files/"+old.ID, nil)
		expectStatus(t, c.do("POST", "/api/trash/purge", map[string]any{"all": true}), http.StatusNoContent)
	}
	res, err := e.app.backupToDir(context.Background(), dir, 3, busy)
	if err != nil || len(res.Problems) > 0 || !once {
		t.Fatalf("backup: %+v, %v", res, err)
	}
	if _, err := os.Stat(e.app.blobPath(sha([]byte("old")))); err == nil {
		t.Error("the purged file wasn't removed after the backup")
	}
	out := filepath.Join(t.TempDir(), "data")
	os.MkdirAll(out, 0o755)
	if err := restoreBackup(dir, res.Snapshot, out, false, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	st, err := openStore(filepath.Join(out, "raccvault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	blobs, _, err := st.referencedBlobs()
	if err != nil || len(blobs) != 2 {
		t.Fatalf("restored blobs: %v, %v", blobs, err)
	}
	for _, b := range blobs {
		if !fileExists(filepath.Join(out, "blobs", b.SHA[:2], b.SHA)) {
			t.Errorf("restored database needs %s, which isn't in the backup", b.SHA[:8])
		}
	}
}

func TestReadOnlyTokenHasNoAdminAccess(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	theirs := e.newUser("bob").upload("private.txt", []byte("bob's secret"), "")
	mine := c.upload("mine.txt", []byte("mine"), "")
	token := func(readOnly bool) *client {
		var tk APIToken
		c.do("POST", "/api/tokens", map[string]any{"name": "t", "read_only": readOnly}).json(t, &tk)
		a := e.anon()
		a.bearer = tk.Token
		return a
	}
	ro, full := token(true), token(false)
	for _, p := range []string{"/api/admin/backup/download", "/api/admin/users", "/api/admin/settings"} {
		expectStatus(t, ro.get(p), http.StatusForbidden)
		expectStatus(t, full.get(p), http.StatusOK)
	}
	expectStatus(t, ro.get("/api/files/"+theirs.ID+"/download"), http.StatusNotFound)
	expectStatus(t, ro.get("/api/files/"+mine.ID+"/download"), http.StatusOK)
	expectStatus(t, full.get("/api/files/"+theirs.ID+"/download"), http.StatusOK)
	expectStatus(t, c.get("/api/admin/users"), http.StatusOK)
}

func TestOIDCDoesNotTakeOverAccounts(t *testing.T) {
	e := newTestEnv(t)
	email := "admin@example.com"
	if err := e.app.store.updateUser(1, userUpdate{Email: &email}); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]oidcIdentity{
		"username":                       {Username: "admin"},
		"unverified email":               {Username: "x", Email: email},
		"username, other verified email": {Username: "Admin", Email: "stranger@example.com", EmailVerified: true},
	} {
		id.Provider, id.Subject = "google", name
		for _, create := range []bool{false, true} {
			if u, err := e.app.store.resolveOIDCUser(id, create, false); u != nil || !errors.Is(err, errNotLinked) {
				t.Errorf("%s (create=%v): got %+v, %v", name, create, u, err)
			}
		}
	}
	// An address the provider has verified is proof enough...
	u, err := e.app.store.resolveOIDCUser(oidcIdentity{Provider: "google", Subject: "real", Email: "Admin@Example.com", EmailVerified: true}, false, false)
	if err != nil || u == nil || u.ID != 1 {
		t.Fatalf("verified email: %+v, %v", u, err)
	}
	// ...and once linked, the account is found by subject alone.
	if u, err = e.app.store.resolveOIDCUser(oidcIdentity{Provider: "google", Subject: "real"}, false, false); err != nil || u.ID != 1 {
		t.Fatalf("linked: %+v, %v", u, err)
	}
	// With matching turned on, the username is enough.
	if u, err = e.app.store.resolveOIDCUser(oidcIdentity{Provider: "tiny", Subject: "s", Username: "admin"}, false, true); err != nil || u.ID != 1 {
		t.Fatalf("match_accounts: %+v, %v", u, err)
	}
	if _, err = e.app.store.resolveOIDCUser(oidcIdentity{Provider: "google", Subject: "n", Username: "nobody"}, false, false); !errors.Is(err, errNoAccount) {
		t.Fatalf("no account: %v", err)
	}
	if u, err = e.app.store.resolveOIDCUser(oidcIdentity{Provider: "google", Subject: "n", Username: "nobody"}, true, false); err != nil || u.Username != "nobody" {
		t.Fatalf("auto create: %+v, %v", u, err)
	}
}

func TestShareLimitCannotBeBypassed(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	f := c.upload("s.txt", []byte("0123456789"), "")
	url := func() string {
		return "/s/" + c.share("files", f.ID, map[string]any{"max_downloads": 1}).Token + "/download"
	}
	ranged := func(c *client, u, rng string) *resp {
		return c.request("GET", u, nil, map[string]string{"Range": rng})
	}

	u := url()
	for range 3 { // link checkers don't use it up
		expectStatus(t, e.anon().request("HEAD", u, nil, nil), http.StatusOK)
	}
	expectStatus(t, ranged(e.anon(), u, "bytes=1-"), http.StatusPartialContent)
	for _, rng := range []string{"bytes=1-", "bytes=-10", "bytes=0-"} {
		expectStatus(t, ranged(e.anon(), u, rng), http.StatusGone)
	}

	// An interrupted download can carry on, but only for whoever started it.
	u = url()
	a := e.anon()
	expectStatus(t, a.get(u), http.StatusOK)
	res := ranged(a, u, "bytes=5-")
	expectStatus(t, res, http.StatusPartialContent)
	if res.str() != "56789" {
		t.Fatalf("resumed part = %q", res.str())
	}
	expectStatus(t, a.get(u), http.StatusGone)
	expectStatus(t, ranged(e.anon(), u, "bytes=5-"), http.StatusGone)
	// The marker belongs to one link and can't be made up.
	cookie := e.anon().get(url()).Cookies()[0]
	expectStatus(t, e.anon().request("GET", u, nil, map[string]string{"Range": "bytes=5-", "Cookie": cookie.Name + "=" + cookie.Value}), http.StatusGone)

	d := c.mkdir("d", "")
	c.upload("z.txt", []byte("z"), d.ID)
	zip := "/s/" + c.share("folders", d.ID, map[string]any{"max_downloads": 1}).Token + "/zip"
	expectStatus(t, e.anon().request("HEAD", zip, nil, nil), http.StatusOK)
	expectStatus(t, ranged(e.anon(), zip, "bytes=1-"), http.StatusOK)
	expectStatus(t, ranged(e.anon(), zip, "bytes=1-"), http.StatusGone)
}

func TestPasswordChange(t *testing.T) {
	e := newTestEnv(t)
	bob, other := e.newUser("bob"), e.login("bob", "bob-password")
	change := func(c *client, cur, next string) *resp {
		return c.do("POST", "/api/me/password", map[string]string{"current": cur, "new": next})
	}
	expectStatus(t, change(bob, "wrong", "a-new-password"), http.StatusForbidden)
	expectStatus(t, change(bob, "bob-password", "short"), http.StatusBadRequest)
	expectStatus(t, change(e.anon(), "bob-password", "a-new-password"), http.StatusUnauthorized)
	if res := e.dav("PROPFIND", "/dav/", nil, "bob", "bob-password"); res.StatusCode != http.StatusMultiStatus {
		t.Fatalf("WebDAV before: %d", res.StatusCode)
	}
	expectStatus(t, change(bob, "bob-password", "a-new-password"), http.StatusNoContent)
	expectStatus(t, bob.get("/api/me"), http.StatusOK)
	expectStatus(t, other.get("/api/me"), http.StatusUnauthorized)
	if res := e.dav("PROPFIND", "/dav/", nil, "bob", "bob-password"); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("WebDAV still takes the old password: %d", res.StatusCode)
	}

	var tk APIToken
	bob.do("POST", "/api/tokens", map[string]any{"name": "t"}).json(t, &tk)
	script := e.anon()
	script.bearer = tk.Token
	expectStatus(t, change(script, "a-new-password", "yet-another-one"), http.StatusForbidden)

	// A reset by an admin signs the user out everywhere, but not the admin.
	ad := e.adminClient()
	expectStatus(t, ad.do("PATCH", fmt.Sprintf("/api/admin/users/%d", e.user("bob").ID), map[string]any{"password": "reset-by-admin"}), http.StatusNoContent)
	expectStatus(t, bob.get("/api/me"), http.StatusUnauthorized)
	expectStatus(t, ad.get("/api/me"), http.StatusOK)
	e.login("bob", "reset-by-admin")
}

func TestAdminPasswordFromEnvIsAppliedOnce(t *testing.T) {
	e := newTestEnv(t)
	expectStatus(t, e.adminClient().do("POST", "/api/me/password",
		map[string]string{"current": testAdminPass, "new": "changed-in-the-app"}), http.StatusNoContent)
	check := func(pass string) {
		t.Helper()
		if u, err := e.app.store.checkPassword(testAdmin, pass); err != nil || u == nil {
			t.Fatalf("password %q doesn't work: %v", pass, err)
		}
	}
	for _, step := range []struct{ env, want string }{
		{testAdminPass, "changed-in-the-app"}, // restart, same compose file
		{"", "changed-in-the-app"},
		{"forgot-so-reset", "forgot-so-reset"},
	} {
		if err := e.app.store.ensureAdmin(testAdmin, step.env); err != nil {
			t.Fatal(err)
		}
		check(step.want)
	}
}

func TestRequestLinkTakesManyFiles(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	var q Request
	c.do("POST", "/api/requests", map[string]any{"title": "photos"}).json(t, &q)
	a := e.anon()
	start := func(i int) *resp {
		return a.do("POST", "/r/"+q.Token+"/uploads", map[string]any{"name": fmt.Sprint(i), "size": 1})
	}
	for i := range 40 {
		expectStatus(t, start(i), http.StatusCreated)
	}
	e.app.uploads = newRateLimiter(1, time.Minute)
	start(100)
	res := start(101)
	expectStatus(t, res, http.StatusTooManyRequests)
	if res.Header.Get("Retry-After") == "" {
		t.Error("no Retry-After, so the page can't tell when to go on")
	}
}

func TestForwardedIP(t *testing.T) {
	proxies, err := parseCIDRs("172.18.0.0/16, 10.0.0.5")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ peer, xff, want string }{
		{"203.0.113.9", "1.2.3.4", ""}, // not our proxy: ignore what it says
		{"172.18.0.2", "", ""},
		{"172.18.0.2", "1.2.3.4", "1.2.3.4"},
		{"172.18.0.2", "6.6.6.6, 1.2.3.4", "1.2.3.4"}, // made up by the visitor
		{"172.18.0.2", "1.2.3.4, 10.0.0.5", "1.2.3.4"},
		{"172.18.0.2", "1.2.3.4:5678", "1.2.3.4"},
		{"172.18.0.2", "nonsense, 10.0.0.5", "10.0.0.5"},
		{"172.18.0.2", "2001:db8::1", "2001:db8::1"},
	} {
		if got := forwardedIP(c.peer, []string{c.xff}, proxies); got != c.want {
			t.Errorf("forwardedIP(%s, %q) = %q, want %q", c.peer, c.xff, got, c.want)
		}
	}
}

func TestLimitsGoByVisitorBehindProxy(t *testing.T) {
	e := newTestEnv(t)
	try := func(ip string) int {
		return e.anon().request("POST", "/api/login", strings.NewReader(`{"username":"x","password":"y"}`),
			map[string]string{"X-Forwarded-For": ip, "Content-Type": "application/json"}).StatusCode
	}
	var got struct {
		UnknownProxy bool `json:"unknown_proxy"`
	}
	c := e.adminClient()
	settings := func() {
		c.request("GET", "/api/admin/settings", nil, map[string]string{"X-Forwarded-For": "1.1.1.1"}).json(t, &got)
	}
	settings()
	if !got.UnknownProxy {
		t.Error("the settings page doesn't hint at the unlisted proxy")
	}

	s := e.app.settings()
	s.TrustedProxies = "127.0.0.1"
	if err := e.app.applySettings(s); err != nil {
		t.Fatal(err)
	}
	if settings(); got.UnknownProxy {
		t.Error("hint still there after listing the proxy")
	}
	for range 11 {
		try("1.1.1.1")
	}
	if a, b := try("1.1.1.1"), try("2.2.2.2"); a != http.StatusTooManyRequests || b != http.StatusUnauthorized {
		t.Fatalf("busy visitor %d (want 429), other visitor %d (want 401)", a, b)
	}
	// Listing a proxy for addresses must not let it sign people in.
	res := e.anon().request("GET", "/api/me", nil, map[string]string{"Remote-User": "admin"})
	expectStatus(t, res, http.StatusUnauthorized)

	s.TrustedProxies = "not-an-ip"
	if err := s.validate(e.app.settings()); err == nil {
		t.Error("nonsense proxy address accepted")
	}
}

func TestBackupFailureEmail(t *testing.T) {
	e := newTestEnv(t)
	smtp := e.withMail(t)
	email := "admin@example.com"
	e.app.store.updateUser(1, userUpdate{Email: &email})
	e.app.alertIntegrity("Backup failed", []string{"S3: HTTP 403"})
	e.app.flushAlerts()
	msgs := smtp.sent()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Data, "Backup failed") || !strings.Contains(msgs[0].Data, "HTTP 403") {
		t.Fatalf("mail: %+v", msgs)
	}
	if strings.Contains(strings.ToLower(msgs[0].Data), "malware") {
		t.Fatalf("a failed backup is reported as malware: %s", msgs[0].Data)
	}
}

func TestFailedJobIsRetriedHourly(t *testing.T) {
	e := newTestEnv(t)
	s := e.app.settings()
	s.Backup.Dir, s.Backup.IntervalHours, s.Backup.CheckDays = "/nowhere", 24, 0
	if err := e.app.applySettings(s); err != nil {
		t.Fatal(err)
	}
	if first, second := e.app.dueJob(), e.app.dueJob(); first != "backup" || second != "" {
		t.Fatalf("due: %q then %q, want backup then nothing", first, second)
	}
	e.app.maint.tried["backup"] -= 3601
	if got := e.app.dueJob(); got != "backup" {
		t.Fatalf("an hour later: %q", got)
	}
}

func TestNoTwoItemsWithTheSameName(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	c.upload("a.txt", []byte("a"), "")
	b := c.upload("b.txt", []byte("b"), "")
	d := c.mkdir("D", "")
	inD := c.upload("a.txt", []byte("in D"), d.ID)
	other := c.mkdir("E", "")

	expectStatus(t, c.do("PATCH", "/api/files/"+b.ID, map[string]any{"name": "a.txt"}), http.StatusConflict)
	expectStatus(t, c.do("PATCH", "/api/files/"+inD.ID, map[string]any{"folder_id": ""}), http.StatusConflict)
	expectStatus(t, c.do("POST", "/api/folders", map[string]any{"name": "D"}), http.StatusConflict)
	expectStatus(t, c.do("PATCH", "/api/folders/"+other.ID, map[string]any{"name": "D"}), http.StatusConflict)
	expectStatus(t, c.do("PATCH", "/api/files/"+b.ID, map[string]any{"name": "B.txt"}), http.StatusNoContent) // own name, other case

	// Restoring from the trash next to a new item keeps both.
	expectStatus(t, c.do("DELETE", "/api/files/"+b.ID, nil), http.StatusNoContent)
	c.upload("B.txt", []byte("newer"), "")
	expectStatus(t, c.do("POST", "/api/trash/restore", map[string]any{"files": []string{b.ID}}), http.StatusNoContent)
	seen := map[string]bool{}
	files := c.browse("").Files
	for _, f := range files {
		if seen[f.Name] {
			t.Errorf("two files named %s", f.Name)
		}
		seen[f.Name] = true
	}
	if len(files) != 3 {
		t.Errorf("files: %s", c.listing(""))
	}
}

func TestPastesInTheSameMinuteStaySeparate(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	for _, s := range []string{"first", "second"} {
		expectStatus(t, c.do("POST", "/api/pastes", map[string]any{"text": s}), http.StatusCreated)
	}
	if files := c.browse(c.browse("").Folders[0].ID).Files; len(files) != 2 {
		t.Fatalf("%d files, want 2", len(files))
	}
}
