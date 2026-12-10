package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestLoginAndSession(t *testing.T) {
	e := newTestEnv(t)
	c := e.anon()

	expectStatus(t, c.get("/api/me"), http.StatusUnauthorized)

	res := c.do("POST", "/api/login", map[string]string{"username": "admin", "password": "wrong"})
	expectStatus(t, res, http.StatusUnauthorized)

	// Usernames are case-insensitive.
	res = c.do("POST", "/api/login", map[string]string{"username": "ADMIN", "password": testAdminPass})
	expectStatus(t, res, http.StatusOK)
	var cookie *http.Cookie
	for _, ck := range res.Cookies() {
		if ck.Name == sessionCookie {
			cookie = ck
		}
	}
	if cookie == nil || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("session cookie missing or not hardened: %+v", cookie)
	}

	var me struct {
		User User `json:"user"`
	}
	res = c.get("/api/me")
	expectStatus(t, res, http.StatusOK)
	res.json(t, &me)
	if me.User.Username != "admin" || !me.User.IsAdmin {
		t.Errorf("me = %+v", me.User)
	}

	expectStatus(t, c.do("POST", "/api/logout", nil), http.StatusNoContent)
	expectStatus(t, c.get("/api/me"), http.StatusUnauthorized)

	// The old token is dead on the server, not just dropped by the browser.
	replay := e.anon()
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/me", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie.Value})
	r2, err := replay.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusUnauthorized {
		t.Errorf("replayed session after logout: %d", r2.StatusCode)
	}
}

func TestLoginFailuresAreAudited(t *testing.T) {
	e := newTestEnv(t)
	e.anon().do("POST", "/api/login", map[string]string{"username": "mallory", "password": "x"})
	entries, err := e.app.store.listAudit(0, "login.failed", "", 10)
	if err != nil || len(entries) != 1 || entries[0].Username != "mallory" {
		t.Fatalf("audit = %+v, %v", entries, err)
	}
}

func TestLoginRateLimit(t *testing.T) {
	e := newTestEnv(t)
	c := e.anon()
	got429 := false
	for i := 0; i < 12; i++ {
		res := c.do("POST", "/api/login", map[string]string{"username": "admin", "password": "nope"})
		if res.StatusCode == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("12 bad logins in a row were never rate limited")
	}
}

func TestCSRFHeaderRequired(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	res := c.request("POST", "/api/folders", strings.NewReader(`{"name":"x"}`), map[string]string{"X-Requested-With": ""})
	expectStatus(t, res, http.StatusForbidden)
	res = c.request("POST", "/api/login", strings.NewReader(`{"username":"admin","password":"x"}`), map[string]string{"X-Requested-With": ""})
	expectStatus(t, res, http.StatusForbidden)
	// GETs don't need it.
	expectStatus(t, c.request("GET", "/api/me", nil, map[string]string{"X-Requested-With": ""}), http.StatusOK)
}

func TestSecurityHeaders(t *testing.T) {
	e := newTestEnv(t)
	res := e.anon().get("/")
	expectStatus(t, res, http.StatusOK)
	for _, h := range []string{"X-Content-Type-Options", "X-Frame-Options", "Content-Security-Policy", "Referrer-Policy"} {
		if res.Header.Get(h) == "" {
			t.Errorf("missing %s", h)
		}
	}
}

func TestDisabledUserCannotSignIn(t *testing.T) {
	e := newTestEnv(t)
	bob := e.newUser("bob")
	admin := e.adminClient()
	u, _ := e.app.store.checkPassword("bob", "bob-password")
	expectStatus(t, admin.do("PATCH", "/api/admin/users/"+itoa(u.ID), map[string]any{"disabled": true}), http.StatusNoContent)

	// Existing session stops working immediately.
	expectStatus(t, bob.get("/api/me"), http.StatusUnauthorized)
	res := e.anon().do("POST", "/api/login", map[string]string{"username": "bob", "password": "bob-password"})
	expectStatus(t, res, http.StatusUnauthorized)
}

func TestPasswordLoginCanBeTurnedOff(t *testing.T) {
	e := newTestEnv(t)
	s := e.app.settings()
	s.PasswordLogin = false
	s.ForwardAuth = ForwardAuth{Enabled: true, Header: "Remote-User", TrustedProxies: "10.9.9.9"}
	if err := e.app.applySettings(s); err != nil {
		t.Fatal(err)
	}
	res := e.anon().do("POST", "/api/login", map[string]string{"username": "admin", "password": testAdminPass})
	expectStatus(t, res, http.StatusForbidden)

	var opts struct {
		PasswordLogin bool `json:"password_login"`
	}
	e.anon().get("/api/auth/options").json(t, &opts)
	if opts.PasswordLogin {
		t.Error("auth options still advertise password login")
	}

	// The emergency override wins.
	t.Setenv("FORCE_PASSWORD_LOGIN", "true")
	e.login(testAdmin, testAdminPass)
}

func TestForwardAuth(t *testing.T) {
	e := newTestEnv(t)
	s := e.app.settings()
	s.ForwardAuth = ForwardAuth{Enabled: true, Header: "Remote-User", TrustedProxies: "127.0.0.1", AdminGroups: "admins"}
	if err := e.app.applySettings(s); err != nil {
		t.Fatal(err)
	}
	c := e.anon()
	res := c.request("GET", "/api/me", nil, map[string]string{"Remote-User": "carol", "Remote-Email": "carol@example.com", "Remote-Groups": "users, Admins"})
	expectStatus(t, res, http.StatusOK)
	var me struct {
		User User `json:"user"`
	}
	res.json(t, &me)
	if me.User.Username != "carol" || me.User.AuthSource != "proxy" || !me.User.IsAdmin || me.User.Email != "carol@example.com" {
		t.Errorf("proxy user = %+v", me.User)
	}

	// The header is ignored when the request doesn't come from a trusted proxy.
	s.ForwardAuth.TrustedProxies = "10.1.2.3"
	if err := e.app.applySettings(s); err != nil {
		t.Fatal(err)
	}
	res = e.anon().request("GET", "/api/me", nil, map[string]string{"Remote-User": "admin"})
	expectStatus(t, res, http.StatusUnauthorized)
}

func TestEnsureAdminResetsRenamedAdmin(t *testing.T) {
	e := newTestEnv(t)
	admin := e.adminClient()
	u, _ := e.app.store.checkPassword(testAdmin, testAdminPass)
	expectStatus(t, admin.do("PATCH", "/api/admin/users/"+itoa(u.ID), map[string]any{"username": "boss"}), http.StatusNoContent)

	// Restart with ADMIN_PASSWORD set: the renamed admin gets the new
	// password and no second "admin" account appears.
	if err := e.app.store.ensureAdmin(testAdmin, "new-password-1"); err != nil {
		t.Fatal(err)
	}
	e.login("boss", "new-password-1")
	users, _ := e.app.store.listUsers()
	if len(users) != 1 || users[0].Username != "boss" {
		t.Errorf("users after restart = %v", users)
	}
}
