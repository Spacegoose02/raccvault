package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type App struct {
	cfg       Config
	store     *Store
	secret    []byte
	tmpl      *template.Template
	limiter   *rateLimiter
	uploadMu  sync.Map // upload id -> *sync.Mutex
	trusted   []*net.IPNet
	adminSet  map[string]bool
	adminGrps map[string]bool
}

func newApp(cfg Config, store *Store) (*App, error) {
	secret, err := store.secret()
	if err != nil {
		return nil, err
	}
	tmpl, err := template.New("").Funcs(template.FuncMap{
		"humanSize": humanSize,
		"deref": func(p *int64) int64 {
			if p == nil {
				return 0
			}
			return *p
		},
		"fmtTime": func(t *int64) string {
			if t == nil {
				return ""
			}
			return time.Unix(*t, 0).UTC().Format("2 Jan 2006 15:04 UTC")
		},
	}).ParseFS(webFS, "web/*.html")
	if err != nil {
		return nil, err
	}
	a := &App{cfg: cfg, store: store, secret: secret, tmpl: tmpl, limiter: newRateLimiter(10, time.Minute),
		adminSet: splitSet(cfg.ProxyAdmins), adminGrps: splitSet(cfg.ProxyAdminGroups)}
	if cfg.ProxyHeader != "" {
		for _, c := range strings.Split(cfg.TrustedProxies, ",") {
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
				return nil, errors.New("bad TRUSTED_PROXIES entry " + c)
			}
			a.trusted = append(a.trusted, n)
		}
		if len(a.trusted) == 0 {
			return nil, errors.New("AUTH_PROXY_HEADER is set but TRUSTED_PROXIES is empty; set it to your reverse proxy's IP or subnet")
		}
		log.Printf("forward-auth enabled: header %q from %s", cfg.ProxyHeader, cfg.TrustedProxies)
	}
	return a, nil
}

func splitSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			m[strings.ToLower(v)] = true
		}
	}
	return m
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func (a *App) filePath(id string) string { return filepath.Join(a.cfg.DataDir, "files", id) }
func (a *App) partPath(id string) string { return filepath.Join(a.cfg.DataDir, "tmp", "upload-"+id) }

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web/static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /{$}", a.serveIndex)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })

	mux.HandleFunc("POST /api/login", a.handleLogin)
	mux.HandleFunc("POST /api/logout", a.handleLogout)
	mux.HandleFunc("GET /api/me", a.auth(a.handleMe))

	mux.HandleFunc("GET /api/browse", a.auth(a.handleBrowse))
	mux.HandleFunc("GET /api/folders", a.auth(a.handleAllFolders))
	mux.HandleFunc("POST /api/folders", a.auth(a.handleCreateFolder))
	mux.HandleFunc("PATCH /api/folders/{id}", a.auth(a.handleUpdateFolder))
	mux.HandleFunc("DELETE /api/folders/{id}", a.auth(a.handleTrashFolder))
	mux.HandleFunc("GET /api/folders/{id}/zip", a.auth(a.handleOwnerZip))
	mux.HandleFunc("POST /api/folders/{id}/shares", a.auth(a.handleCreateShare))

	mux.HandleFunc("POST /api/files", a.auth(a.handleUpload))
	mux.HandleFunc("PATCH /api/files/{id}", a.auth(a.handleUpdateFile))
	mux.HandleFunc("GET /api/files/{id}/download", a.auth(a.handleOwnerDownload))
	mux.HandleFunc("GET /api/files/{id}/preview", a.auth(a.handleOwnerPreview))
	mux.HandleFunc("DELETE /api/files/{id}", a.auth(a.handleTrashFile))
	mux.HandleFunc("POST /api/files/{id}/shares", a.auth(a.handleCreateShare))
	mux.HandleFunc("DELETE /api/shares/{id}", a.auth(a.handleDeleteShare))

	mux.HandleFunc("POST /api/uploads", a.auth(a.handleOwnerCreateUpload))
	mux.HandleFunc("HEAD /api/uploads/{id}", a.auth(a.handleOwnerUploadStatus))
	mux.HandleFunc("PATCH /api/uploads/{id}", a.auth(a.handleOwnerUploadChunk))
	mux.HandleFunc("DELETE /api/uploads/{id}", a.auth(a.handleOwnerCancelUpload))

	mux.HandleFunc("GET /api/trash", a.auth(a.handleListTrash))
	mux.HandleFunc("POST /api/trash/restore", a.auth(a.handleRestore))
	mux.HandleFunc("POST /api/trash/purge", a.auth(a.handlePurge))

	mux.HandleFunc("GET /api/requests", a.auth(a.handleListRequests))
	mux.HandleFunc("POST /api/requests", a.auth(a.handleCreateRequest))
	mux.HandleFunc("DELETE /api/requests/{id}", a.auth(a.handleDeleteRequest))

	// Public share links
	mux.HandleFunc("GET /s/{token}", a.handleSharePage)
	mux.HandleFunc("POST /s/{token}", a.handleShareUnlock)
	mux.HandleFunc("GET /s/{token}/download", a.handleShareDownload)
	mux.HandleFunc("GET /s/{token}/preview", a.handleSharePreview)
	mux.HandleFunc("GET /s/{token}/f/{fileID}", a.handleShareDownload)
	mux.HandleFunc("GET /s/{token}/p/{fileID}", a.handleSharePreview)
	mux.HandleFunc("GET /s/{token}/zip", a.handleShareZip)

	// Public file request links
	mux.HandleFunc("GET /r/{token}", a.handleRequestPage)
	mux.HandleFunc("POST /r/{token}/uploads", a.handleRequestCreateUpload)
	mux.HandleFunc("HEAD /r/{token}/uploads/{id}", a.handleRequestUploadStatus)
	mux.HandleFunc("PATCH /r/{token}/uploads/{id}", a.handleRequestUploadChunk)
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob:; media-src 'self'; style-src 'self'; script-src 'self'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

