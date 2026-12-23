package main

import (
	"context"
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
	cfg      Config
	store    *Store
	secret   []byte
	tmpl     *template.Template
	limiter  *rateLimiter
	uploads  *rateLimiter // files started through request links
	uploadMu sync.Map     // upload id -> *sync.Mutex
	sc       settingsCache
	oidc     oidcCache
	work     chan struct{} // wakes background workers (scans, thumbnails)
	mail     notifier
	tools    thumbTools
	davMu    sync.Mutex
	davCache map[string]davCached
	maint    maintJob
	jobs     sync.WaitGroup
	blobs    blobGuard
	jobCtx   context.Context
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
		uploads: newRateLimiter(300, time.Minute),
		work:    make(chan struct{}, 1)}
	a.mail.delay = time.Minute
	a.oidc.reset()
	if err := a.loadSettings(); err != nil {
		return nil, err
	}
	if err := a.migrateBlobs(); err != nil {
		return nil, err
	}
	a.loadMaint()
	a.tools = findThumbTools()
	a.retryThumbs()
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

// blobPath is where file content lives: content-addressed by SHA-256, so
// identical uploads are stored once.
func (a *App) blobPath(sha string) string {
	return filepath.Join(a.cfg.DataDir, "blobs", sha[:2], sha)
}
func (a *App) partPath(id string) string { return filepath.Join(a.cfg.DataDir, "tmp", "upload-"+id) }

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web/static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	dav := a.davHandler()
	mux.Handle(davPrefix+"/", dav)
	mux.Handle(davPrefix, http.RedirectHandler(davPrefix+"/", http.StatusMovedPermanently))
	mux.HandleFunc("GET /sw.js", serveWeb("web/static/sw.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET /manifest.webmanifest", serveWeb("web/static/manifest.webmanifest", "application/manifest+json"))
	// Normally the service worker answers this; without one, just open the app.
	mux.HandleFunc("POST /share-target", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/#files", http.StatusSeeOther)
	})
	mux.HandleFunc("GET /{$}", a.serveIndex)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(version)) })

	mux.HandleFunc("GET /api/auth/options", a.handleAuthOptions)
	mux.HandleFunc("GET /auth/oidc/{id}/login", a.handleOIDCLogin)
	mux.HandleFunc("GET /auth/oidc/callback", a.handleOIDCCallback)
	mux.HandleFunc("POST /api/login", a.handleLogin)
	mux.HandleFunc("POST /api/login/2fa", a.handleLogin2FA)
	mux.HandleFunc("POST /api/logout", a.handleLogout)
	mux.HandleFunc("GET /api/me/2fa", a.auth(a.handle2FAStatus))
	mux.HandleFunc("POST /api/me/2fa/setup", a.auth(a.handle2FASetup))
	mux.HandleFunc("POST /api/me/2fa/enable", a.auth(a.handle2FAEnable))
	mux.HandleFunc("POST /api/me/2fa/disable", a.auth(a.handle2FADisable))
	mux.HandleFunc("POST /api/me/2fa/recovery-codes", a.auth(a.handle2FARecovery))
	mux.HandleFunc("GET /api/me", a.auth(a.handleMe))
	mux.HandleFunc("PATCH /api/me", a.auth(a.handleUpdateMe))
	mux.HandleFunc("POST /api/me/password", a.auth(a.handleChangePassword))
	mux.HandleFunc("POST /api/pastes", a.auth(a.handleCreatePaste))
	mux.HandleFunc("GET /api/me/encryption", a.auth(a.handleGetEncKey))
	mux.HandleFunc("PUT /api/me/encryption", a.auth(a.handlePutEncKey))
	mux.HandleFunc("GET /api/people", a.auth(a.handlePeople))
	mux.HandleFunc("GET /api/files/{id}/people", a.auth(a.handleListPeers))
	mux.HandleFunc("POST /api/files/{id}/people", a.auth(a.handleAddPeer))
	mux.HandleFunc("GET /api/folders/{id}/people", a.auth(a.handleListPeers))
	mux.HandleFunc("POST /api/folders/{id}/people", a.auth(a.handleAddPeer))
	mux.HandleFunc("DELETE /api/people-shares/{id}", a.auth(a.handleRemovePeer))
	mux.HandleFunc("GET /api/shared-with-me", a.auth(a.handleSharedWithMe))
	mux.HandleFunc("GET /api/shared/browse", a.auth(a.handleSharedBrowse))
	mux.HandleFunc("GET /api/shared/files/{id}/download", a.auth(a.handleSharedDownload))
	mux.HandleFunc("GET /api/shared/files/{id}/preview", a.auth(a.handleSharedPreview))
	mux.HandleFunc("GET /api/shared/folders/{id}/zip", a.auth(a.handleSharedZip))
	mux.HandleFunc("POST /api/shared/uploads", a.auth(a.handleSharedCreateUpload))
	mux.HandleFunc("HEAD /api/shared/uploads/{id}", a.auth(a.handleSharedUploadStatus))
	mux.HandleFunc("PATCH /api/shared/uploads/{id}", a.auth(a.handleSharedUploadChunk))
	mux.HandleFunc("DELETE /api/shared/uploads/{id}", a.auth(a.handleSharedCancelUpload))
	mux.HandleFunc("GET /api/tokens", a.auth(a.handleListTokens))
	mux.HandleFunc("POST /api/tokens", a.auth(a.handleCreateToken))
	mux.HandleFunc("DELETE /api/tokens/{id}", a.auth(a.handleDeleteToken))

	mux.HandleFunc("GET /api/browse", a.auth(a.handleBrowse))
	mux.HandleFunc("GET /api/search", a.auth(a.handleSearch))
	mux.HandleFunc("POST /api/sync/folder", a.auth(a.handleSyncFolder))
	mux.HandleFunc("POST /api/sync/remove-folder", a.auth(a.handleSyncRemoveFolder))
	mux.HandleFunc("GET /api/sync/tree", a.auth(a.handleSyncTree))
	mux.HandleFunc("POST /api/sync/link", a.auth(a.handleSyncLink))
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
	mux.HandleFunc("GET /api/shares", a.auth(a.handleListShares))
	mux.HandleFunc("POST /api/shares/cleanup", a.auth(a.handleCleanupShares))

	mux.HandleFunc("POST /api/uploads", a.auth(a.handleOwnerCreateUpload))
	mux.HandleFunc("HEAD /api/uploads/{id}", a.auth(a.handleOwnerUploadStatus))
	mux.HandleFunc("PATCH /api/uploads/{id}", a.auth(a.handleOwnerUploadChunk))
	mux.HandleFunc("DELETE /api/uploads/{id}", a.auth(a.handleOwnerCancelUpload))

	mux.HandleFunc("GET /api/files/{id}/thumb", a.auth(a.handleOwnerThumb))
	mux.HandleFunc("GET /api/files/{id}/versions", a.auth(a.handleListVersions))
	mux.HandleFunc("GET /api/versions/{id}/download", a.auth(a.handleVersionDownload))
	mux.HandleFunc("POST /api/versions/{id}/restore", a.auth(a.handleVersionRestore))
	mux.HandleFunc("DELETE /api/versions/{id}", a.auth(a.handleVersionDelete))
	mux.HandleFunc("GET /api/libraries", a.auth(a.handleListLibraries))
	mux.HandleFunc("GET /api/libraries/{id}/browse", a.auth(a.handleLibraryBrowse))
	mux.HandleFunc("GET /api/libraries/{id}/download", a.auth(a.handleLibraryDownload))
	mux.HandleFunc("GET /api/libraries/{id}/preview", a.auth(a.handleLibraryPreview))
	mux.HandleFunc("GET /api/libraries/{id}/zip", a.auth(a.handleLibraryZip))
	mux.HandleFunc("POST /api/libraries/{id}/shares", a.auth(a.handleLibraryShare))
	mux.HandleFunc("GET /api/trash", a.auth(a.handleListTrash))
	mux.HandleFunc("POST /api/trash/restore", a.auth(a.handleRestore))
	mux.HandleFunc("POST /api/trash/purge", a.auth(a.handlePurge))

	mux.HandleFunc("GET /api/requests", a.auth(a.handleListRequests))
	mux.HandleFunc("POST /api/requests", a.auth(a.handleCreateRequest))
	mux.HandleFunc("DELETE /api/requests/{id}", a.auth(a.handleDeleteRequest))

	mux.HandleFunc("GET /api/admin/settings", a.admin(a.handleGetSettings))
	mux.HandleFunc("PUT /api/admin/settings", a.admin(a.handlePutSettings))
	mux.HandleFunc("POST /api/admin/settings/test-clamav", a.admin(a.handleTestClamAV))
	mux.HandleFunc("POST /api/admin/settings/test-email", a.admin(a.handleTestEmail))
	mux.HandleFunc("GET /api/admin/users", a.admin(a.handleListUsers))
	mux.HandleFunc("POST /api/admin/users", a.admin(a.handleCreateUser))
	mux.HandleFunc("PATCH /api/admin/users/{id}", a.admin(a.handleUpdateUser))
	mux.HandleFunc("DELETE /api/admin/users/{id}", a.admin(a.handleDeleteUser))
	mux.HandleFunc("GET /api/admin/stats", a.admin(a.handleStats))
	mux.HandleFunc("GET /api/admin/audit", a.admin(a.handleAudit))
	mux.HandleFunc("GET /api/admin/backup", a.admin(a.handleMaintStatus))
	mux.HandleFunc("POST /api/admin/backup/{kind}", a.admin(a.handleMaintStart))
	mux.HandleFunc("GET /api/admin/backup/download", a.admin(a.handleBackupDownload))

	// Public share links
	mux.HandleFunc("GET /s/{token}", a.handleSharePage)
	mux.HandleFunc("POST /s/{token}", a.handleShareUnlock)
	mux.HandleFunc("GET /s/{token}/download", a.handleShareDownload)
	mux.HandleFunc("POST /s/{token}/view", a.handleShareView)
	mux.HandleFunc("GET /s/{token}/preview", a.handleSharePreview)
	mux.HandleFunc("GET /s/{token}/f/{fileID}", a.handleShareDownload)
	mux.HandleFunc("GET /s/{token}/p/{fileID}", a.handleSharePreview)
	mux.HandleFunc("GET /s/{token}/zip", a.handleShareZip)
	mux.HandleFunc("GET /s/{token}/t/{fileID}", a.handleShareThumb)

	// Public file request links
	mux.HandleFunc("GET /r/{token}", a.handleRequestPage)
	mux.HandleFunc("POST /r/{token}/uploads", a.handleRequestCreateUpload)
	mux.HandleFunc("HEAD /r/{token}/uploads/{id}", a.handleRequestUploadStatus)
	mux.HandleFunc("PATCH /r/{token}/uploads/{id}", a.handleRequestUploadChunk)
	return securityHeaders(a.withClientIP(mux))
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

