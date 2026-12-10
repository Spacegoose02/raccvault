package main

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
)

func (e *testEnv) davClient(user, secret string) func(method, path, body string, hdr ...string) *resp {
	c := e.anon()
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+secret))
	return func(method, path, body string, hdr ...string) *resp {
		h := map[string]string{"Authorization": auth, "X-Requested-With": ""}
		for i := 0; i+1 < len(hdr); i += 2 {
			h[hdr[i]] = hdr[i+1]
		}
		return c.request(method, path, strings.NewReader(body), h)
	}
}

func newToken(t *testing.T, c *client, readOnly bool) string {
	var tok APIToken
	c.do("POST", "/api/tokens", map[string]any{"name": "dav", "read_only": readOnly}).json(t, &tok)
	return tok.Token
}

func TestWebDAV(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("dave")
	docs := c.mkdir("Docs", "")
	c.upload("hello.txt", []byte("hello from the web app"), docs.ID)
	dav := e.davClient("dave", newToken(t, c, false))

	// Listing.
	r := dav("PROPFIND", "/dav/", "", "Depth", "1")
	expectStatus(t, r, http.StatusMultiStatus)
	if !strings.Contains(r.str(), "/dav/Docs/") {
		t.Fatalf("root listing:\n%s", r.str())
	}
	r = dav("PROPFIND", "/dav/Docs/", "", "Depth", "1")
	if !strings.Contains(r.str(), "hello.txt") || !strings.Contains(r.str(), "<D:getcontentlength>22</D:getcontentlength>") {
		t.Fatalf("Docs listing:\n%s", r.str())
	}
	// Read, including ranges.
	r = dav("GET", "/dav/Docs/hello.txt", "")
	if r.str() != "hello from the web app" {
		t.Fatalf("GET = %q", r.str())
	}
	r = dav("GET", "/dav/Docs/hello.txt", "", "Range", "bytes=0-4")
	expectStatus(t, r, http.StatusPartialContent)

	// Write: new folder, new file, overwrite (becomes a version), move, copy, delete.
	expectStatus(t, dav("MKCOL", "/dav/Docs/Scans", ""), http.StatusCreated)
	expectStatus(t, dav("PUT", "/dav/Docs/Scans/receipt.txt", "receipt v1"), http.StatusCreated)
	r = dav("PUT", "/dav/Docs/Scans/receipt.txt", "receipt v2")
	if r.StatusCode != http.StatusCreated && r.StatusCode != http.StatusNoContent {
		t.Fatalf("overwrite: %d", r.StatusCode)
	}
	if got := dav("GET", "/dav/Docs/Scans/receipt.txt", "").str(); got != "receipt v2" {
		t.Fatalf("after overwrite: %q", got)
	}
	var files []*File
	for _, d := range c.browse(docs.ID).Folders {
		if d.Name == "Scans" {
			files = c.browse(d.ID).Files
		}
	}
	if len(files) != 1 || files[0].Version != 2 {
		t.Fatalf("web app view: %+v", files)
	}
	expectStatus(t, dav("MOVE", "/dav/Docs/Scans/receipt.txt", "", "Destination", e.srv.URL+"/dav/receipt-2026.txt"), http.StatusCreated)
	expectStatus(t, dav("GET", "/dav/Docs/Scans/receipt.txt", ""), http.StatusNotFound)
	if dav("GET", "/dav/receipt-2026.txt", "").str() != "receipt v2" {
		t.Fatal("move lost the file")
	}
	expectStatus(t, dav("COPY", "/dav/Docs/", "", "Destination", e.srv.URL+"/dav/Docs%20copy/"), http.StatusCreated)
	if dav("GET", "/dav/Docs%20copy/hello.txt", "").str() != "hello from the web app" {
		t.Fatal("copy of a folder failed")
	}
	expectStatus(t, dav("DELETE", "/dav/Docs%20copy/", ""), http.StatusNoContent)
	var trash struct {
		Folders []Folder `json:"folders"`
	}
	c.get("/api/trash").json(t, &trash)
	if len(trash.Folders) != 1 || trash.Folders[0].Name != "Docs copy" {
		t.Fatalf("DELETE should move to the trash: %+v", trash)
	}
	// Desktop junk files are refused; a folder can't move into itself.
	if r := dav("PUT", "/dav/.DS_Store", "x"); r.StatusCode < 400 {
		t.Fatalf(".DS_Store accepted: %d", r.StatusCode)
	}
	if r := dav("MOVE", "/dav/Docs/", "", "Destination", e.srv.URL+"/dav/Docs/Scans/Docs/"); r.StatusCode < 400 {
		t.Fatalf("moved a folder into itself: %d", r.StatusCode)
	}

	// Other users see only their own files.
	other := e.newUser("olga")
	odav := e.davClient("olga", newToken(t, other, false))
	if r := odav("PROPFIND", "/dav/", "", "Depth", "1"); strings.Contains(r.str(), "Docs") {
		t.Fatal("olga sees dave's files")
	}
	expectStatus(t, odav("GET", "/dav/Docs/hello.txt", ""), http.StatusNotFound)
}

func TestWebDAVAuth(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("rita")
	c.upload("a.txt", []byte("a"), "")
	expectStatus(t, e.anon().request("PROPFIND", "/dav/", nil, map[string]string{"Depth": "1"}), http.StatusUnauthorized)
	// A token only works with its own username.
	tok := newToken(t, c, false)
	expectStatus(t, e.davClient("someoneelse", tok)("PROPFIND", "/dav/", "", "Depth", "0"), http.StatusUnauthorized)
	// The account password works when 2FA is off.
	expectStatus(t, e.davClient("rita", "rita-password")("PROPFIND", "/dav/", "", "Depth", "0"), http.StatusMultiStatus)
	expectStatus(t, e.davClient("rita", "wrong")("PROPFIND", "/dav/", "", "Depth", "0"), http.StatusUnauthorized)
	// Read-only tokens can read but not write.
	ro := e.davClient("rita", newToken(t, c, true))
	expectStatus(t, ro("GET", "/dav/a.txt", ""), http.StatusOK)
	expectStatus(t, ro("PUT", "/dav/b.txt", "b"), http.StatusForbidden)
	expectStatus(t, ro("DELETE", "/dav/a.txt", ""), http.StatusForbidden)
	// Revoked tokens stop working immediately.
	var toks []APIToken
	c.get("/api/tokens").json(t, &toks)
	for _, tk := range toks {
		c.do("DELETE", "/api/tokens/"+tk.ID, nil)
	}
	expectStatus(t, e.davClient("rita", tok)("PROPFIND", "/dav/", "", "Depth", "0"), http.StatusUnauthorized)
	// Repeated failures are rate limited, even with good credentials after.
	bad := e.davClient("rita", "nope")
	for i := 0; i < 12; i++ {
		bad("PROPFIND", "/dav/", "", "Depth", "0")
	}
	expectStatus(t, e.davClient("rita", "rita-password")("PROPFIND", "/dav/", "", "Depth", "0"), http.StatusUnauthorized)
}
