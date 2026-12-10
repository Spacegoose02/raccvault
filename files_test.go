package main

import (
	"archive/zip"
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestChunkedUploadAndDownload(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	data := payload("big", 50_000) // several chunks
	f := c.upload("report.pdf", data, "")
	if f.Size != int64(len(data)) || f.SHA256 != sha(data) || f.Mime != "application/pdf" || f.Preview != "pdf" {
		t.Fatalf("file = %+v", f)
	}
	res := c.get("/api/files/" + f.ID + "/download")
	expectStatus(t, res, http.StatusOK)
	if !bytes.Equal(res.body, data) {
		t.Fatal("downloaded bytes differ")
	}
	if res.Header.Get("X-Checksum-SHA256") != f.SHA256 {
		t.Error("checksum header missing")
	}
	if cd := res.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Errorf("Content-Disposition = %q", cd)
	}
	// Range requests work (download managers, video seeking).
	res = c.request("GET", "/api/files/"+f.ID+"/download", nil, map[string]string{"Range": "bytes=100-199"})
	expectStatus(t, res, http.StatusPartialContent)
	if !bytes.Equal(res.body, data[100:200]) {
		t.Error("range body differs")
	}
}

func TestEmptyFileUpload(t *testing.T) {
	e := newTestEnv(t)
	f := e.adminClient().upload("empty.txt", []byte{}, "")
	if f.Size != 0 || f.SHA256 != sha(nil) {
		t.Fatalf("empty file = %+v", f)
	}
}

func TestUploadResume(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	data := payload("resume", 20_000)
	res := c.do("POST", "/api/uploads", map[string]any{"name": "movie.mkv", "size": len(data)})
	expectStatus(t, res, http.StatusCreated)
	var up struct{ ID string }
	res.json(t, &up)
	path := "/api/uploads/" + up.ID

	res = c.request("PATCH", path, bytes.NewReader(data[:8000]), map[string]string{"Upload-Offset": "0"})
	expectStatus(t, res, http.StatusNoContent)

	// A client that lost track sends the wrong offset and is told the right one.
	res = c.request("PATCH", path, bytes.NewReader(data[:100]), map[string]string{"Upload-Offset": "0"})
	expectStatus(t, res, http.StatusConflict)
	if res.Header.Get("Upload-Offset") != "8000" {
		t.Errorf("conflict offset = %q", res.Header.Get("Upload-Offset"))
	}

	// After a page reload the browser asks where to resume.
	res = c.request("HEAD", path, nil, nil)
	expectStatus(t, res, http.StatusOK)
	if res.Header.Get("Upload-Offset") != "8000" || res.Header.Get("Upload-Length") != "20000" {
		t.Errorf("HEAD = %v", res.Header)
	}

	// Simulate a server restart between chunks: the hash state is persisted.
	e.app.uploadMu.Delete(up.ID)

	res = c.request("PATCH", path, bytes.NewReader(data[8000:]), map[string]string{"Upload-Offset": "8000"})
	expectStatus(t, res, http.StatusCreated)
	var f File
	res.json(t, &f)
	if f.SHA256 != sha(data) {
		t.Fatal("hash of resumed upload is wrong")
	}
	// Extra bytes past the declared size are ignored, never stored.
	if f.Size != 20000 {
		t.Errorf("size = %d", f.Size)
	}
}

func TestUploadCancel(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	res := c.do("POST", "/api/uploads", map[string]any{"name": "x.bin", "size": 10})
	var up struct{ ID string }
	res.json(t, &up)
	if !fileExists(e.app.partPath(up.ID)) {
		t.Fatal("part file not created")
	}
	expectStatus(t, c.do("DELETE", "/api/uploads/"+up.ID, nil), http.StatusNoContent)
	if fileExists(e.app.partPath(up.ID)) {
		t.Error("part file left behind")
	}
	expectStatus(t, c.request("HEAD", "/api/uploads/"+up.ID, nil, nil), http.StatusNotFound)
}

