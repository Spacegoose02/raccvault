package main

import (
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

type pasteResp struct {
	File  File   `json:"file"`
	Share *Share `json:"share"`
	Path  string `json:"path"`
	URL   string `json:"url"`
}

func TestPasteToLink(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("pia")
	text := "server {\n  listen 443 ssl;\n  # <script>alert(1)</script>\n}\n"
	r := c.do("POST", "/api/pastes", map[string]any{"text": text, "expires_in_hours": 24})
	expectStatus(t, r, http.StatusCreated)
	var p pasteResp
	r.json(t, &p)
	if !strings.HasPrefix(p.File.Name, "Paste ") || !strings.HasSuffix(p.File.Name, ".txt") || p.Share == nil || p.Path != "/s/"+p.Share.Token {
		t.Fatalf("paste = %+v", p)
	}
	if p.File.ExpiresAt == nil || p.Share.ExpiresAt == nil || *p.File.ExpiresAt != *p.Share.ExpiresAt {
		t.Fatal("the text should be deleted when its link expires")
	}
	// It landed in a Pastes folder, which is reused next time.
	root := c.browse("")
	var pastes string
	for _, d := range root.Folders {
		if d.Name == "Pastes" {
			pastes = d.ID
		}
	}
	if pastes == "" || p.File.FolderID == nil || *p.File.FolderID != pastes {
		t.Fatalf("not in Pastes: %+v", root.Folders)
	}
	var p2 pasteResp
	c.do("POST", "/api/pastes", map[string]any{"text": "two", "name": "notes.md", "keep": true}).json(t, &p2)
	if *p2.File.FolderID != pastes || p2.File.Name != "notes.md" || p2.File.ExpiresAt != nil {
		t.Fatalf("second paste: %+v", p2.File)
	}

	// The share page shows the text inline, escaped, with a copy button.
	page := e.anon().get(p.Path)
	expectStatus(t, page, http.StatusOK)
	body := page.str()
	if !strings.Contains(body, html.EscapeString("# <script>alert(1)</script>")) && !strings.Contains(body, "# &lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("text not shown (escaped) on share page:\n%s", body)
	}
	if strings.Contains(body, "<script>alert(1)") || !strings.Contains(body, `id="copy-text"`) {
		t.Fatal("share page must escape the text and offer copy")
	}
	dl := e.anon().get(p.Path + "/download")
	if dl.str() != text {
		t.Fatalf("download = %q", dl.str())
	}

	// Errors.
	expectStatus(t, c.do("POST", "/api/pastes", map[string]any{"text": "   "}), http.StatusBadRequest)
	expectStatus(t, c.do("POST", "/api/pastes", map[string]any{"text": strings.Repeat("x", maxPasteBytes+1)}), http.StatusRequestEntityTooLarge)
	expectStatus(t, c.do("POST", "/api/pastes", map[string]any{"text": "x", "name": "../evil"}), http.StatusBadRequest)
	expectStatus(t, e.anon().do("POST", "/api/pastes", map[string]any{"text": "x"}), http.StatusUnauthorized)

	// No link: just a file, in a chosen folder.
	d := c.mkdir("Notes", "")
	var p3 pasteResp
	r = c.do("POST", "/api/pastes", map[string]any{"text": "just save it", "no_link": true, "folder_id": d.ID})
	expectStatus(t, r, http.StatusCreated)
	r.json(t, &p3)
	if p3.Share != nil || *p3.File.FolderID != d.ID {
		t.Fatalf("no-link paste: %+v", p3)
	}
	other := e.newUser("oscar").mkdir("Theirs", "")
	expectStatus(t, c.do("POST", "/api/pastes", map[string]any{"text": "x", "folder_id": other.ID}), http.StatusNotFound)
}

func TestPasteBurnAfterReading(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("bea")
	var p pasteResp
	c.do("POST", "/api/pastes", map[string]any{"text": "the wifi password is hunter2", "max_downloads": 1, "password": "pw"}).json(t, &p)

	v := e.anon()
	// Locked until the password is given.
	if strings.Contains(v.get(p.Path).str(), "hunter2") {
		t.Fatal("password-protected text shown before unlocking")
	}
	expectStatus(t, v.request("POST", p.Path, strings.NewReader(url.Values{"password": {"pw"}}.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"}), http.StatusSeeOther)
	// Opening the page (as a link preview bot would) doesn't use it up or show it.
	for i := 0; i < 3; i++ {
		body := v.get(p.Path).str()
		if strings.Contains(body, "hunter2") || !strings.Contains(body, "Show text") {
			t.Fatalf("limited text must need a click:\n%s", body)
		}
	}
	r := v.request("POST", p.Path+"/view", nil, nil)
	expectStatus(t, r, http.StatusOK)
	if !strings.Contains(r.str(), "hunter2") || !strings.Contains(r.str(), "now used up") {
		t.Fatalf("reveal:\n%s", r.str())
	}
	// Gone afterwards, for everyone.
	r = v.request("POST", p.Path+"/view", nil, nil)
	if r.StatusCode != http.StatusGone || strings.Contains(r.str(), "hunter2") {
		t.Fatalf("second view: %d", r.StatusCode)
	}
	if strings.Contains(v.get(p.Path+"/download").str(), "hunter2") {
		t.Fatal("download after burn")
	}
	// A locked link can't be revealed without the password.
	var p2 pasteResp
	c.do("POST", "/api/pastes", map[string]any{"text": "secret two", "max_downloads": 1, "password": "pw"}).json(t, &p2)
	r = e.anon().request("POST", p2.Path+"/view", nil, nil)
	if strings.Contains(r.str(), "secret two") {
		t.Fatal("revealed without password")
	}
}
