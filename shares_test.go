package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestFileShareLink(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	data := []byte("hello from the vault")
	f := c.upload("hello.txt", data, "")
	sh := c.share("files", f.ID, nil)

	guest := e.anon()
	res := guest.get("/s/" + sh.Token)
	expectStatus(t, res, http.StatusOK)
	if !strings.Contains(res.str(), "hello.txt") {
		t.Error("share page doesn't name the file")
	}
	res = guest.get("/s/" + sh.Token + "/download")
	expectStatus(t, res, http.StatusOK)
	if string(res.body) != string(data) {
		t.Errorf("download = %q", res.body)
	}
	expectStatus(t, guest.get("/s/"+sh.Token+"/preview"), http.StatusOK)

	// A file share can't be used to fetch some other file by id.
	other := c.upload("other.txt", []byte("other"), "")
	expectStatus(t, guest.get("/s/"+sh.Token+"/f/"+other.ID), http.StatusNotFound)

	// Shares show up on the file in the listing.
	if b := c.browse(""); len(b.Files[0].Shares) != 1 && len(b.Files[1].Shares) != 1 {
		t.Error("share not attached to file listing")
	}

	expectStatus(t, c.do("DELETE", "/api/shares/"+sh.ID, nil), http.StatusNoContent)
	expectStatus(t, guest.get("/s/"+sh.Token), http.StatusGone)
	expectStatus(t, guest.get("/s/"+sh.Token+"/download"), http.StatusGone)
	expectStatus(t, guest.get("/s/nonexistent-token"), http.StatusGone)
}