func TestUploadsArePrivate(t *testing.T) {
	e := newTestEnv(t)
	alice, bob := e.newUser("alice"), e.newUser("bob")
	res := alice.do("POST", "/api/uploads", map[string]any{"name": "x.bin", "size": 10})
	var up struct{ ID string }
	res.json(t, &up)
	res = bob.request("PATCH", "/api/uploads/"+up.ID, strings.NewReader("0123456789"), map[string]string{"Upload-Offset": "0"})
	expectStatus(t, res, http.StatusNotFound)

	f := alice.upload("secret.txt", []byte("alice only"), "")
	expectStatus(t, bob.get("/api/files/"+f.ID+"/download"), http.StatusNotFound)
	expectStatus(t, bob.do("DELETE", "/api/files/"+f.ID, nil), http.StatusNotFound)
	expectStatus(t, bob.do("PATCH", "/api/files/"+f.ID, map[string]string{"name": "pwned"}), http.StatusNotFound)
	if len(bob.browse("").Files) != 0 {
		t.Error("bob can see alice's files")
	}
	// Admins can reach everything (for support).
	expectStatus(t, e.adminClient().get("/api/files/"+f.ID+"/download"), http.StatusOK)
}

func TestMultipartUpload(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, n := range []string{"a.txt", "b.txt"} {
		w, _ := mw.CreateFormFile("file", n)
		w.Write([]byte("content of " + n))
	}
	mw.Close()
	res := c.request("POST", "/api/files", &buf, map[string]string{"Content-Type": mw.FormDataContentType()})
	expectStatus(t, res, http.StatusCreated)
	var files []File
	res.json(t, &files)
	if len(files) != 2 || files[1].Name != "b.txt" {
		t.Fatalf("files = %+v", files)
	}

	res = c.request("POST", "/api/files", strings.NewReader("nope"), map[string]string{"Content-Type": "text/plain"})
	expectStatus(t, res, http.StatusBadRequest)
}

func TestUploadSizeLimitAndQuota(t *testing.T) {
	e := newTestEnv(t)
	s := e.app.settings()
	s.MaxUploadMB = 1
	e.app.applySettings(s)
	c := e.newUser("dave")
	res := c.do("POST", "/api/uploads", map[string]any{"name": "huge.iso", "size": 2 << 20})
	expectStatus(t, res, http.StatusRequestEntityTooLarge)

	s.MaxUploadMB = 0
	s.DefaultQuotaMB = 1
	e.app.applySettings(s)
	c.upload("half.bin", payload("q", 600_000), "")
	res = c.do("POST", "/api/uploads", map[string]any{"name": "more.bin", "size": 600_000})
	expectStatus(t, res, http.StatusInsufficientStorage)

	// A per-user quota overrides the default; 0 means unlimited.
	u, _ := e.app.store.checkPassword("dave", "dave-password")
	expectStatus(t, e.adminClient().do("PATCH", "/api/admin/users/"+itoa(u.ID), map[string]any{"quota_mb": 0}), http.StatusNoContent)
	expectStatus(t, c.do("POST", "/api/uploads", map[string]any{"name": "more.bin", "size": 600_000}), http.StatusCreated)
}

func TestDeduplication(t *testing.T) {
	e := newTestEnv(t)
	alice, bob := e.newUser("alice"), e.newUser("bob")
	data := payload("same", 5000)
	fa := alice.upload("a.bin", data, "")
	fb := bob.upload("b.bin", data, "")
	if fa.ID == fb.ID {
		t.Fatal("different users got the same file record")
	}
	if n := countBlobs(t, e.dir); n != 1 {
		t.Fatalf("identical content stored %d times", n)
	}
	// Deleting one copy must not remove the blob the other still uses.
	expectStatus(t, alice.do("DELETE", "/api/files/"+fa.ID, nil), http.StatusNoContent)
	expectStatus(t, alice.do("POST", "/api/trash/purge", map[string]any{"all": true}), http.StatusNoContent)
	res := bob.get("/api/files/" + fb.ID + "/download")
	expectStatus(t, res, http.StatusOK)
	if !bytes.Equal(res.body, data) {
		t.Fatal("bob's copy was damaged")
	}
	expectStatus(t, bob.do("DELETE", "/api/files/"+fb.ID, nil), http.StatusNoContent)
	expectStatus(t, bob.do("POST", "/api/trash/purge", map[string]any{"all": true}), http.StatusNoContent)
	if n := countBlobs(t, e.dir); n != 0 {
		t.Errorf("%d blobs left after every copy was purged", n)
	}
}