func serveWeb(name, ctype string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := webFS.ReadFile(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(b)
	}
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

type clientIPKey struct{}

// withClientIP works out who a request really comes from. X-Forwarded-For is
// believed only when the connection comes from a proxy an admin has listed;
// anyone else could write whatever they like in it.
func (a *App) withClientIP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.sc.mu.RLock()
		proxies := a.sc.proxies
		a.sc.mu.RUnlock()
		if ip := forwardedIP(peerIP(r), r.Header.Values("X-Forwarded-For"), proxies); ip != "" {
			r = r.WithContext(context.WithValue(r.Context(), clientIPKey{}, ip))
		}
		next.ServeHTTP(w, r)
	})
}

// forwardedIP walks X-Forwarded-For from the nearest hop outwards, past
// trusted proxies, to the first address that isn't one. It returns "" when
// the header can't be used.
func forwardedIP(peer string, header []string, proxies []*net.IPNet) string {
	if !ipIn(peer, proxies) {
		return ""
	}
	hops := strings.Split(strings.Join(header, ","), ",")
	found := ""
	for i := len(hops) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(hops[i])
		if host, _, err := net.SplitHostPort(hop); err == nil {
			hop = host
		}
		ip := net.ParseIP(hop)
		if ip == nil {
			break
		}
		found = ip.String()
		if !ipIn(found, proxies) {
			break
		}
	}
	return found
}

