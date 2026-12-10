package main

import (
	"net/http"
	"testing"
	"time"
)

func TestTOTPKnownVector(t *testing.T) {
	// RFC 6238 test secret "12345678901234567890", T=59s → 94287082 (8 digits) → last 6 = 287082.
	secret := b32.EncodeToString([]byte("12345678901234567890"))
	if got := totpAt(secret, 59/30); got != "287082" {
		t.Errorf("totp = %s", got)
	}
	now := time.Unix(1111111109, 0) // → 07081804 → 081804
	if step, ok := checkTOTP(secret, "081804", 0, now); !ok || step != 1111111109/30 {
		t.Error("code not accepted")
	}
	if _, ok := checkTOTP(secret, "081804", 1111111109/30, now); ok {
		t.Error("replayed code accepted")
	}
	if _, ok := checkTOTP(secret, "000000", 0, now); ok {
		t.Error("wrong code accepted")
	}
}

func enable2FA(t *testing.T, c *client) (secret string, recovery []string) {
	t.Helper()
	var setup struct{ Secret, Otpauth, QR string }
	res := c.do("POST", "/api/me/2fa/setup", nil)
	expectStatus(t, res, http.StatusOK)
	res.json(t, &setup)
	if setup.Secret == "" || len(setup.QR) < 100 {
		t.Fatalf("setup = %+v", setup)
	}
	expectStatus(t, c.do("POST", "/api/me/2fa/enable", map[string]string{"code": "123456"}), http.StatusBadRequest)
	var out struct {
		RecoveryCodes []string `json:"recovery_codes"`
	}
	res = c.do("POST", "/api/me/2fa/enable", map[string]string{"code": totpAt(setup.Secret, time.Now().Unix()/30)})
	expectStatus(t, res, http.StatusOK)
	res.json(t, &out)
	if len(out.RecoveryCodes) != 10 {
		t.Fatalf("recovery codes = %v", out.RecoveryCodes)
	}
	return setup.Secret, out.RecoveryCodes
}

func login2FA(t *testing.T, e *testEnv, user, pass string) (*client, string) {
	t.Helper()
	c := e.anon()
	res := c.do("POST", "/api/login", map[string]string{"username": user, "password": pass})
	expectStatus(t, res, http.StatusOK)
	var step struct {
		TwoFactor bool   `json:"two_factor"`
		Ticket    string `json:"ticket"`
	}
	res.json(t, &step)
	if !step.TwoFactor || step.Ticket == "" {
		t.Fatalf("login didn't ask for a code: %s", res.body)
	}
	// No session yet.
	expectStatus(t, c.get("/api/me"), http.StatusUnauthorized)
	return c, step.Ticket
}

func TestTwoFactorLogin(t *testing.T) {
	e := newTestEnv(t)
	e.app.limiter = newRateLimiter(100, time.Minute) // this test signs in many times from one address
	c := e.newUser("tess")
	secret, recovery := enable2FA(t, c)

	g, ticket := login2FA(t, e, "tess", "tess-password")
	expectStatus(t, g.do("POST", "/api/login/2fa", map[string]string{"ticket": ticket, "code": "000000"}), http.StatusUnauthorized)
	expectStatus(t, g.do("POST", "/api/login/2fa", map[string]string{"ticket": "forged.ticket", "code": "000000"}), http.StatusUnauthorized)

	// The enable step used the current code; the next valid one is a step later.
	next := totpAt(secret, time.Now().Unix()/30+1)
	expectStatus(t, g.do("POST", "/api/login/2fa", map[string]string{"ticket": ticket, "code": next}), http.StatusOK)
	expectStatus(t, g.get("/api/me"), http.StatusOK)

	// The same code can't be used twice.
	g2, ticket2 := login2FA(t, e, "tess", "tess-password")
	expectStatus(t, g2.do("POST", "/api/login/2fa", map[string]string{"ticket": ticket2, "code": next}), http.StatusUnauthorized)

	// A recovery code works once.
	expectStatus(t, g2.do("POST", "/api/login/2fa", map[string]string{"ticket": ticket2, "code": recovery[0]}), http.StatusOK)
	g3, ticket3 := login2FA(t, e, "tess", "tess-password")
	expectStatus(t, g3.do("POST", "/api/login/2fa", map[string]string{"ticket": ticket3, "code": recovery[0]}), http.StatusUnauthorized)
	var st struct {
		Enabled      bool `json:"enabled"`
		RecoveryLeft int  `json:"recovery_left"`
	}
	g2.get("/api/me/2fa").json(t, &st)
	if !st.Enabled || st.RecoveryLeft != 9 {
		t.Errorf("status = %+v", st)
	}

	// Tickets from another server secret or tampered user ids fail.
	bad := e.app.issueTicket(9999)
	expectStatus(t, g3.do("POST", "/api/login/2fa", map[string]string{"ticket": bad, "code": recovery[1]}), http.StatusUnauthorized)
}

func TestTwoFactorDisableAndAdminReset(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("uma")
	enable2FA(t, c)
	expectStatus(t, c.do("POST", "/api/me/2fa/disable", map[string]string{"password": "wrong"}), http.StatusForbidden)
	expectStatus(t, c.do("POST", "/api/me/2fa/disable", map[string]string{"password": "uma-password"}), http.StatusNoContent)
	e.login("uma", "uma-password") // plain login again

	enable2FA(t, c)
	admin := e.adminClient()
	var rows []userRow
	admin.get("/api/admin/users").json(t, &rows)
	var id int64
	for _, r := range rows {
		if r.Username == "uma" {
			id = r.ID
			if !r.TwoFactor {
				t.Error("admin list doesn't show 2FA")
			}
		}
	}
	expectStatus(t, admin.do("PATCH", "/api/admin/users/"+itoa(id), map[string]any{"reset_2fa": true}), http.StatusNoContent)
	e.login("uma", "uma-password")
}

func TestTwoFactorDoesNotAffectTokens(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("vic")
	var tok APIToken
	c.do("POST", "/api/tokens", map[string]any{"name": "sync"}).json(t, &tok)
	enable2FA(t, c)
	expectStatus(t, e.tokenClient(tok.Token).get("/api/me"), http.StatusOK)
}