func TestVersions(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	v1, v2 := []byte("first draft"), []byte("second draft")
	f1 := c.upload("notes.txt", v1, "")
	sh := c.share("files", f1.ID, nil)

	// Same content again: a no-op, not a new version.
	if again := c.upload("notes.txt", v1, ""); again.ID != f1.ID || again.Version != 1 {
		t.Fatalf("identical re-upload = %+v", again)
	}
	f2 := c.upload("notes.txt", v2, "")
	if f2.ID != f1.ID || f2.Version != 2 {
		t.Fatalf("new content should become version 2 of the same file, got %+v", f2)
	}
	// Share links follow the latest version.
	res := e.anon().get("/s/" + sh.Token + "/download")
	expectStatus(t, res, http.StatusOK)
	if string(res.body) != string(v2) {
		t.Errorf("share serves %q", res.body)
	}

	var vs []Version
	res = c.get("/api/files/" + f1.ID + "/versions")
	expectStatus(t, res, http.StatusOK)
	res.json(t, &vs)
	if len(vs) != 2 || !vs[0].Current || vs[1].Version != 1 {
		t.Fatalf("versions = %+v", vs)
	}
	res = c.get("/api/versions/" + vs[1].ID + "/download")
	if string(res.body) != string(v1) {
		t.Errorf("old version download = %q", res.body)
	}
	expectStatus(t, c.do("POST", "/api/versions/"+vs[1].ID+"/restore", nil), http.StatusNoContent)
	res = c.get("/api/files/" + f1.ID + "/download")
	if string(res.body) != string(v1) {
		t.Errorf("after restore = %q", res.body)
	}

	// Other users can't touch versions.
	bob := e.newUser("bob")
	c.get("/api/files/"+f1.ID+"/versions").json(t, &vs)
	expectStatus(t, bob.get("/api/versions/"+vs[1].ID+"/download"), http.StatusNotFound)
}

func TestVersionLimit(t *testing.T) {
	e := newTestEnv(t)
	s := e.app.settings()
	s.MaxVersions = 2
	e.app.applySettings(s)
	c := e.adminClient()
	var f *File
	for i := 0; i < 5; i++ {
		f = c.upload("log.txt", []byte("rev "+strconv.Itoa(i)), "")
	}
	var vs []Version
	c.get("/api/files/"+f.ID+"/versions").json(t, &vs)
	if len(vs) != 3 { // current + 2 kept
		t.Errorf("kept %d versions, want current + 2", len(vs))
	}
	if n := countBlobs(t, e.dir); n != 3 {
		t.Errorf("%d blobs on disk; dropped versions should be released", n)
	}
}

func TestRenameMoveAndValidation(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	docs := c.mkdir("Docs", "")
	f := c.upload("a.txt", []byte("hi"), "")
	expectStatus(t, c.do("PATCH", "/api/files/"+f.ID, map[string]string{"name": "b.txt"}), http.StatusNoContent)
	expectStatus(t, c.do("PATCH", "/api/files/"+f.ID, map[string]string{"folder_id": docs.ID}), http.StatusNoContent)
	if b := c.browse(docs.ID); len(b.Files) != 1 || b.Files[0].Name != "b.txt" {
		t.Fatalf("Docs contains %s", names(b.Files))
	}
	for _, bad := range []string{"", "..", "a/b", `a\b`} {
		expectStatus(t, c.do("PATCH", "/api/files/"+f.ID, map[string]string{"name": bad}), http.StatusBadRequest)
	}
	// Moving into a folder you don't own is refused.
	eve := e.newUser("eve")
	g := eve.upload("e.txt", []byte("e"), "")
	expectStatus(t, eve.do("PATCH", "/api/files/"+g.ID, map[string]string{"folder_id": docs.ID}), http.StatusNotFound)
}

func TestFoldersBreadcrumbsAndCycles(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	a := c.mkdir("A", "")
	b := c.mkdir("B", a.ID)
	cc := c.mkdir("C", b.ID)
	bc := c.browse(cc.ID).Breadcrumbs
	if len(bc) != 3 || bc[0].Name != "A" || bc[2].Name != "C" {
		t.Fatalf("breadcrumbs = %+v", bc)
	}
	expectStatus(t, c.do("PATCH", "/api/folders/"+a.ID, map[string]string{"parent_id": cc.ID}), http.StatusBadRequest)
	expectStatus(t, c.do("PATCH", "/api/folders/"+a.ID, map[string]string{"parent_id": a.ID}), http.StatusBadRequest)
	expectStatus(t, c.do("PATCH", "/api/folders/"+cc.ID, map[string]string{"parent_id": ""}), http.StatusNoContent)
	if root := c.browse(""); len(root.Folders) != 2 {
		t.Errorf("root folders = %d", len(root.Folders))
	}
	expectStatus(t, c.do("POST", "/api/folders", map[string]string{"name": "../x"}), http.StatusBadRequest)
}

