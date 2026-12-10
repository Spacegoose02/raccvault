package main

import (
	"net/http"
	"net/url"
	"testing"
)

type searchResult struct {
	Folders   []*Folder `json:"folders"`
	Files     []*File   `json:"files"`
	Truncated bool      `json:"truncated"`
}

func (c *client) search(q string, extra ...string) searchResult {
	c.env.t.Helper()
	path := "/api/search?q=" + url.QueryEscape(q)
	for i := 0; i+1 < len(extra); i += 2 {
		path += "&" + extra[i] + "=" + extra[i+1]
	}
	res := c.get(path)
	expectStatus(c.env.t, res, http.StatusOK)
	var out searchResult
	res.json(c.env.t, &out)
	return out
}

func TestSearch(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	work := c.mkdir("Work", "")
	taxes := c.mkdir("Taxes 2025", work.ID)
	c.upload("Invoice March.pdf", []byte("1"), taxes.ID)
	c.upload("invoice april.pdf", []byte("22"), "")
	c.upload("holiday.jpg", []byte("333"), work.ID)
	c.upload("100%_done.txt", []byte("4444"), "")
	trashed := c.upload("invoice old.pdf", []byte("5"), "")
	c.do("DELETE", "/api/files/"+trashed.ID, nil)
	attic := c.mkdir("Attic", "")
	c.upload("invoice attic.pdf", []byte("6"), attic.ID)
	c.do("DELETE", "/api/folders/"+attic.ID, nil)
	f := c.search("Invoice").Files[0]
	c.share("files", f.ID, nil)

	// Case-insensitive, trashed files and files in trashed folders hidden.
	r := c.search("INVOICE")
	if names(r.Files) != "invoice april.pdf,Invoice March.pdf" {
		t.Errorf("search INVOICE = %s", names(r.Files))
	}
	for _, f := range r.Files {
		if f.Name == "Invoice March.pdf" && f.Path != "Work/Taxes 2025" {
			t.Errorf("path = %q", f.Path)
		}
		if f.Name == "invoice april.pdf" && (f.Path != "" || len(f.Shares) != 1) {
			t.Errorf("top-level file: path %q, %d shares", f.Path, len(f.Shares))
		}
	}
	// Every word must match, in any order.
	if r := c.search("march invoice"); names(r.Files) != "Invoice March.pdf" {
		t.Errorf("two words = %s", names(r.Files))
	}
	// Folders are found too, with their parent path.
	r = c.search("tax")
	if len(r.Folders) != 1 || r.Folders[0].Name != "Taxes 2025" || r.Folders[0].Path != "Work" {
		t.Errorf("folder search = %+v", r.Folders)
	}
	// LIKE wildcards in the query are literal.
	if r := c.search("%"); names(r.Files) != "100%_done.txt" {
		t.Errorf("%% search = %s", names(r.Files))
	}
	if r := c.search("_"); names(r.Files) != "100%_done.txt" {
		t.Errorf("_ search = %s", names(r.Files))
	}
	if r := c.search("   "); len(r.Files)+len(r.Folders) != 0 {
		t.Error("blank search returned results")
	}
	// Other users' files never match.
	if r := e.newUser("bob").search("invoice"); len(r.Files) != 0 {
		t.Error("search leaks other users' files")
	}
	// Sorting applies to results.
	if r := c.search("o", "sort", "size", "order", "desc"); names(r.Files)[:len("100%_done.txt")] != "100%_done.txt" {
		t.Errorf("sorted by size desc = %s", names(r.Files))
	}
}

func TestSearchLimit(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	for i := 0; i < searchLimit+5; i++ {
		e.app.store.insertFile(&File{ID: randomToken(12), OwnerID: 1, Name: "log-" + itoa(int64(i)) + ".txt", SHA256: sha(nil), Mime: "text/plain", CreatedAt: now()})
	}
	r := c.search("log")
	if len(r.Files) != searchLimit || !r.Truncated {
		t.Errorf("got %d results, truncated=%v", len(r.Files), r.Truncated)
	}
}

func TestBrowseSorting(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	c.upload("b.txt", []byte("1234567"), "")
	c.upload("a.txt", []byte("12"), "")
	c.upload("C.txt", []byte("12345"), "")
	e.app.store.db.Exec(`UPDATE files SET created_at=created_at-100 WHERE name='C.txt'`)
	c.mkdir("zeta", "")
	c.mkdir("Alpha", "")
	cases := map[string]string{
		"":                               "a.txt,b.txt,C.txt",
		"?sort=name&order=desc":          "C.txt,b.txt,a.txt",
		"?sort=size":                     "a.txt,C.txt,b.txt",
		"?sort=size&order=desc":          "b.txt,C.txt,a.txt",
		"?sort=added&order=asc":          "C.txt,", // oldest first; others share a second
		"?sort=bogus%3BDROP%20TABLE%20x": "a.txt,b.txt,C.txt",
	}
	for q, want := range cases {
		res := c.get("/api/browse" + q)
		expectStatus(t, res, http.StatusOK)
		var b browseResult
		res.json(t, &b)
		got := names(b.Files)
		if len(got) < len(want) || got[:len(want)] != want {
			t.Errorf("browse%s = %s, want %s", q, got, want)
		}
		if q == "?sort=name&order=desc" && b.Folders[0].Name != "zeta" {
			t.Errorf("folders not sorted desc: %s", b.Folders[0].Name)
		}
	}
}
