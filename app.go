package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

type App struct {
	cfg       Config
	store     *Store
	secret    []byte
	shareTmpl *template.Template
	limiter   *rateLimiter
}

func newApp(cfg Config, store *Store) (*App, error) {
	secret, err := store.secret()
	if err != nil {
		return nil, err
	}
	tmpl, err := template.New("share.html").Funcs(template.FuncMap{"humanSize": humanSize}).ParseFS(webFS, "web/share.html")
	if err != nil {
		return nil, err
	}
	return &App{cfg: cfg, store: store, secret: secret, shareTmpl: tmpl, limiter: newRateLimiter(10, time.Minute)}, nil
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func (a *App) filePath(id string) string { return filepath.Join(a.cfg.DataDir, "files", id) }

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web/static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /{$}", a.serveIndex)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })

	mux.HandleFunc("POST /api/login", a.handleLogin)
	mux.HandleFunc("POST /api/logout", a.handleLogout)
	mux.HandleFunc("GET /api/me", a.auth(a.handleMe))
	mux.HandleFunc("GET /api/files", a.auth(a.handleListFiles))
	mux.HandleFunc("POST /api/files", a.auth(a.handleUpload))
	mux.HandleFunc("GET /api/files/{id}/download", a.auth(a.handleOwnerDownload))
	mux.HandleFunc("DELETE /api/files/{id}", a.auth(a.handleDeleteFile))
	mux.HandleFunc("POST /api/files/{id}/shares", a.auth(a.handleCreateShare))
	mux.HandleFunc("DELETE /api/shares/{id}", a.auth(a.handleDeleteShare))

	mux.HandleFunc("GET /s/{token}", a.handleSharePage)
	mux.HandleFunc("POST /s/{token}", a.handleShareUnlock)
	mux.HandleFunc("GET /s/{token}/download", a.handleShareDownload)
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

func (a *App) serveIndex(w http.ResponseWriter, r *http.Request) {
	b, _ := webFS.ReadFile("web/index.html")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(b)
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

// ---------- auth ----------

type ctxKey struct{}

const sessionCookie = "dv_session"

func (a *App) auth(next func(http.ResponseWriter, *http.Request, *User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// CSRF defence: state-changing API calls must carry a custom header,
		// which browsers will not send cross-origin without a CORS preflight.
		if r.Method != http.MethodGet && r.Header.Get("X-Requested-With") != "raccvault" {
			httpError(w, http.StatusForbidden, "missing X-Requested-With header")
			return
		}
		c, err := r.Cookie(sessionCookie)
		if err != nil {
			httpError(w, http.StatusUnauthorized, "not logged in")
			return
		}
		u, err := a.store.sessionUser(c.Value)
		if err != nil {
			serverError(w, err)
			return
		}
		if u == nil {
			httpError(w, http.StatusUnauthorized, "not logged in")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, u)), u)
	}
}

func (a *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Requested-With") != "raccvault" {
		httpError(w, http.StatusForbidden, "missing X-Requested-With header")
		return
	}
	if !a.limiter.allow("login:" + clientIP(r)) {
		httpError(w, http.StatusTooManyRequests, "too many attempts, try again in a minute")
		return
	}
	var body struct{ Username, Password string }
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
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
	})
}

// ---------- files ----------

func (a *App) handleListFiles(w http.ResponseWriter, r *http.Request, u *User) {
	files, err := a.store.listFiles(u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, files)
}

// parseHours reads an optional "hours from now" value; 0 or empty means never.
func parseHours(v string) (*int64, error) {
	if v == "" || v == "0" {
		return nil, nil
	}
	h, err := strconv.ParseFloat(v, 64)
	if err != nil || h < 0 || h > 24*365*10 {
		return nil, errors.New("invalid hours")
	}
	t := time.Now().Add(time.Duration(h * float64(time.Hour))).Unix()
	return &t, nil
}

