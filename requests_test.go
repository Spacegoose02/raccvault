package main

import (
	"net/http"
	"strings"
	"testing"
)

func createRequest(t *testing.T, c *client, body map[string]any) *Request {
	t.Helper()
	res := c.do("POST", "/api/requests", body)
	expectStatus(t, res, http.StatusCreated)
	var r Request
	res.json(t, &r)
	return &r
}

func TestRequestLinkUpload(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	inbox := c.mkdir("Inbox", "")
	req := createRequest(t, c, map[string]any{"title": "Send me the photos", "message": "Thanks!", "folder_id": inbox.ID})

	guest := e.anon()
	res := guest.get("/r/" + req.Token)
	expectStatus(t, res, http.StatusOK)
	if !strings.Contains(res.str(), "Send me the photos") {
		t.Error("request page missing title")
	}
	f := guest.uploadVia("/r/"+req.Token+"/uploads", "pic.jpg", []byte("jpeg"), "", "Grandma")
	if f.Uploader != "Grandma" {
		t.Errorf("uploader = %q", f.Uploader)
	}
	b := c.browse(inbox.ID)
	if len(b.Files) != 1 || b.Files[0].Name != "pic.jpg" {
		t.Fatalf("inbox = %s", names(b.Files))
	}

	// A guest can never overwrite existing content: same name gets a suffix.
	f2 := guest.uploadVia("/r/"+req.Token+"/uploads", "pic.jpg", []byte("different"), "", "")
	if f2.Name != "pic (2).jpg" || f2.ID == f.ID {
		t.Errorf("collision handling: %+v", f2)
	}
	res = c.get("/api/files/" + f.ID + "/download")
	if string(res.body) != "jpeg" {
		t.Error("guest upload replaced the owner's file")
	}

	var list []Request
	c.get("/api/requests").json(t, &list)
	if len(list) != 1 || list[0].FileCount != 2 {
		t.Errorf("requests = %+v", list)
	}
}

func TestRequestLinkLimits(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	req := createRequest(t, c, map[string]any{"title": "One file", "max_files": 1})
	guest := e.anon()
	guest.uploadVia("/r/"+req.Token+"/uploads", "a.txt", []byte("a"), "", "")
	expectStatus(t, guest.get("/r/"+req.Token), http.StatusGone)
	expectStatus(t, guest.do("POST", "/r/"+req.Token+"/uploads", map[string]any{"name": "b.txt", "size": 1}), http.StatusGone)

	exp := createRequest(t, c, map[string]any{"title": "Expiring", "expires_in_hours": 1})
	e.app.store.db.Exec(`UPDATE requests SET expires_at=? WHERE id=?`, now()-1, exp.ID)
	expectStatus(t, guest.get("/r/"+exp.Token), http.StatusGone)

	// Deleted links stop working.
	open := createRequest(t, c, map[string]any{"title": "Open"})
	expectStatus(t, c.do("DELETE", "/api/requests/"+open.ID, nil), http.StatusNoContent)
	expectStatus(t, guest.get("/r/"+open.Token), http.StatusGone)

	expectStatus(t, c.do("POST", "/api/requests", map[string]any{"title": ""}), http.StatusBadRequest)
}

func TestRequestLinkRaceForLastSlot(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	req := createRequest(t, c, map[string]any{"title": "Last slot", "max_files": 1})
	g1, g2 := e.anon(), e.anon()
	start := func(g *client) string {
		res := g.do("POST", "/r/"+req.Token+"/uploads", map[string]any{"name": "x.txt", "size": 3})
		expectStatus(t, res, http.StatusCreated)
		var up struct{ ID string }
		res.json(t, &up)
		return up.ID
	}
	id1, id2 := start(g1), start(g2)
	res := g1.request("PATCH", "/r/"+req.Token+"/uploads/"+id1, strings.NewReader("one"), map[string]string{"Upload-Offset": "0"})
	expectStatus(t, res, http.StatusCreated)
	res = g2.request("PATCH", "/r/"+req.Token+"/uploads/"+id2, strings.NewReader("two"), map[string]string{"Upload-Offset": "0"})
	expectStatus(t, res, http.StatusGone)
	if len(c.browse("").Files) != 1 {
		t.Error("request link accepted more files than its limit")
	}
}

func TestRequestUploadsAreScopedToTheirLink(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	r1 := createRequest(t, c, map[string]any{"title": "One"})
	r2 := createRequest(t, c, map[string]any{"title": "Two"})
	g := e.anon()
	res := g.do("POST", "/r/"+r1.Token+"/uploads", map[string]any{"name": "x.txt", "size": 1})
	var up struct{ ID string }
	res.json(t, &up)
	expectStatus(t, g.request("PATCH", "/r/"+r2.Token+"/uploads/"+up.ID, strings.NewReader("x"), map[string]string{"Upload-Offset": "0"}), http.StatusNotFound)
	// Nor can a request upload be driven through the owner API by someone else.
	expectStatus(t, e.newUser("bob").request("HEAD", "/api/uploads/"+up.ID, nil, nil), http.StatusNotFound)
}

func TestRequestsBelongToOwner(t *testing.T) {
	e := newTestEnv(t)
	alice, bob := e.newUser("alice"), e.newUser("bob")
	r := createRequest(t, alice, map[string]any{"title": "Alice's"})
	expectStatus(t, bob.do("DELETE", "/api/requests/"+r.ID, nil), http.StatusNotFound)
	var list []Request
	bob.get("/api/requests").json(t, &list)
	if len(list) != 0 {
		t.Error("bob sees alice's request links")
	}
}