func (a *App) serveIndex(w http.ResponseWriter, r *http.Request) {
	b, _ := webFS.ReadFile("web/index.html")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(b)
}

func (a *App) render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := a.tmpl.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("render %s: %v", name, err)
	}
}

// ---------- helpers ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func httpError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func serverError(w http.ResponseWriter, err error) {
	log.Printf("error: %v", err)
	httpError(w, http.StatusInternalServerError, "internal error")
}

func decodeJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(v)
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func humanSize(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	f := float64(n)
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if i == 0 {
		return strconv.FormatInt(n, 10) + " B"
	}
	return strconv.FormatFloat(f, 'f', 1, 64) + " " + units[i]
}

// parseHours turns "hours from now" into a unix time; 0 means never.
func parseHours(h float64) (*int64, error) {
	if h == 0 {
		return nil, nil
	}
	if h < 0 || h > 24*365*10 {
		return nil, errors.New("invalid hours")
	}
	t := time.Now().Add(time.Duration(h * float64(time.Hour))).Unix()
	return &t, nil
}

// ---------- auth ----------

const sessionCookie = "rv_session"

func (a *App) fromTrustedProxy(r *http.Request) bool {
	ip := net.ParseIP(clientIP(r))
	if ip == nil {
		return false
	}
	for _, n := range a.trusted {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// currentUser resolves the caller from forward-auth headers (when enabled and
// coming from a trusted proxy) or from the session cookie.
func (a *App) currentUser(r *http.Request) (*User, error) {
	if a.cfg.ProxyHeader != "" && a.fromTrustedProxy(r) {
		if name := strings.TrimSpace(r.Header.Get(a.cfg.ProxyHeader)); name != "" {
			admin := a.adminSet[strings.ToLower(name)] || strings.EqualFold(name, a.cfg.AdminUser)
			for _, g := range strings.Split(r.Header.Get("Remote-Groups"), ",") {
				if a.adminGrps[strings.ToLower(strings.TrimSpace(g))] {
					admin = true
				}
			}
			return a.store.upsertProxyUser(name, r.Header.Get("Remote-Email"), r.Header.Get("Remote-Name"), admin)
		}
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil, nil
	}
	return a.store.sessionUser(c.Value)
}

func (a *App) auth(next func(http.ResponseWriter, *http.Request, *User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// CSRF defence: state-changing API calls must carry a custom header,
		// which browsers will not send cross-origin without a CORS preflight.
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-Requested-With") != "raccvault" {
			httpError(w, http.StatusForbidden, "missing X-Requested-With header")
			return
		}
		u, err := a.currentUser(r)
		if err != nil {
			serverError(w, err)
			return
		}
		if u == nil {
			httpError(w, http.StatusUnauthorized, "not logged in")
			return
		}
		next(w, r, u)
	}
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Requested-With") != "raccvault" {
		httpError(w, http.StatusForbidden, "missing X-Requested-With header")
		return
	}
	if a.cfg.DisableLocalLogin {
		httpError(w, http.StatusForbidden, "password sign-in is disabled; sign in through SSO")
		return
	}
	if !a.limiter.allow("login:" + clientIP(r)) {
		httpError(w, http.StatusTooManyRequests, "too many attempts, try again in a minute")
		return
	}
	var body struct{ Username, Password string }
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	u, err := a.store.checkPassword(body.Username, body.Password)
	if err != nil {
		serverError(w, err)
		return
	}
	if u == nil {
		httpError(w, http.StatusUnauthorized, "wrong username or password")
		return
	}
	token, err := a.store.createSession(u.ID, a.cfg.SessionTTL)
	if err != nil {
		serverError(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", HttpOnly: true,
		Secure: a.cfg.SecureCookies, SameSite: http.SameSiteLaxMode,
		MaxAge: int(a.cfg.SessionTTL.Seconds()),
	})
	log.Printf("login: user=%s ip=%s", u.Username, clientIP(r))
	writeJSON(w, http.StatusOK, u)
}

func (a *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		a.store.deleteSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleMe(w http.ResponseWriter, r *http.Request, u *User) {
	writeJSON(w, http.StatusOK, map[string]any{
		"user": u, "public_url": a.cfg.PublicURL, "max_upload_bytes": a.cfg.MaxUploadBytes,
		"logout_url": a.cfg.ProxyLogoutURL, "chunk_bytes": a.cfg.ChunkBytes, "trash_days": a.cfg.TrashDays,
	})
}

// ---------- rate limiting ----------

type rateLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	hits   map[string][]time.Time
}

func newRateLimiter(max int, window time.Duration) *rateLimiter {
	return &rateLimiter{max: max, window: window, hits: map[string][]time.Time{}}
}

func (l *rateLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := time.Now().Add(-l.window)
	h := l.hits[key]
	i := 0
	for i < len(h) && h[i].Before(cutoff) {
		i++
	}
	h = h[i:]
	if len(h) >= l.max {
		l.hits[key] = h
		return false
	}
	l.hits[key] = append(h, time.Now())
	if len(l.hits) > 10000 { // bound memory
		for k, v := range l.hits {
			if len(v) == 0 || v[len(v)-1].Before(cutoff) {
				delete(l.hits, k)
			}
		}
	}
	return true
}
