package main

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withLibrary creates a fake Unraid layout under a library root and
// registers "Media" (everyone) and "Private" (only listed users).
func (e *testEnv) withLibrary(t *testing.T, privateUsers string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "library")
	write := func(p, s string) {
		full := filepath.Join(root, filepath.FromSlash(p))
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("media/Movies/Heat (1995)/heat.mkv", "MKV")
	write("media/Movies/poster.jpg", "JPG")
	write("media/readme.txt", "hello library")
	write("media/.hidden/secret.txt", "nope")
	write("media/.env", "SECRET=1")
	write("private/taxes.pdf", "%PDF")
	write("outside.txt", "not in any library")
	// A symlink that escapes the library must never be followed.
	os.Symlink(filepath.Join(root, "outside.txt"), filepath.Join(root, "media", "escape.txt"))
	os.Symlink(filepath.Join(root, "private"), filepath.Join(root, "media", "sneaky"))

	e.app.cfg.LibraryRoot = root
	s := e.app.settings()
	s.Libraries = []Library{
		{ID: "media", Name: "Media", Path: filepath.Join(root, "media"), AllowShares: true},
		{ID: "priv", Name: "Private", Path: "private", Users: privateUsers},
	}
	if err := e.app.validateLibraries(s.Libraries); err != nil {
		t.Fatal(err)
	}
	if err := e.app.applySettings(s); err != nil {
		t.Fatal(err)
	}
	return root
}

type libBrowse struct {
	Path        string              `json:"path"`
	Breadcrumbs []map[string]string `json:"breadcrumbs"`
	Folders     []libEntry          `json:"folders"`
	Files       []*File             `json:"files"`
}

func (c *client) libBrowse(lib, p string) (*resp, libBrowse) {
	res := c.get("/api/libraries/" + lib + "/browse?path=" + url.QueryEscape(p))
	var b libBrowse
	if res.StatusCode == http.StatusOK {
		res.json(c.env.t, &b)
	}
	return res, b
}

func TestLibraryBrowseAndDownload(t *testing.T) {
	e := newTestEnv(t)
	e.withLibrary(t, "")
	c := e.newUser("mia")

	var libs []map[string]any
	c.get("/api/libraries").json(t, &libs)
	if len(libs) != 2 {
		t.Fatalf("libraries = %v", libs)
	}
	res, b := c.libBrowse("media", "")
	expectStatus(t, res, http.StatusOK)
	var folderNames []string
	for _, d := range b.Folders {
		folderNames = append(folderNames, d.Name)
	}
	if strings.Join(folderNames, ",") != "Movies" || names(b.Files) != "readme.txt" {
		t.Errorf("media root: folders %v files %s (hidden files and symlinks must not show)", folderNames, names(b.Files))
	}
	_, b = c.libBrowse("media", "Movies/Heat (1995)")
	if names(b.Files) != "heat.mkv" || len(b.Breadcrumbs) != 2 || b.Breadcrumbs[1]["path"] != "Movies/Heat (1995)" {
		t.Errorf("subfolder = %+v", b)
	}
	res = c.get("/api/libraries/media/download?path=readme.txt")
	expectStatus(t, res, http.StatusOK)
	if res.str() != "hello library" {
		t.Errorf("download = %q", res.str())
	}
	res = c.get("/api/libraries/media/zip?path=Movies")
	expectStatus(t, res, http.StatusOK)
	z := readZip(t, res.body)
	if z["Movies/poster.jpg"] != "JPG" || z["Movies/Heat (1995)/heat.mkv"] != "MKV" {
		t.Errorf("zip = %v", z)
	}
}

func TestLibraryRefusesEscapes(t *testing.T) {
	e := newTestEnv(t)
	e.withLibrary(t, "")
	c := e.newUser("mia")
	for _, p := range []string{"../outside.txt", "../../etc/passwd", "escape.txt", "sneaky/taxes.pdf", ".env", ".hidden/secret.txt", "Movies/../../private/taxes.pdf", "/etc/passwd"} {
		res := c.get("/api/libraries/media/download?path=" + url.QueryEscape(p))
		if res.StatusCode == http.StatusOK {
			t.Errorf("%q was served: %q", p, res.body)
		}
	}
	for _, p := range []string{"..", "sneaky", ".hidden"} {
		if res, _ := c.libBrowse("media", p); res.StatusCode == http.StatusOK && p != ".." {
			t.Errorf("browse %q allowed", p)
		}
	}
	// ".." is cleaned to the library root, never above it.
	if _, b := c.libBrowse("media", ".."); b.Path != "" {
		t.Errorf("browse .. = %q", b.Path)
	}
}