func (a *App) handleUpload(w http.ResponseWriter, r *http.Request, u *User) {
	expires, err := parseHours(r.URL.Query().Get("expires_in_hours"))
	if err != nil {
		httpError(w, http.StatusBadRequest, "expires_in_hours must be a number of hours")
		return
	}
	if a.cfg.MaxUploadBytes > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, a.cfg.MaxUploadBytes+1<<20) // +1MB multipart overhead
	}
	mr, err := r.MultipartReader()
	if err != nil {
		httpError(w, http.StatusBadRequest, "expected multipart/form-data")
		return
	}
	var saved []*File
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			a.cleanupSaved(saved)
			uploadErr(w, err)
			return
		}
		if part.FormName() != "file" || part.FileName() == "" {
			part.Close()
			continue
		}
		f, err := a.saveUpload(part, part.FileName(), u.ID, expires)
		part.Close()
		if err != nil {
			a.cleanupSaved(saved)
			uploadErr(w, err)
			return
		}
		saved = append(saved, f)
	}
	if len(saved) == 0 {
		httpError(w, http.StatusBadRequest, "no file in upload (field name must be 'file')")
		return
	}
	log.Printf("upload: user=%s files=%d", u.Username, len(saved))
	writeJSON(w, http.StatusCreated, saved)
}

func uploadErr(w http.ResponseWriter, err error) {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		httpError(w, http.StatusRequestEntityTooLarge, "file is larger than the upload limit")
		return
	}
	serverError(w, err)
}

func (a *App) cleanupSaved(files []*File) {
	for _, f := range files {
		a.store.deleteFile(f.ID)
		os.Remove(a.filePath(f.ID))
	}
}

// saveUpload streams a part to a temp file while hashing it, then moves it
// into place and records it. Nothing is buffered in memory.
func (a *App) saveUpload(part io.Reader, filename string, ownerID int64, expires *int64) (*File, error) {
	tmp, err := os.CreateTemp(filepath.Join(a.cfg.DataDir, "tmp"), "upload-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name()) // no-op after successful rename
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), part)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	name := sanitizeName(filename)
	mt := mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))
	if mt == "" {
		mt = "application/octet-stream"
	}
	f := &File{
		ID: randomToken(12), OwnerID: ownerID, Name: name, Size: n,
		SHA256: hex.EncodeToString(h.Sum(nil)), Mime: mt, CreatedAt: now(), ExpiresAt: expires,
		Shares: []*Share{},
	}
	if err := os.Rename(tmp.Name(), a.filePath(f.ID)); err != nil {
		return nil, err
	}
	if err := a.store.insertFile(f); err != nil {
		os.Remove(a.filePath(f.ID))
		return nil, err
	}
	return f, nil
}

func sanitizeName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == "/" {
		name = "file"
	}
	if len(name) > 255 {
		name = name[:255]
	}
	return name
}

func (a *App) ownedFile(w http.ResponseWriter, r *http.Request, u *User) *File {
	f, err := a.store.getFile(r.PathValue("id"))
	if err != nil {
		serverError(w, err)
		return nil
	}
	if f == nil || (f.OwnerID != u.ID && !u.IsAdmin) {
		httpError(w, http.StatusNotFound, "file not found")
		return nil
	}
	return f
}

func (a *App) handleOwnerDownload(w http.ResponseWriter, r *http.Request, u *User) {
	if f := a.ownedFile(w, r, u); f != nil {
		a.serveFile(w, r, f)
	}
}

func (a *App) serveFile(w http.ResponseWriter, r *http.Request, f *File) {
	fh, err := os.Open(a.filePath(f.ID))
	if err != nil {
		serverError(w, err)
		return
	}
	defer fh.Close()
	w.Header().Set("Content-Type", f.Mime)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.Name}))
	w.Header().Set("Digest", "sha-256="+f.SHA256)
	w.Header().Set("X-Checksum-SHA256", f.SHA256)
	http.ServeContent(w, r, "", time.Unix(f.CreatedAt, 0), fh)
}

