package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// Native OpenID Connect sign-in. Works with Tinyauth's OIDC server, Pocket ID,
// Authentik, Authelia, Keycloak, Google and others. Providers are configured
// by admins in Settings.

type oidcCache struct {
	mu        sync.Mutex
	providers map[string]*oidc.Provider
}

func (c *oidcCache) reset() {
	c.mu.Lock()
	c.providers = map[string]*oidc.Provider{}
	c.mu.Unlock()
}

func (c *oidcCache) get(ctx context.Context, issuer string) (*oidc.Provider, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := c.providers[issuer]; p != nil {
		return p, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, err
	}
	c.providers[issuer] = p
	return p, nil
}

func (a *App) findProvider(id string) *OIDCProvider {
	for _, p := range a.settings().Providers {
		if p.ID == id {
			return &p
		}
	}
	return nil
}

func (a *App) oauthConfig(r *http.Request, p *OIDCProvider, op *oidc.Provider) *oauth2.Config {
	scopes := []string{oidc.ScopeOpenID, "profile", "email"}
	for _, s := range strings.FieldsFunc(p.Scopes, func(r rune) bool { return r == ',' || r == ' ' }) {
		scopes = append(scopes, s)
	}
	return &oauth2.Config{ClientID: p.ClientID, ClientSecret: p.ClientSecret, Endpoint: op.Endpoint(),
		RedirectURL: a.baseURL(r) + "/auth/oidc/callback", Scopes: scopes}
}

// oidcState travels in a signed, short-lived cookie between login and callback.
type oidcState struct {
	Provider string `json:"p"`
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Expires  int64  `json:"e"`
}

const oidcCookie = "rv_oidc"

func (a *App) sign(b []byte) string {
	m := hmac.New(sha256.New, a.secret)
	m.Write(b)
	return base64.RawURLEncoding.EncodeToString(b) + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (a *App) unsign(v string) ([]byte, bool) {
	i := strings.LastIndexByte(v, '.')
	if i < 0 {
		return nil, false
	}
	b, err := base64.RawURLEncoding.DecodeString(v[:i])
	if err != nil {
		return nil, false
	}
	return b, hmac.Equal([]byte(a.sign(b)), []byte(v))
}

func loginError(w http.ResponseWriter, r *http.Request, msg string) {
	http.Redirect(w, r, "/?login_error="+url.QueryEscape(msg), http.StatusSeeOther)
}

func (a *App) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	p := a.findProvider(r.PathValue("id"))
	if p == nil {
		loginError(w, r, "That sign-in provider no longer exists.")
		return
	}
	op, err := a.oidc.get(r.Context(), p.Issuer)
	if err != nil {
		log.Printf("oidc %s discovery: %v", p.Name, err)
		loginError(w, r, "Couldn't reach "+p.Name+". Check the issuer URL in Settings.")
		return
	}
	st := oidcState{Provider: p.ID, State: randomToken(16), Nonce: randomToken(16), Verifier: oauth2.GenerateVerifier(),
		Expires: time.Now().Add(10 * time.Minute).Unix()}
	b, _ := json.Marshal(st)
	http.SetCookie(w, &http.Cookie{Name: oidcCookie, Value: a.sign(b), Path: "/auth/oidc/", HttpOnly: true,
		Secure: a.cfg.SecureCookies, SameSite: http.SameSiteLaxMode, MaxAge: 600})
	u := a.oauthConfig(r, p, op).AuthCodeURL(st.State, oidc.Nonce(st.Nonce), oauth2.S256ChallengeOption(st.Verifier))
	http.Redirect(w, r, u, http.StatusFound)
}