func TestTrashRestoreAndPurge(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	d := c.mkdir("Old", "")
	inner := c.upload("inner.txt", []byte("inner"), d.ID)
	loose := c.upload("loose.txt", []byte("loose"), "")

	expectStatus(t, c.do("DELETE", "/api/folders/"+d.ID, nil), http.StatusNoContent)
	expectStatus(t, c.do("DELETE", "/api/files/"+loose.ID, nil), http.StatusNoContent)
	if root := c.browse(""); len(root.Folders)+len(root.Files) != 0 {
		t.Fatal("trashed items still listed")
	}
	expectStatus(t, c.get("/api/browse?folder="+d.ID), http.StatusNotFound)

	var trash struct {
		Folders []Folder `json:"folders"`
		Files   []File   `json:"files"`
	}
	c.get("/api/trash").json(t, &trash)
	if len(trash.Folders) != 1 || len(trash.Files) != 1 {
		t.Fatalf("trash = %+v", trash)
	}

	expectStatus(t, c.do("POST", "/api/trash/restore", map[string]any{"folders": []string{d.ID}}), http.StatusNoContent)
	if b := c.browse(d.ID); len(b.Files) != 1 || b.Files[0].ID != inner.ID {
		t.Fatal("folder contents not restored")
	}

	expectStatus(t, c.do("POST", "/api/trash/purge", map[string]any{"all": true}), http.StatusNoContent)
	if f, _ := e.app.store.getFile(loose.ID); f != nil {
		t.Error("purged file still in database")
	}
	if f, _ := e.app.store.getFile(inner.ID); f == nil {
		t.Error("purge removed a restored file")
	}

	// Purge only touches things that are actually in the trash.
	expectStatus(t, c.do("POST", "/api/trash/purge", map[string]any{"files": []string{inner.ID}}), http.StatusNoContent)
	if f, _ := e.app.store.getFile(inner.ID); f == nil {
		t.Error("purge deleted a live file")
	}
}

func TestOwnerZip(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	top := c.mkdir("Trip", "")
	sub := c.mkdir("Day 1", top.ID)
	c.upload("plan.txt", []byte("plan"), top.ID)
	c.upload("photo.jpg", []byte("jpeg bytes"), sub.ID)
	res := c.get("/api/folders/" + top.ID + "/zip")
	expectStatus(t, res, http.StatusOK)
	got := readZip(t, res.body)
	if got["Trip/plan.txt"] != "plan" || got["Trip/Day 1/photo.jpg"] != "jpeg bytes" {
		t.Errorf("zip = %v", got)
	}
}

func readZip(t *testing.T, b []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatalf("bad zip: %v", err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		data, _ := io.ReadAll(rc)
		rc.Close()
		out[f.Name] = string(data)
	}
	return out
}

func TestPreviewIsSandboxed(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	f := c.upload("evil.html", []byte("<script>alert(1)</script>"), "")
	res := c.get("/api/files/" + f.ID + "/preview")
	expectStatus(t, res, http.StatusOK)
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("HTML preview served as %q", ct)
	}
	if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Errorf("preview CSP = %q", csp)
	}
	svg := c.upload("x.svg", []byte(`<svg onload="alert(1)"/>`), "")
	res = c.get("/api/files/" + svg.ID + "/preview")
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("SVG preview served as %q", ct)
	}
}

func TestInfectedFilesAreBlocked(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	f := c.upload("bad.exe", []byte("X5O!P%@AP"), "")
	sh := c.share("files", f.ID, nil)
	e.app.store.setScan(f.ID, "infected", "Eicar-Test-Signature")
	expectStatus(t, c.get("/api/files/"+f.ID+"/download"), http.StatusForbidden)
	expectStatus(t, e.anon().get("/s/"+sh.Token+"/download"), http.StatusForbidden)
}
