package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
)

// Settings are edited by admins in the app and stored in the database.
// Environment variables only seed them on first start.
type Settings struct {
	PublicURL      string         `json:"public_url"`
	TrustedProxies string         `json:"trusted_proxies"` // reverse proxies whose X-Forwarded-For is believed
	PasswordLogin  bool           `json:"password_login"`
	Providers      []OIDCProvider `json:"providers"`
	ForwardAuth    ForwardAuth    `json:"forward_auth"`
	MaxUploadMB    int64          `json:"max_upload_mb"`
	DefaultQuotaMB int64          `json:"default_quota_mb"`
	TrashDays      int            `json:"trash_days"`
	MaxVersions    int            `json:"max_versions"`
	AuditDays      int            `json:"audit_days"`
	ClamAV         ClamAV         `json:"clamav"`
	SMTP           SMTP           `json:"smtp"`
	Libraries      []Library      `json:"libraries"`
	Backup         BackupSettings `json:"backup"`
}

type OIDCProvider struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Issuer       string `json:"issuer"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret,omitempty"`
	HasSecret    bool   `json:"has_secret"`
	Scopes       string `json:"scopes"`
	AutoCreate   bool   `json:"auto_create"`
	ShowOnLogin  bool   `json:"show_on_login"`
	AdminGroups  string `json:"admin_groups"`
	// MatchAccounts links a first sign-in to an existing account with the
	// same username or unverified email. Only safe when people can't choose
	// those themselves at the provider.
	MatchAccounts bool `json:"match_accounts"`
}

type ForwardAuth struct {
	Enabled        bool   `json:"enabled"`
	Header         string `json:"header"`
	TrustedProxies string `json:"trusted_proxies"`
	AdminGroups    string `json:"admin_groups"`
	LogoutURL      string `json:"logout_url"`
}

type ClamAV struct {
	Enabled    bool   `json:"enabled"`
	Address    string `json:"address"`
	OnInfected string `json:"on_infected"` // "block" or "delete"
}

// settingsCache holds the live settings plus values derived from them.
type settingsCache struct {
	mu      sync.RWMutex
	s       Settings
	trusted []*net.IPNet // may sign people in with a header
	proxies []*net.IPNet // may say who the client is: trusted plus TrustedProxies
}

func (a *App) settings() Settings {
	a.sc.mu.RLock()
	defer a.sc.mu.RUnlock()
	s := a.sc.s
	s.Providers = append([]OIDCProvider(nil), s.Providers...)
	if os.Getenv("FORCE_PASSWORD_LOGIN") == "true" {
		s.PasswordLogin = true
	}
	return s
}

func (s Settings) maxUploadBytes() int64 { return s.MaxUploadMB << 20 }

func parseCIDRs(list string) ([]*net.IPNet, error) {
	var out []*net.IPNet
	for _, c := range strings.Split(list, ",") {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if !strings.Contains(c, "/") {
			if strings.Contains(c, ":") {
				c += "/128"
			} else {
				c += "/32"
			}
		}
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			return nil, fmt.Errorf("%q is not an IP address or CIDR range", c)
		}
		out = append(out, n)
	}
	return out, nil
}

// defaultSettings seeds settings from the environment (older installs were
// configured that way) the first time the app starts.
func defaultSettings(cfg Config) Settings {
	s := Settings{
		PublicURL:      cfg.PublicURL,
		TrustedProxies: cfg.TrustedProxies,
		PasswordLogin:  !cfg.DisableLocalLogin,
		Providers:      []OIDCProvider{},
		Libraries:      []Library{},
		Backup:         BackupSettings{Keep: 7, IntervalHours: 24, CheckDays: 7},
		MaxUploadMB:    cfg.MaxUploadBytes >> 20,
		TrashDays:      cfg.TrashDays,
		MaxVersions:    10,
		AuditDays:      90,
		ClamAV:         ClamAV{Address: "clamav:3310", OnInfected: "block"},
		SMTP:           SMTP{Port: 587, Security: "starttls"},
	}
	if cfg.ProxyHeader != "" {
		s.ForwardAuth = ForwardAuth{Enabled: true, Header: cfg.ProxyHeader, TrustedProxies: cfg.TrustedProxies,
			AdminGroups: cfg.ProxyAdminGroups, LogoutURL: cfg.ProxyLogoutURL}
	} else {
		s.ForwardAuth.Header = "Remote-User"
	}
	return s
}