func TestLibraryAccessControl(t *testing.T) {
	e := newTestEnv(t)
	e.withLibrary(t, "nina")
	nina, otto := e.newUser("nina"), e.newUser("otto")
	if res, _ := nina.libBrowse("priv", ""); res.StatusCode != http.StatusOK {
		t.Error("listed user can't open the library")
	}
	if res, _ := otto.libBrowse("priv", ""); res.StatusCode != http.StatusNotFound {
		t.Error("unlisted user can open a restricted library")
	}
	expectStatus(t, otto.get("/api/libraries/priv/download?path=taxes.pdf"), http.StatusNotFound)
	var libs []map[string]any
	otto.get("/api/libraries").json(t, &libs)
	if len(libs) != 1 {
		t.Errorf("otto sees %d libraries", len(libs))
	}
	// Sharing is off for Private.
	expectStatus(t, nina.do("POST", "/api/libraries/priv/shares", map[string]any{"path": "taxes.pdf"}), http.StatusForbidden)
	// Admins can open every library.
	if res, _ := e.adminClient().libBrowse("priv", ""); res.StatusCode != http.StatusOK {
		t.Error("admin can't open the library")
	}
}

func TestLibraryShareLinks(t *testing.T) {
	e := newTestEnv(t)
	root := e.withLibrary(t, "")
	c := e.newUser("mia")
	res := c.do("POST", "/api/libraries/media/shares", map[string]any{"path": "readme.txt", "max_downloads": 2})
	expectStatus(t, res, http.StatusCreated)
	var fileShare Share
	res.json(t, &fileShare)
	g := e.anon()
	page := g.get("/s/" + fileShare.Token)
	expectStatus(t, page, http.StatusOK)
	if !strings.Contains(page.str(), "readme.txt") || strings.Contains(page.str(), "SHA-256") {
		t.Error("library file share page wrong")
	}
	if r := g.get("/s/" + fileShare.Token + "/download"); r.str() != "hello library" {
		t.Errorf("share download = %q", r.body)
	}

	var dirShare Share
	c.do("POST", "/api/libraries/media/shares", map[string]any{"path": "Movies"}).json(t, &dirShare)
	page = g.get("/s/" + dirShare.Token)
	if !strings.Contains(page.str(), "Heat (1995)/heat.mkv") {
		t.Errorf("folder share page:\n%s", page.str())
	}
	heat := libID("Heat (1995)/heat.mkv")
	if r := g.get("/s/" + dirShare.Token + "/f/" + heat); r.str() != "MKV" {
		t.Errorf("file in shared folder = %q", r.body)
	}
	// IDs can't climb out of the shared folder.
	for _, p := range []string{"../readme.txt", "../../outside.txt", "/readme.txt"} {
		expectStatus(t, g.get("/s/"+dirShare.Token+"/f/"+libID(p)), http.StatusNotFound)
	}
	z := readZip(t, g.get("/s/"+dirShare.Token+"/zip").body)
	if len(z) != 2 {
		t.Errorf("share zip = %v", z)
	}

	// Shows in My shares and in the library listing.
	var mine []shareListing
	c.get("/api/shares").json(t, &mine)
	if len(mine) != 2 || mine[0].Kind != "library" || mine[0].Name != "Media:/Movies" || mine[0].Status != "active" {
		t.Errorf("my shares = %+v", mine[0])
	}
	_, b := c.libBrowse("media", "")
	if len(b.Files) != 1 || len(b.Files[0].Shares) != 1 {
		t.Error("library listing doesn't show the file's link")
	}

	// Moving the file away breaks the link cleanly.
	os.Rename(filepath.Join(root, "media", "readme.txt"), filepath.Join(root, "media", "moved.txt"))
	expectStatus(t, g.get("/s/"+fileShare.Token), http.StatusGone)
	// Turning sharing off for the library disables existing links.
	s := e.app.settings()
	s.Libraries[0].AllowShares = false
	e.app.applySettings(s)
	expectStatus(t, g.get("/s/"+dirShare.Token), http.StatusGone)
	c.get("/api/shares").json(t, &mine)
	if mine[0].Status != "turned_off" {
		t.Errorf("status after turning sharing off = %s", mine[0].Status)
	}
}

func TestLibrarySettingsValidation(t *testing.T) {
	e := newTestEnv(t)
	root := e.withLibrary(t, "")
	admin := e.adminClient()
	var got struct {
		Settings    Settings `json:"settings"`
		LibraryDirs []string `json:"library_dirs"`
	}
	admin.get("/api/admin/settings").json(t, &got)
	if len(got.Settings.Libraries) != 2 || len(got.LibraryDirs) != 2 {
		t.Fatalf("settings libraries = %+v dirs %v", got.Settings.Libraries, got.LibraryDirs)
	}
	bad := []Library{
		{Name: "Root escape", Path: "/etc"},
		{Name: "Missing", Path: "does-not-exist"},
		{Name: "Dotdot", Path: root + "/../"},
		{Name: "", Path: "media"},
		{Name: "Data", Path: e.dir},
	}
	for _, l := range bad {
		s := got.Settings
		s.Libraries = []Library{l}
		if res := admin.do("PUT", "/api/admin/settings", s); res.StatusCode != http.StatusBadRequest {
			t.Errorf("library %+v accepted", l)
		}
	}
	s := got.Settings
	s.Libraries = append(s.Libraries, Library{Name: "Photos", Path: "media/Movies", Users: " a, b ,"})
	expectStatus(t, admin.do("PUT", "/api/admin/settings", s), http.StatusOK)
	saved := e.app.settings().Libraries[2]
	if saved.ID == "" || saved.Users != "a, b" || saved.Path != filepath.Join(root, "media/Movies") {
		t.Errorf("saved = %+v", saved)
	}
}