func ipIn(addr string, nets []*net.IPNet) bool {
	ip := net.ParseIP(addr)
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// clientIP is the address of the person making the request.
func clientIP(r *http.Request) string {
	if ip, ok := r.Context().Value(clientIPKey{}).(string); ok {
		return ip
	}
	return peerIP(r)
}

// peerIP is the address the connection comes from, which may be a proxy.
func peerIP(r *http.Request) string {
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
	a.sc.mu.RLock()
	defer a.sc.mu.RUnlock()
	return ipIn(peerIP(r), a.sc.trusted)
}

// currentUser resolves the caller from header SSO (when enabled and the
// request comes from a trusted proxy) or from the session cookie.
func (a *App) currentUser(r *http.Request) (*User, error) {
	fa := a.settings().ForwardAuth
	if fa.Enabled && a.fromTrustedProxy(r) {
		if name := strings.TrimSpace(r.Header.Get(fa.Header)); name != "" {
			admin := false
			groups := splitSet(fa.AdminGroups)
			for _, g := range strings.Split(r.Header.Get("Remote-Groups"), ",") {
				if groups[strings.ToLower(strings.TrimSpace(g))] {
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

func (a *App) startSession(w http.ResponseWriter, u *User) error {
	token, err := a.store.createSession(u.ID, a.cfg.SessionTTL)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", HttpOnly: true,
		Secure: a.cfg.SecureCookies, SameSite: http.SameSiteLaxMode,
		MaxAge: int(a.cfg.SessionTTL.Seconds()),
	})
	return nil
}

// audit records an action by the signed-in user.
func (a *App) audit(r *http.Request, u *User, action, target, detail string) {
	var id int64
	name := ""
	if u != nil {
		id, name = u.ID, u.Username
	}
	a.auditAs(r, id, name, action, target, detail)
}

func (a *App) auditAs(r *http.Request, userID int64, username, action, target, detail string) {
	ip := ""
	if r != nil {
		ip = clientIP(r)
	}
	if err := a.store.addAudit(userID, username, ip, action, target, detail); err != nil {
		log.Printf("audit: %v", err)
	}
}

func (a *App) auth(next func(http.ResponseWriter, *http.Request, *User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Scripts and the sync app use API tokens. Browsers never attach an
		// Authorization header on their own, so no CSRF check is needed.
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			u, readOnly, err := a.store.tokenUser(strings.TrimSpace(h[7:]))
			if err != nil {
				serverError(w, err)
				return
			}
			if u == nil {
				httpError(w, http.StatusUnauthorized, "invalid or expired API token")
				return
			}
			if readOnly && r.Method != http.MethodGet && r.Method != http.MethodHead {
				httpError(w, http.StatusForbidden, "this API token is read-only")
				return
			}
			if strings.HasPrefix(r.URL.Path, "/api/tokens") {
				httpError(w, http.StatusForbidden, "API tokens can't manage API tokens; sign in to the web app")
				return
			}
			if r.URL.Path == "/api/me/password" {
				httpError(w, http.StatusForbidden, "API tokens can't change the password; sign in to the web app")
				return
			}
			if readOnly {
				if strings.HasPrefix(r.URL.Path, "/api/admin/") {
					httpError(w, http.StatusForbidden, "read-only API tokens can't use admin functions; make a full access token for that")
					return
				}
				// Reading as an admin would mean everyone's files. A read-only
				// token only ever sees what its owner sees as a regular user.
				u.IsAdmin = false
			}
			next(w, r, u)
			return
		}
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
	if !a.settings().PasswordLogin {
		httpError(w, http.StatusForbidden, "password sign-in is turned off; use single sign-on")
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
		a.auditAs(r, 0, body.Username, "login.failed", "password", "")
		httpError(w, http.StatusUnauthorized, "wrong username or password")
		return
	}
	if a.store.has2FA(u.ID) {
		writeJSON(w, http.StatusOK, map[string]any{"two_factor": true, "ticket": a.issueTicket(u.ID)})
		return
	}
	if err := a.startSession(w, u); err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "login", "password", "")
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
	s := a.settings()
	used, _ := a.store.usedBytes(u.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"user": u, "public_url": s.PublicURL, "max_upload_bytes": s.maxUploadBytes(),
		"logout_url": s.ForwardAuth.LogoutURL, "chunk_bytes": a.cfg.ChunkBytes, "trash_days": s.TrashDays,
		"used_bytes": used, "quota_bytes": a.quotaBytes(u), "email_enabled": s.SMTP.Enabled,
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

// blocked reports whether key is over the limit, without counting a hit.
func (l *rateLimiter) blocked(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := time.Now().Add(-l.window)
	n := 0
	for _, t := range l.hits[key] {
		if t.After(cutoff) {
			n++
		}
	}
	return n >= l.max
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