func (a *App) loadSettings() error {
	s := defaultSettings(a.cfg)
	raw, err := a.store.getSetting("config")
	if err != nil {
		return err
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			return fmt.Errorf("settings: %w", err)
		}
	} else if err := a.store.setSetting("config", mustJSON(s)); err != nil {
		return err
	}
	return a.applySettings(s)
}

func (a *App) applySettings(s Settings) error {
	var trusted []*net.IPNet
	if s.ForwardAuth.Enabled {
		var err error
		if trusted, err = parseCIDRs(s.ForwardAuth.TrustedProxies); err != nil {
			return err
		}
		if len(trusted) == 0 {
			log.Printf("warning: header SSO is on but no trusted proxies are set; it stays inactive")
		}
	}
	proxies, err := parseCIDRs(s.TrustedProxies)
	if err != nil {
		return err
	}
	proxies = append(proxies, trusted...)
	if s.Providers == nil {
		s.Providers = []OIDCProvider{}
	}
	a.sc.mu.Lock()
	a.sc.s, a.sc.trusted, a.sc.proxies = s, trusted, proxies
	a.sc.mu.Unlock()
	a.oidc.reset()
	return nil
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// validate checks admin input and fills in kept secrets from the old settings.
func (s *Settings) validate(old Settings) error {
	s.PublicURL = strings.TrimRight(strings.TrimSpace(s.PublicURL), "/")
	if s.PublicURL != "" {
		u, err := url.Parse(s.PublicURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return errors.New("public URL must look like https://files.example.com")
		}
	}
	s.TrustedProxies = strings.TrimSpace(s.TrustedProxies)
	if _, err := parseCIDRs(s.TrustedProxies); err != nil {
		return fmt.Errorf("reverse proxy addresses: %w", err)
	}
	if s.MaxUploadMB < 0 || s.DefaultQuotaMB < 0 || s.TrashDays < 0 || s.MaxVersions < 0 || s.AuditDays < 0 {
		return errors.New("numbers can't be negative")
	}
	seen := map[string]bool{}
	for i := range s.Providers {
		p := &s.Providers[i]
		p.Name, p.Issuer, p.ClientID = strings.TrimSpace(p.Name), strings.TrimRight(strings.TrimSpace(p.Issuer), "/"), strings.TrimSpace(p.ClientID)
		if p.ID == "" {
			p.ID = strings.ToLower(randomToken(6))
		}
		if seen[p.ID] {
			return errors.New("duplicate provider id")
		}
		seen[p.ID] = true
		if p.Name == "" || p.ClientID == "" {
			return errors.New("each sign-in provider needs a name and a client ID")
		}
		if u, err := url.Parse(p.Issuer); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("%s: issuer URL must look like https://auth.example.com", p.Name)
		}
		if p.ClientSecret == "" {
			for _, o := range old.Providers {
				if o.ID == p.ID {
					p.ClientSecret = o.ClientSecret
				}
			}
		}
		if p.ClientSecret == "" {
			return fmt.Errorf("%s: client secret is required", p.Name)
		}
	}
	if s.ForwardAuth.Enabled {
		if strings.TrimSpace(s.ForwardAuth.Header) == "" {
			return errors.New("header SSO needs a header name, usually Remote-User")
		}
		nets, err := parseCIDRs(s.ForwardAuth.TrustedProxies)
		if err != nil {
			return err
		}
		if len(nets) == 0 {
			return errors.New("header SSO needs at least one trusted proxy IP or range")
		}
	}
	if !s.PasswordLogin && len(s.Providers) == 0 && !s.ForwardAuth.Enabled {
		return errors.New("you can't turn off password sign-in without another way to sign in")
	}
	if s.ClamAV.Enabled && strings.TrimSpace(s.ClamAV.Address) == "" {
		return errors.New("malware scanning needs the clamd address, e.g. clamav:3310")
	}
	if s.ClamAV.OnInfected != "delete" {
		s.ClamAV.OnInfected = "block"
	}
	return s.SMTP.validate(old.SMTP)
}

