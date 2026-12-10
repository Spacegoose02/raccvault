package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestInstallableApp(t *testing.T) {
	e := newTestEnv(t)
	c := e.anon()
	m := c.get("/manifest.webmanifest")
	expectStatus(t, m, http.StatusOK)
	if m.Header.Get("Content-Type") != "application/manifest+json" {
		t.Fatalf("manifest type %q", m.Header.Get("Content-Type"))
	}
	var man struct {
		Name    string `json:"name"`
		Display string `json:"display"`
		Icons   []struct {
			Src   string `json:"src"`
			Sizes string `json:"sizes"`
		} `json:"icons"`
		ShareTarget struct {
			Action string `json:"action"`
		} `json:"share_target"`
	}
	if err := json.Unmarshal(m.body, &man); err != nil {
		t.Fatal(err)
	}
	sizes := ""
	for _, i := range man.Icons {
		expectStatus(t, c.get(i.Src), http.StatusOK)
		sizes += i.Sizes + " "
	}
	if man.Display != "standalone" || !strings.Contains(sizes, "192x192") || !strings.Contains(sizes, "512x512") || man.ShareTarget.Action != "/share-target" {
		t.Fatalf("manifest = %+v", man)
	}
	sw := c.get("/sw.js")
	expectStatus(t, sw, http.StatusOK)
	if !strings.Contains(sw.Header.Get("Content-Type"), "javascript") {
		t.Fatalf("sw type %q", sw.Header.Get("Content-Type"))
	}
	// Without the service worker, a share just opens the app.
	expectStatus(t, c.do("POST", "/share-target", nil), http.StatusSeeOther)
	idx := c.get("/")
	if !strings.Contains(idx.str(), `rel="manifest"`) || !strings.Contains(idx.str(), "/static/theme.js") {
		t.Fatal("index should link the manifest and theme script")
	}
}