func TestSharePassword(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	f := c.upload("tax.pdf", []byte("%PDF"), "")
	sh := c.share("files", f.ID, map[string]any{"password": "hunter22"})
	if !sh.HasPassword {
		t.Fatal("share should report a password")
	}

	guest := e.anon()
	res := guest.get("/s/" + sh.Token + "/download")
	expectStatus(t, res, http.StatusSeeOther) // locked: back to the page
	res = guest.request("POST", "/s/"+sh.Token, strings.NewReader(url.Values{"password": {"wrong"}}.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	expectStatus(t, res, http.StatusUnauthorized)
	res = guest.request("POST", "/s/"+sh.Token, strings.NewReader(url.Values{"password": {"hunter22"}}.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	expectStatus(t, res, http.StatusSeeOther)
	expectStatus(t, guest.get("/s/"+sh.Token+"/download"), http.StatusOK)

	// The unlock cookie is bound to this share; a forged one doesn't work.
	forger := e.anon()
	u, _ := url.Parse(e.srv.URL + "/s/" + sh.Token)
	forger.hc.Jar.SetCookies(u, []*http.Cookie{{Name: "rv_unlock_" + sh.ID, Value: strings.Repeat("0", 64), Path: "/s/" + sh.Token}})
	expectStatus(t, forger.get("/s/"+sh.Token+"/download"), http.StatusSeeOther)
}

func TestShareDownloadLimit(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	f := c.upload("once.txt", []byte("burn after reading"), "")
	sh := c.share("files", f.ID, map[string]any{"max_downloads": 2})
	guest := e.anon()

	// Previews would bypass the limit, so they're off for limited links.
	expectStatus(t, guest.get("/s/"+sh.Token+"/preview"), http.StatusSeeOther)

	expectStatus(t, guest.get("/s/"+sh.Token+"/download"), http.StatusOK)
	// A resumed (ranged) request doesn't burn another download.
	expectStatus(t, guest.request("GET", "/s/"+sh.Token+"/download", nil, map[string]string{"Range": "bytes=5-"}), http.StatusPartialContent)
	expectStatus(t, guest.get("/s/"+sh.Token+"/download"), http.StatusOK)
	expectStatus(t, guest.get("/s/"+sh.Token+"/download"), http.StatusGone)
	expectStatus(t, guest.get("/s/"+sh.Token), http.StatusGone)
}

func TestShareExpiry(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	f := c.upload("soon.txt", []byte("x"), "")
	sh := c.share("files", f.ID, map[string]any{"expires_in_hours": 1})
	expectStatus(t, e.anon().get("/s/"+sh.Token), http.StatusOK)
	e.app.store.db.Exec(`UPDATE shares SET expires_at=? WHERE id=?`, now()-1, sh.ID)
	expectStatus(t, e.anon().get("/s/"+sh.Token+"/download"), http.StatusGone)

	expectStatus(t, c.do("POST", "/api/files/"+f.ID+"/shares", map[string]any{"expires_in_hours": -3}), http.StatusBadRequest)
	expectStatus(t, c.do("POST", "/api/files/"+f.ID+"/shares", map[string]any{"max_downloads": -1}), http.StatusBadRequest)
}

func TestShareOfTrashedFile(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	f := c.upload("gone.txt", []byte("x"), "")
	sh := c.share("files", f.ID, nil)
	expectStatus(t, c.do("DELETE", "/api/files/"+f.ID, nil), http.StatusNoContent)
	expectStatus(t, e.anon().get("/s/"+sh.Token+"/download"), http.StatusGone)
	// Restoring from the trash brings the link back.
	expectStatus(t, c.do("POST", "/api/trash/restore", map[string]any{"files": []string{f.ID}}), http.StatusNoContent)
	expectStatus(t, e.anon().get("/s/"+sh.Token+"/download"), http.StatusOK)
}

func TestFolderShare(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	top := c.mkdir("Album", "")
	sub := c.mkdir("Raw", top.ID)
	a := c.upload("a.jpg", []byte("AAA"), top.ID)
	b := c.upload("b.jpg", []byte("BBB"), sub.ID)
	outside := c.upload("private.txt", []byte("no"), "")
	sh := c.share("folders", top.ID, nil)

	guest := e.anon()
	res := guest.get("/s/" + sh.Token)
	expectStatus(t, res, http.StatusOK)
	if !strings.Contains(res.str(), "a.jpg") || !strings.Contains(res.str(), "b.jpg") {
		t.Error("folder page doesn't list nested files")
	}
	if res := guest.get("/s/" + sh.Token + "/f/" + b.ID); string(res.body) != "BBB" {
		t.Errorf("nested file download = %q", res.body)
	}
	expectStatus(t, guest.get("/s/"+sh.Token+"/f/"+a.ID), http.StatusOK)
	// Files outside the shared tree are unreachable through the link.
	expectStatus(t, guest.get("/s/"+sh.Token+"/f/"+outside.ID), http.StatusNotFound)

	res = guest.get("/s/" + sh.Token + "/zip")
	expectStatus(t, res, http.StatusOK)
	z := readZip(t, res.body)
	if z["Album/a.jpg"] != "AAA" || z["Album/Raw/b.jpg"] != "BBB" || len(z) != 2 {
		t.Errorf("zip = %v", z)
	}

	// Trashing a subfolder hides it from the link.
	expectStatus(t, c.do("DELETE", "/api/folders/"+sub.ID, nil), http.StatusNoContent)
	expectStatus(t, guest.get("/s/"+sh.Token+"/f/"+b.ID), http.StatusNotFound)
	// Trashing the shared folder kills the link.
	expectStatus(t, c.do("DELETE", "/api/folders/"+top.ID, nil), http.StatusNoContent)
	expectStatus(t, guest.get("/s/"+sh.Token), http.StatusGone)
}

func TestSharesBelongToOwner(t *testing.T) {
	e := newTestEnv(t)
	alice, bob := e.newUser("alice"), e.newUser("bob")
	f := alice.upload("a.txt", []byte("a"), "")
	d := alice.mkdir("A", "")
	expectStatus(t, bob.do("POST", "/api/files/"+f.ID+"/shares", map[string]any{}), http.StatusNotFound)
	expectStatus(t, bob.do("POST", "/api/folders/"+d.ID+"/shares", map[string]any{}), http.StatusNotFound)
	sh := alice.share("files", f.ID, nil)
	expectStatus(t, bob.do("DELETE", "/api/shares/"+sh.ID, nil), http.StatusNotFound)
	expectStatus(t, e.anon().get("/s/"+sh.Token), http.StatusOK)
}

func TestShareTokensAreUnguessable(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	f := c.upload("x.txt", []byte("x"), "")
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		sh := c.share("files", f.ID, nil)
		if len(sh.Token) < 20 || seen[sh.Token] {
			t.Fatalf("weak or repeated token %q", sh.Token)
		}
		seen[sh.Token] = true
	}
}