// redacted returns settings safe to send to the browser.
func (s Settings) redacted() Settings {
	out := s
	out.Providers = make([]OIDCProvider, len(s.Providers))
	for i, p := range s.Providers {
		p.HasSecret = p.ClientSecret != ""
		p.ClientSecret = ""
		out.Providers[i] = p
	}
	out.SMTP.HasPassword = s.SMTP.Password != ""
	out.SMTP.Password = ""
	out.Backup.S3.HasSecret = s.Backup.S3.SecretKey != ""
	out.Backup.S3.SecretKey = ""
	return out
}

// baseURL is the externally visible origin, used for OIDC redirects.
func (a *App) baseURL(r *http.Request) string {
	if u := a.settings().PublicURL; u != "" {
		return u
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// ---------- admin endpoints ----------

func (a *App) admin(next func(http.ResponseWriter, *http.Request, *User)) http.HandlerFunc {
	return a.auth(func(w http.ResponseWriter, r *http.Request, u *User) {
		if !u.IsAdmin {
			httpError(w, http.StatusForbidden, "admins only")
			return
		}
		next(w, r, u)
	})
}

func (a *App) handleGetSettings(w http.ResponseWriter, r *http.Request, u *User) {
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":       a.settings().redacted(),
		"redirect_uri":   a.baseURL(r) + "/auth/oidc/callback",
		"your_ip":        peerIP(r),
		"client_ip":      clientIP(r),
		"unknown_proxy":  r.Header.Get("X-Forwarded-For") != "" && clientIP(r) == peerIP(r),
		"force_password": os.Getenv("FORCE_PASSWORD_LOGIN") == "true",
		"library_root":   a.cfg.LibraryRoot,
		"library_dirs":   a.libraryDirs(),
	})
}

func (a *App) handlePutSettings(w http.ResponseWriter, r *http.Request, u *User) {
	var s Settings
	if err := decodeJSON(r, &s); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	old := a.settings()
	if err := s.validate(old); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.Libraries == nil {
		s.Libraries = []Library{}
	}
	if err := a.validateLibraries(s.Libraries); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s3 := &s.Backup.S3; s3.SecretKey == "" && s3.AccessKey == old.Backup.S3.AccessKey && s3.Endpoint == old.Backup.S3.Endpoint {
		s3.SecretKey = old.Backup.S3.SecretKey // left blank in the form: keep the saved one
	}
	s.Backup.S3.HasSecret = false
	if err := s.Backup.S3.validate(); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.Backup.S3.Enabled && s.Backup.S3.SecretKey == "" {
		httpError(w, http.StatusBadRequest, "S3: the secret key is required")
		return
	}
	if err := s.Backup.validate(a.cfg.DataDir); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.store.setSetting("config", mustJSON(s)); err != nil {
		serverError(w, err)
		return
	}
	if err := a.applySettings(s); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	a.audit(r, u, "settings.update", "", "")
	writeJSON(w, http.StatusOK, s.redacted())
}

// handleAuthOptions tells the login page which sign-in methods to show.
func (a *App) handleAuthOptions(w http.ResponseWriter, r *http.Request) {
	s := a.settings()
	providers := []map[string]string{}
	for _, p := range s.Providers {
		if p.ShowOnLogin {
			providers = append(providers, map[string]string{"id": p.ID, "name": p.Name})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"password_login": s.PasswordLogin, "providers": providers})
}
