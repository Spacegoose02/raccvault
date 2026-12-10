package main

import (
	"net/http"
	"testing"
)

func TestAdminEndpointsRequireAdmin(t *testing.T) {
	e := newTestEnv(t)
	bob := e.newUser("bob")
	for _, p := range []string{"/api/admin/settings", "/api/admin/users", "/api/admin/stats", "/api/admin/audit"} {
		expectStatus(t, bob.get(p), http.StatusForbidden)
		expectStatus(t, e.anon().get(p), http.StatusUnauthorized)
	}
	expectStatus(t, bob.do("POST", "/api/admin/users", map[string]any{"username": "x", "password": "password1"}), http.StatusForbidden)
}

func TestUserManagement(t *testing.T) {
	e := newTestEnv(t)
	admin := e.adminClient()

	for _, bad := range []map[string]any{
		{"username": "has space", "password": "password1"},
		{"username": "a@b", "password": "password1"},
		{"username": "ok", "password": "short"},
	} {
		expectStatus(t, admin.do("POST", "/api/admin/users", bad), http.StatusBadRequest)
	}
	res := admin.do("POST", "/api/admin/users", map[string]any{"username": "frank", "password": "password1", "quota_mb": 5})
	expectStatus(t, res, http.StatusCreated)
	var frank User
	res.json(t, &frank)
	expectStatus(t, admin.do("POST", "/api/admin/users", map[string]any{"username": "FRANK", "password": "password1"}), http.StatusBadRequest)

	fc := e.login("frank", "password1")
	fc.upload("f.txt", []byte("12345"), "")
	var rows []userRow
	admin.get("/api/admin/users").json(t, &rows)
	var row *userRow
	for i := range rows {
		if rows[i].Username == "frank" {
			row = &rows[i]
		}
	}
	if row == nil || row.UsedBytes != 5 || row.Files != 1 || row.QuotaBytes != 5<<20 {
		t.Fatalf("frank's row = %+v", row)
	}

	// Rename + display name; the old username stops working, password stays.
	id := itoa(frank.ID)
	expectStatus(t, admin.do("PATCH", "/api/admin/users/"+id, map[string]any{"username": "francis", "display_name": "Francis F."}), http.StatusNoContent)
	e.login("francis", "password1")
	expectStatus(t, admin.do("PATCH", "/api/admin/users/"+id, map[string]any{"username": "admin"}), http.StatusConflict)

	// Password reset.
	expectStatus(t, admin.do("PATCH", "/api/admin/users/"+id, map[string]any{"password": "brand-new-pw"}), http.StatusNoContent)
	e.login("francis", "brand-new-pw")

	// Admins can't lock themselves out.
	me, _ := e.app.store.checkPassword(testAdmin, testAdminPass)
	mid := itoa(me.ID)
	expectStatus(t, admin.do("PATCH", "/api/admin/users/"+mid, map[string]any{"is_admin": false}), http.StatusBadRequest)
	expectStatus(t, admin.do("PATCH", "/api/admin/users/"+mid, map[string]any{"disabled": true}), http.StatusBadRequest)
	expectStatus(t, admin.do("DELETE", "/api/admin/users/"+mid, nil), http.StatusBadRequest)

	// Deleting a user removes their files and blobs.
	expectStatus(t, admin.do("DELETE", "/api/admin/users/"+id, nil), http.StatusNoContent)
	if n := countBlobs(t, e.dir); n != 0 {
		t.Errorf("%d blobs left after deleting the user", n)
	}
	expectStatus(t, admin.do("DELETE", "/api/admin/users/9999", nil), http.StatusNotFound)
}

func TestSettingsAPI(t *testing.T) {
	e := newTestEnv(t)
	admin := e.adminClient()
	var got struct {
		Settings Settings `json:"settings"`
	}
	admin.get("/api/admin/settings").json(t, &got)
	s := got.Settings
	s.Providers = []OIDCProvider{{Name: "Pocket ID", Issuer: "https://id.example.com", ClientID: "cid", ClientSecret: "top-secret", ShowOnLogin: true}}
	s.TrashDays = 7
	res := admin.do("PUT", "/api/admin/settings", s)
	expectStatus(t, res, http.StatusOK)
	if e.app.settings().TrashDays != 7 {
		t.Error("settings not applied")
	}
	admin.get("/api/admin/settings").json(t, &got)
	if p := got.Settings.Providers; len(p) != 1 || p[0].ClientSecret != "" || !p[0].HasSecret {
		t.Errorf("settings API leaks or loses the secret: %+v", p)
	}

	// Saving again without the secret keeps it.
	expectStatus(t, admin.do("PUT", "/api/admin/settings", got.Settings), http.StatusOK)
	if e.app.settings().Providers[0].ClientSecret != "top-secret" {
		t.Error("client secret lost on re-save")
	}

	var opts struct {
		Providers []map[string]string `json:"providers"`
	}
	e.anon().get("/api/auth/options").json(t, &opts)
	if len(opts.Providers) != 1 || opts.Providers[0]["name"] != "Pocket ID" {
		t.Errorf("login options = %+v", opts)
	}

	bad := got.Settings
	bad.PasswordLogin, bad.Providers = false, nil
	expectStatus(t, admin.do("PUT", "/api/admin/settings", bad), http.StatusBadRequest)

	// Settings survive a restart.
	app2, err := newApp(e.app.cfg, e.app.store)
	if err != nil {
		t.Fatal(err)
	}
	if app2.settings().TrashDays != 7 || app2.settings().Providers[0].ClientSecret != "top-secret" {
		t.Error("settings not persisted")
	}
}

func TestStatsAndAudit(t *testing.T) {
	e := newTestEnv(t)
	admin := e.adminClient()
	f := admin.upload("a.txt", []byte("abc"), "")
	admin.upload("b.txt", []byte("abc"), "") // duplicate content
	admin.share("files", f.ID, nil)

	var st struct {
		Stats SiteStats `json:"stats"`
	}
	admin.get("/api/admin/stats").json(t, &st)
	if st.Stats.Files != 2 || st.Stats.LogicalBytes != 6 || st.Stats.PhysicalBytes != 3 || st.Stats.ActiveShares != 1 {
		t.Errorf("stats = %+v", st.Stats)
	}

	var log []AuditEntry
	admin.get("/api/admin/audit?action=file.upload").json(t, &log)
	if len(log) != 2 {
		t.Errorf("upload audit entries = %d", len(log))
	}
	admin.get("/api/admin/audit?user=admin").json(t, &log)
	if len(log) < 4 { // login, 2 uploads, share
		t.Errorf("admin's audit entries = %d", len(log))
	}
}

func TestVersionEndpoint(t *testing.T) {
	e := newTestEnv(t)
	res := e.anon().get("/version")
	expectStatus(t, res, http.StatusOK)
	if res.str() != version {
		t.Errorf("/version = %q", res.str())
	}
	expectStatus(t, e.anon().get("/healthz"), http.StatusOK)
}
