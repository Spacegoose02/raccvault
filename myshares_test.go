package main

import (
	"net/http"
	"testing"
)

func TestMyShares(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	docs := c.mkdir("Docs", "")
	old := c.mkdir("Old", "")
	f := c.upload("plan.pdf", []byte("%PDF"), docs.ID)
	g := c.upload("gone.txt", []byte("x"), old.ID)
	active := c.share("files", f.ID, map[string]any{"password": "pw"})
	folder := c.share("folders", docs.ID, nil)
	used := c.share("files", f.ID, map[string]any{"max_downloads": 1})
	expired := c.share("files", f.ID, map[string]any{"expires_in_hours": 1})
	inTrash := c.share("files", g.ID, nil)
	e.anon().get("/s/" + used.Token + "/download")
	e.app.store.db.Exec(`UPDATE shares SET expires_at=? WHERE id=?`, now()-1, expired.ID)
	c.do("DELETE", "/api/folders/"+old.ID, nil) // file inside a trashed folder

	// Someone else's links never show up.
	bob := e.newUser("bob")
	bf := bob.upload("bob.txt", []byte("b"), "")
	bob.share("files", bf.ID, nil)

	var list []shareListing
	res := c.get("/api/shares")
	expectStatus(t, res, http.StatusOK)
	res.json(t, &list)
	got := map[string]*shareListing{}
	for i := range list {
		got[list[i].ID] = &list[i]
	}
	if len(list) != 5 {
		t.Fatalf("listed %d shares, want 5", len(list))
	}
	check := func(id, status, kind, name string) {
		t.Helper()
		l := got[id]
		if l == nil || l.Status != status || l.Kind != kind || l.Name != name {
			t.Errorf("share %s = %+v, want %s %s %s", id, l, status, kind, name)
		}
	}
	check(active.ID, "active", "file", "plan.pdf")
	check(folder.ID, "active", "folder", "Docs")
	check(used.ID, "used_up", "file", "plan.pdf")
	check(expired.ID, "expired", "file", "plan.pdf")
	check(inTrash.ID, "trashed", "file", "gone.txt")
	if l := got[active.ID]; !l.HasPassword || l.Location == nil || *l.Location != docs.ID || l.Size != 4 || l.Token == "" {
		t.Errorf("file share details = %+v", l)
	}
	if l := got[folder.ID]; l.Location == nil || *l.Location != docs.ID {
		t.Errorf("folder share should open the folder itself: %+v", l)
	}

	var bobs []shareListing
	bob.get("/api/shares").json(t, &bobs)
	if len(bobs) != 1 {
		t.Errorf("bob sees %d shares", len(bobs))
	}

	// Cleanup removes dead links but keeps ones to trashed items.
	var out struct{ Removed int }
	res = c.do("POST", "/api/shares/cleanup", nil)
	expectStatus(t, res, http.StatusOK)
	res.json(t, &out)
	if out.Removed != 2 {
		t.Errorf("cleanup removed %d, want 2", out.Removed)
	}
	c.get("/api/shares").json(t, &list)
	if len(list) != 3 {
		t.Errorf("%d shares left after cleanup, want 3", len(list))
	}
	if len(bob.get("/api/shares").body) == 0 {
		t.Error("cleanup touched bob")
	}
	bob.get("/api/shares").json(t, &bobs)
	if len(bobs) != 1 {
		t.Error("cleanup deleted another user's link")
	}
}