func (a *App) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie(oidcCookie)
	if err != nil {
		loginError(w, r, "Sign-in expired. Please try again.")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: oidcCookie, Value: "", Path: "/auth/oidc/", MaxAge: -1})
	raw, ok := a.unsign(c.Value)
	var st oidcState
	if !ok || json.Unmarshal(raw, &st) != nil || st.Expires < now() || r.URL.Query().Get("state") != st.State {
		loginError(w, r, "Sign-in expired. Please try again.")
		return
	}
	if e := r.URL.Query().Get("error"); e != "" {
		loginError(w, r, "Sign-in was cancelled or refused ("+e+").")
		return
	}
	p := a.findProvider(st.Provider)
	if p == nil {
		loginError(w, r, "That sign-in provider no longer exists.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	op, err := a.oidc.get(ctx, p.Issuer)
	if err != nil {
		loginError(w, r, "Couldn't reach "+p.Name+".")
		return
	}
	conf := a.oauthConfig(r, p, op)
	tok, err := conf.Exchange(ctx, r.URL.Query().Get("code"), oauth2.VerifierOption(st.Verifier))
	if err != nil {
		log.Printf("oidc %s exchange: %v", p.Name, err)
		loginError(w, r, p.Name+" rejected the sign-in. Check the client ID, secret and redirect URI.")
		return
	}
	rawID, _ := tok.Extra("id_token").(string)
	idt, err := op.Verifier(&oidc.Config{ClientID: p.ClientID}).Verify(ctx, rawID)
	if err != nil || idt.Nonce != st.Nonce {
		log.Printf("oidc %s verify: %v", p.Name, err)
		loginError(w, r, "Couldn't verify the sign-in from "+p.Name+".")
		return
	}
	var cl struct {
		Sub      string   `json:"sub"`
		Username string   `json:"preferred_username"`
		Email    string   `json:"email"`
		Verified any      `json:"email_verified"` // some providers send "true" as text
		Name     string   `json:"name"`
		Groups   []string `json:"groups"`
	}
	idt.Claims(&cl)
	verified := cl.Verified == true || cl.Verified == "true"
	if cl.Username == "" || cl.Email == "" {
		// Some providers only put profile claims in userinfo.
		if ui, err := op.UserInfo(ctx, oauth2.StaticTokenSource(tok)); err == nil {
			var more struct {
				Username string   `json:"preferred_username"`
				Name     string   `json:"name"`
				Groups   []string `json:"groups"`
			}
			ui.Claims(&more)
			if cl.Username == "" {
				cl.Username = more.Username
			}
			if cl.Email == "" {
				cl.Email, verified = ui.Email, ui.EmailVerified
			}
			if cl.Name == "" {
				cl.Name = more.Name
			}
			if len(cl.Groups) == 0 {
				cl.Groups = more.Groups
			}
		}
	}
	admin := false
	adminGroups := splitSet(p.AdminGroups)
	for _, g := range cl.Groups {
		if adminGroups[strings.ToLower(g)] {
			admin = true
		}
	}
	user, err := a.store.resolveOIDCUser(oidcIdentity{Provider: p.ID, Subject: cl.Sub, Username: cl.Username, Email: cl.Email,
		Name: cl.Name, EmailVerified: verified, Admin: admin}, p.AutoCreate, p.MatchAccounts)
	if errors.Is(err, errNotLinked) {
		a.auditAs(r, 0, cl.Username, "login.denied", p.Name, "an account with this username or email exists but isn't linked")
		loginError(w, r, "An account with your username or email already exists, but "+p.Name+" doesn't confirm that it's yours. Ask an admin to turn on \"Match existing accounts\" for "+p.Name+" in Settings.")
		return
	}
	if errors.Is(err, errNoAccount) {
		a.auditAs(r, 0, cl.Username, "login.denied", p.Name, "no matching account")
		loginError(w, r, "There's no RaccVault account for "+firstNonEmpty(cl.Email, cl.Username)+". Ask an admin to add you.")
		return
	}
	if errors.Is(err, errDisabled) {
		loginError(w, r, "Your account is disabled.")
		return
	}
	if err != nil {
		log.Printf("oidc %s user: %v", p.Name, err)
		loginError(w, r, "Sign-in failed. Check the server log.")
		return
	}
	if err := a.startSession(w, user); err != nil {
		loginError(w, r, "Sign-in failed. Check the server log.")
		return
	}
	a.auditAs(r, user.ID, user.Username, "login", p.Name, "")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