func (a *App) handleDeleteFile(w http.ResponseWriter, r *http.Request, u *User) {
	f := a.ownedFile(w, r, u)
	if f == nil {
		return
	}
	if err := a.store.deleteFile(f.ID); err != nil {
		serverError(w, err)
		return
	}
	if err := os.Remove(a.filePath(f.ID)); err != nil && !os.IsNotExist(err) {
		log.Printf("remove %s: %v", f.ID, err)
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------- shares ----------

func (a *App) handleCreateShare(w http.ResponseWriter, r *http.Request, u *User) {
	f := a.ownedFile(w, r, u)
	if f == nil {
		return
	}
	var body struct {
		ExpiresInHours float64 `json:"expires_in_hours"`
		Password       string  `json:"password"`
		MaxDownloads   int64   `json:"max_downloads"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	sh := &Share{ID: randomToken(9), Token: randomToken(16), FileID: f.ID, CreatedAt: now()}
	exp, err := parseHours(strconv.FormatFloat(body.ExpiresInHours, 'f', -1, 64))
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid expiry")
		return
	}
	sh.ExpiresAt = exp
	if body.MaxDownloads < 0 {
		httpError(w, http.StatusBadRequest, "invalid max_downloads")
		return
	}
	if body.MaxDownloads > 0 {
		sh.MaxDownloads = &body.MaxDownloads
	}
	if body.Password != "" {
		hash, err := bcrypt.GenerateFromPassword([]byte(body.Password), bcrypt.DefaultCost)
		if err != nil {
			httpError(w, http.StatusBadRequest, "password too long")
			return
		}
		sh.PasswordHash = string(hash)
		sh.HasPassword = true
	}
	if err := a.store.insertShare(sh); err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, sh)
}

func (a *App) handleDeleteShare(w http.ResponseWriter, r *http.Request, u *User) {
	sh, err := a.store.getShare(r.PathValue("id"))
	if err != nil {
		serverError(w, err)
		return
	}
	if sh != nil {
		f, err := a.store.getFile(sh.FileID)
		if err != nil {
			serverError(w, err)
			return
		}
		if f == nil || (f.OwnerID != u.ID && !u.IsAdmin) {
			sh = nil
		}
	}
	if sh == nil {
		httpError(w, http.StatusNotFound, "share not found")
		return
	}
	if err := a.store.deleteShare(sh.ID); err != nil {
		serverError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------- public share pages ----------

type sharePageData struct {
	File        *File
	Share       *Share
	Locked      bool
	Error       string
	Unavailable string
	ExpiresAt   string
	Remaining   int64
}

func (a *App) unlockCookieName(sh *Share) string { return "dv_unlock_" + sh.ID }

func (a *App) unlockValue(sh *Share) string {
	m := hmac.New(sha256.New, a.secret)
	m.Write([]byte(sh.ID + "|" + sh.PasswordHash))
	return hex.EncodeToString(m.Sum(nil))
}

func (a *App) isUnlocked(r *http.Request, sh *Share) bool {
	if !sh.HasPassword {
		return true
	}
	c, err := r.Cookie(a.unlockCookieName(sh))
	return err == nil && subtle.ConstantTimeCompare([]byte(c.Value), []byte(a.unlockValue(sh))) == 1
}

// loadShare resolves a share token; it renders the "unavailable" page itself
// when the share is missing, expired, used up, or its file is gone.
func (a *App) loadShare(w http.ResponseWriter, r *http.Request) (*Share, *File) {
	sh, err := a.store.getShareByToken(r.PathValue("token"))
	if err != nil {
		serverError(w, err)
		return nil, nil
	}
	var f *File
	if sh != nil {
		if f, err = a.store.getFile(sh.FileID); err != nil {
			serverError(w, err)
			return nil, nil
		}
	}
	reason := ""
	switch {
	case sh == nil || f == nil:
		reason = "This link doesn't exist or the file was deleted."
	case f.ExpiresAt != nil && *f.ExpiresAt <= now():
		reason = "This file has expired."
	case sh.ExpiresAt != nil && *sh.ExpiresAt <= now():
		reason = "This link has expired."
	case !sh.Active():
		reason = "This link has reached its download limit."
	}
	if reason != "" {
		w.WriteHeader(http.StatusGone)
		a.renderShare(w, sharePageData{Unavailable: reason})
		return nil, nil
	}
	return sh, f
}

func (a *App) renderShare(w http.ResponseWriter, d sharePageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if d.Share != nil {
		if d.Share.ExpiresAt != nil {
			d.ExpiresAt = time.Unix(*d.Share.ExpiresAt, 0).UTC().Format("2 Jan 2006 15:04 UTC")
		}
		if d.Share.MaxDownloads != nil {
			d.Remaining = *d.Share.MaxDownloads - d.Share.DownloadCount
		}
	}
	if err := a.shareTmpl.Execute(w, d); err != nil {
		log.Printf("render share: %v", err)
	}
}

func (a *App) handleSharePage(w http.ResponseWriter, r *http.Request) {
	sh, f := a.loadShare(w, r)
	if sh == nil {
		return
	}
	a.renderShare(w, sharePageData{File: f, Share: sh, Locked: !a.isUnlocked(r, sh)})
}

func (a *App) handleShareUnlock(w http.ResponseWriter, r *http.Request) {
	sh, f := a.loadShare(w, r)
	if sh == nil {
		return
	}
	if !sh.HasPassword {
		http.Redirect(w, r, "/s/"+sh.Token, http.StatusSeeOther)
		return
	}
	if !a.limiter.allow("share:" + clientIP(r)) {
		w.WriteHeader(http.StatusTooManyRequests)
		a.renderShare(w, sharePageData{File: f, Share: sh, Locked: true, Error: "Too many attempts. Wait a minute and try again."})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if bcrypt.CompareHashAndPassword([]byte(sh.PasswordHash), []byte(r.FormValue("password"))) != nil {
		w.WriteHeader(http.StatusUnauthorized)
		a.renderShare(w, sharePageData{File: f, Share: sh, Locked: true, Error: "Wrong password."})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: a.unlockCookieName(sh), Value: a.unlockValue(sh), Path: "/s/" + sh.Token,
		HttpOnly: true, Secure: a.cfg.SecureCookies, SameSite: http.SameSiteLaxMode, MaxAge: 12 * 3600,
	})
	http.Redirect(w, r, "/s/"+sh.Token, http.StatusSeeOther)
}

func (a *App) handleShareDownload(w http.ResponseWriter, r *http.Request) {
	sh, f := a.loadShare(w, r)
	if sh == nil {
		return
	}
	if !a.isUnlocked(r, sh) {
		http.Redirect(w, r, "/s/"+sh.Token, http.StatusSeeOther)
		return
	}
	// Count a download only for full fetches or the first range, so resumed
	// downloads and download managers don't burn through the limit.
	rng := r.Header.Get("Range")
	if rng == "" || strings.HasPrefix(rng, "bytes=0-") {
		ok, err := a.store.claimDownload(sh.ID)
		if err != nil {
			serverError(w, err)
			return
		}
		if !ok {
			w.WriteHeader(http.StatusGone)
			a.renderShare(w, sharePageData{Unavailable: "This link has reached its download limit."})
			return
		}
		log.Printf("share download: share=%s file=%s ip=%s", sh.ID, f.ID, clientIP(r))
	}
	w.Header().Set("Cache-Control", "no-store")
	a.serveFile(w, r, f)
}

// ---------- background cleanup ----------

func (a *App) cleanupLoop(ctx context.Context) {
	a.cleanup()
	t := time.NewTicker(a.cfg.CleanupInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.cleanup()
		}
	}
}

func (a *App) cleanup() {
	ids, err := a.store.expiredFileIDs()
	if err != nil {
		log.Printf("cleanup: %v", err)
		return
	}
	for _, id := range ids {
		if err := a.store.deleteFile(id); err != nil {
			log.Printf("cleanup delete %s: %v", id, err)
			continue
		}
		if err := os.Remove(a.filePath(id)); err != nil && !os.IsNotExist(err) {
			log.Printf("cleanup remove %s: %v", id, err)
		}
	}
	sessions, shares, err := a.store.purgeExpired()
	if err != nil {
		log.Printf("cleanup purge: %v", err)
	}
	// Remove upload temp files abandoned by crashes or dropped connections.
	tmpDir := filepath.Join(a.cfg.DataDir, "tmp")
	if entries, err := os.ReadDir(tmpDir); err == nil {
		for _, e := range entries {
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
				os.Remove(filepath.Join(tmpDir, e.Name()))
			}
		}
	}
	if len(ids) > 0 || sessions > 0 || shares > 0 {
		log.Printf("cleanup: removed %d expired files, %d sessions, %d old shares", len(ids), sessions, shares)
	}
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
