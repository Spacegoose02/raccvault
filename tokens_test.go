package main

import (
	"net/http"
	"strings"
	"testing"
)

// tokenClient sends requests with only a bearer token: no cookies, no CSRF header.
func (e *testEnv) tokenClient(token string) *client {
	c := e.anon()
	c.bearer = token
	return c
}

func TestAPITokens(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("kim")
	res := c.do("POST", "/api/tokens", map[string]any{"name": "backup script"})
	expectStatus(t, res, http.StatusCreated)
	var tok APIToken
	res.json(t, &tok)
	if !strings.HasPrefix(tok.Token, "rv_") || len(tok.Token) < 40 {
		t.Fatalf("token = %q", tok.Token)
	}
	tc := e.tokenClient(tok.Token)
	f := tc.upload("via-token.txt", []byte("hello"), "")
	if r := tc.get("/api/files/" + f.ID + "/download"); string(r.body) != "hello" {
		t.Error("download with token failed")
	}
	// The secret is shown once; the list never includes it.
	var list []APIToken
	c.get("/api/tokens").json(t, &list)
	if len(list) != 1 || list[0].Token != "" || list[0].LastUsedAt == nil {
		t.Errorf("list = %+v", list)
	}
	// Tokens can't mint more tokens.
	expectStatus(t, tc.do("POST", "/api/tokens", map[string]any{"name": "x"}), http.StatusForbidden)
	// Other users can't revoke it; the owner can.
	expectStatus(t, e.newUser("lee").do("DELETE", "/api/tokens/"+tok.ID, nil), http.StatusNotFound)
	expectStatus(t, c.do("DELETE", "/api/tokens/"+tok.ID, nil), http.StatusNoContent)
	expectStatus(t, tc.get("/api/me"), http.StatusUnauthorized)
	expectStatus(t, e.tokenClient("rv_bogus").get("/api/me"), http.StatusUnauthorized)
}

func TestReadOnlyAndExpiredTokens(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	var ro APIToken
	c.do("POST", "/api/tokens", map[string]any{"name": "monitor", "read_only": true}).json(t, &ro)
	tc := e.tokenClient(ro.Token)
	expectStatus(t, tc.get("/api/browse"), http.StatusOK)
	expectStatus(t, tc.do("POST", "/api/folders", map[string]any{"name": "x"}), http.StatusForbidden)

	var exp APIToken
	c.do("POST", "/api/tokens", map[string]any{"name": "short", "expires_in_days": 1}).json(t, &exp)
	e.app.store.db.Exec(`UPDATE api_tokens SET expires_at=? WHERE id=?`, now()-1, exp.ID)
	expectStatus(t, e.tokenClient(exp.Token).get("/api/me"), http.StatusUnauthorized)

	// Disabled users' tokens stop working.
	k := e.newUser("kim")
	var kt APIToken
	k.do("POST", "/api/tokens", map[string]any{"name": "k"}).json(t, &kt)
	u, _ := e.app.store.checkPassword("kim", "kim-password")
	c.do("PATCH", "/api/admin/users/"+itoa(u.ID), map[string]any{"disabled": true})
	expectStatus(t, e.tokenClient(kt.Token).get("/api/me"), http.StatusUnauthorized)
}
