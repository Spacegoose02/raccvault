package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func (a *App) handleCreateShare(w http.ResponseWriter, r *http.Request, u *User) {
	sh := &Share{ID: randomToken(9), Token: randomToken(16), CreatedAt: now()}
	if strings.HasPrefix(r.URL.Path, "/api/folders/") {
		d, ok := a.ownedFolder(w, r.PathValue("id"), u)
		if !ok {
			return
		}
		sh.FolderID = &d.ID
	} else {
		f := a.ownedFile(w, r, u)
		if f == nil {
			return
		}
		sh.FileID = &f.ID
	}
	sh.OwnerID = &u.ID
	if !a.readShareOptions(w, r, sh, nil) {
		return
	}
	if err := a.store.insertShare(sh); err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "share.create", a.shareLabel(sh), shareDetail(sh))
	writeJSON(w, http.StatusCreated, sh)
}

// readShareOptions decodes expiry, password and download limit from the
// request body into sh. extra, if given, receives the raw body too.
func (a *App) readShareOptions(w http.ResponseWriter, r *http.Request, sh *Share, extra *string) bool {
	var body struct {
		ExpiresInHours float64 `json:"expires_in_hours"`
		Password       string  `json:"password"`
		MaxDownloads   int64   `json:"max_downloads"`
		Path           string  `json:"path"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return false
	}
	if extra != nil {
		*extra = body.Path
	}
	exp, err := parseHours(body.ExpiresInHours)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid expiry")
		return false
	}
	sh.ExpiresAt = exp
	if body.MaxDownloads < 0 {
		httpError(w, http.StatusBadRequest, "invalid max_downloads")
		return false
	}
	if body.MaxDownloads > 0 {
		sh.MaxDownloads = &body.MaxDownloads
	}
	if body.Password != "" {
		if err := setSharePassword(sh, body.Password); err != nil {
			httpError(w, http.StatusBadRequest, err.Error())
			return false
		}
	}
	return true
}

func setSharePassword(sh *Share, pw string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return errors.New("password too long")
	}
	sh.PasswordHash = string(hash)
	sh.HasPassword = true
	return nil
}

// shareOwner is whoever owns the shared item; for library links (no owner
// of their own) it's the person who made the link.
func (a *App) shareOwner(sh *Share) (int64, error) {
	if sh.LibraryID != nil {
		if sh.OwnerID != nil {
			return *sh.OwnerID, nil
		}
		return 0, nil
	}
	if sh.FileID != nil {
		f, err := a.store.getFile(*sh.FileID)
		if err != nil || f == nil {
			return 0, err
		}
		return f.OwnerID, nil
	}
	d, err := a.store.getFolder(*sh.FolderID)
	if err != nil || d == nil {
		return 0, err
	}
	return d.OwnerID, nil
}

func (a *App) handleDeleteShare(w http.ResponseWriter, r *http.Request, u *User) {
	sh, err := a.store.getShare(r.PathValue("id"))
	if err != nil {
		serverError(w, err)
		return
	}
	if sh != nil {
		owner, err := a.shareOwner(sh)
		if err != nil {
			serverError(w, err)
			return
		}
		if owner != u.ID && !u.IsAdmin {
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
	a.audit(r, u, "share.revoke", a.shareLabel(sh), "")
	w.WriteHeader(http.StatusNoContent)
}

// ---------- public share pages ----------

type sharePage struct {
	Share       *Share
	File        *File   // single-file share
	Folder      *Folder // folder share
	Files       []*File // folder contents
	TotalSize   int64
	Locked      bool
	Error       string
	Unavailable string
	Remaining   int64
	CanPreview  bool
	Text        string // short text files, shown inline
	Revealed    bool   // a limited text link was just used up by viewing it
	CanReveal   bool   // limited text link: offer "Show text"
	libDir      string // library folder shares: the folder on disk
}

func (a *App) unlockCookieName(sh *Share) string { return "rv_unlock_" + sh.ID }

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

// loadShare resolves a share token and its target. It renders the
// "unavailable" page itself and returns nil when the link can't be used.
func (a *App) loadShare(w http.ResponseWriter, r *http.Request) *sharePage {
	sh, err := a.store.getShareByToken(r.PathValue("token"))
	if err != nil {
		serverError(w, err)
		return nil
	}
	p := &sharePage{Share: sh}
	reason := ""
	switch {
	case sh == nil:
		reason = "This link doesn't exist or was revoked."
	case sh.ExpiresAt != nil && *sh.ExpiresAt <= now():
		reason = "This link has expired."
	case !sh.Active() && !a.isResume(r, sh):
		reason = "This link has reached its download limit."
	case sh.LibraryID != nil:
		reason = a.loadLibraryShare(p)
	case sh.FileID != nil:
		f, err := a.store.getFile(*sh.FileID)
		if err != nil {
			serverError(w, err)
			return nil
		}
		live := false
		if f != nil {
			if live, err = a.store.fileLive(f); err != nil {
				serverError(w, err)
				return nil
			}
		}
		if !live {
			reason = "The shared file was deleted or has expired."
		}
		p.File = f
	default:
		d, err := a.store.getFolder(*sh.FolderID)
		if err != nil {
			serverError(w, err)
			return nil
		}
		live := false
		if d != nil {
			if live, err = a.store.folderLive(d.ID); err != nil {
				serverError(w, err)
				return nil
			}
		}
		if !live {
			reason = "The shared folder was deleted."
		}
		p.Folder = d
	}
	if reason != "" {
		w.WriteHeader(http.StatusGone)
		a.render(w, "share.html", sharePage{Unavailable: reason})
		return nil
	}
	if sh.MaxDownloads != nil {
		p.Remaining = *sh.MaxDownloads - sh.DownloadCount
	}
	// Previews would let people bypass a download limit, so they're only
	// offered on unlimited links.
	p.CanPreview = sh.MaxDownloads == nil
	p.Locked = !a.isUnlocked(r, sh)
	return p
}

// target finds the file a share request refers to: the shared file itself,
// or {fileID} inside a shared folder tree.
func (a *App) target(w http.ResponseWriter, r *http.Request, p *sharePage) *File {
	if p.File != nil {
		if r.PathValue("fileID") != "" {
			http.NotFound(w, r)
			return nil
		}
		return p.File
	}
	if p.libDir != "" {
		if f := libraryShareTarget(p.libDir, r.PathValue("fileID")); f != nil {
			return f
		}
		http.NotFound(w, r)
		return nil
	}
	files, err := a.store.treeFiles(p.Folder.ID)
	if err != nil {
		serverError(w, err)
		return nil
	}
	id := r.PathValue("fileID")
	for _, f := range files {
		if f.ID == id {
			return f
		}
	}
	http.NotFound(w, r)
	return nil
}

func (a *App) handleSharePage(w http.ResponseWriter, r *http.Request) {
	p := a.loadShare(w, r)
	if p == nil {
		return
	}
	if p.Folder != nil && !p.Locked {
		files, err := a.shareFiles(p)
		if err != nil {
			serverError(w, err)
			return
		}
		p.Files = files
		for _, f := range files {
			p.TotalSize += f.Size
		}
	}
	if p.File != nil && !p.Locked {
		if p.CanPreview {
			p.Text = a.pasteText(p.File)
		} else {
			p.CanReveal = p.File.Preview == "text" && p.File.Size <= maxInlineBytes && p.File.Size > 0
		}
	}
	a.render(w, "share.html", p)
}

func (a *App) handleShareUnlock(w http.ResponseWriter, r *http.Request) {
	p := a.loadShare(w, r)
	if p == nil {
		return
	}
	sh := p.Share
	if !sh.HasPassword {
		http.Redirect(w, r, "/s/"+sh.Token, http.StatusSeeOther)
		return
	}
	if !a.limiter.allow("share:" + clientIP(r)) {
		w.WriteHeader(http.StatusTooManyRequests)
		p.Error = "Too many attempts. Wait a minute and try again."
		a.render(w, "share.html", p)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if bcrypt.CompareHashAndPassword([]byte(sh.PasswordHash), []byte(r.FormValue("password"))) != nil {
		w.WriteHeader(http.StatusUnauthorized)
		p.Error = "Wrong password."
		a.render(w, "share.html", p)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: a.unlockCookieName(sh), Value: a.unlockValue(sh), Path: "/s/" + sh.Token,
		HttpOnly: true, Secure: a.cfg.SecureCookies, SameSite: http.SameSiteLaxMode, MaxAge: 12 * 3600,
	})
	http.Redirect(w, r, "/s/"+sh.Token, http.StatusSeeOther)
}

// isRest reports whether a request asks for a later part of a file only.
func isRest(r *http.Request) bool {
	rng := r.Header.Get("Range")
	return rng != "" && !strings.HasPrefix(rng, "bytes=0-")
}

const resumeWindow = 24 * time.Hour

// resumeCookie names and signs the cookie that marks a browser as having
// started a counted download of one file.
func (a *App) resumeCookie(sh *Share, fileID string, expires int64) (name, value string) {
	m := hmac.New(sha256.New, a.secret)
	m.Write([]byte("resume|" + sh.ID + "|" + fileID + "|" + strconv.FormatInt(expires, 10)))
	return "rv_dl_" + hashToken(sh.ID + "|" + fileID)[:16], strconv.FormatInt(expires, 10) + "." + hex.EncodeToString(m.Sum(nil))
}

// isResume reports whether this request continues a download that already
// counted: it asks for the rest of the file and carries the cookie from the
// start of it. Without the cookie, "the rest" would be a way round the limit.
func (a *App) isResume(r *http.Request, sh *Share) bool {
	if !isRest(r) || r.Method != http.MethodGet {
		return false
	}
	fileID := r.PathValue("fileID")
	name, _ := a.resumeCookie(sh, fileID, 0)
	c, err := r.Cookie(name)
	if err != nil {
		return false
	}
	exp, _, _ := strings.Cut(c.Value, ".")
	t, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || t < now() {
		return false
	}
	_, want := a.resumeCookie(sh, fileID, t)
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(want)) == 1
}

// countFileDownload records the download of one file. HEAD requests (link
// checkers) and resumed downloads don't count again.
func (a *App) countFileDownload(w http.ResponseWriter, r *http.Request, sh *Share, what string) bool {
	if r.Method == http.MethodHead {
		return true
	}
	if sh.MaxDownloads == nil {
		return isRest(r) || a.countDownload(w, r, sh, what)
	}
	if a.isResume(r, sh) {
		return true
	}
	if !a.countDownload(w, r, sh, what) {
		return false
	}
	name, value := a.resumeCookie(sh, r.PathValue("fileID"), time.Now().Add(resumeWindow).Unix())
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/s/" + sh.Token, HttpOnly: true,
		Secure: a.cfg.SecureCookies, SameSite: http.SameSiteLaxMode, MaxAge: int(resumeWindow.Seconds())})
	return true
}

// countDownload records one use of a share link.
func (a *App) countDownload(w http.ResponseWriter, r *http.Request, sh *Share, what string) bool {
	ok, err := a.store.claimDownload(sh.ID)
	if err != nil {
		serverError(w, err)
		return false
	}
	if !ok {
		w.WriteHeader(http.StatusGone)
		a.render(w, "share.html", sharePage{Unavailable: "This link has reached its download limit."})
		return false
	}
	a.auditAs(r, 0, "", "share.download", a.shareLabel(sh), what)
	a.alertShareDownload(sh, what, clientIP(r))
	return true
}

func (a *App) handleShareDownload(w http.ResponseWriter, r *http.Request) {
	p := a.loadShare(w, r)
	if p == nil {
		return
	}
	if p.Locked {
		http.Redirect(w, r, "/s/"+p.Share.Token, http.StatusSeeOther)
		return
	}
	f := a.target(w, r, p)
	if f != nil && f.Scan == "infected" {
		a.serveFile(w, r, f, false) // returns the "blocked" error
		return
	}
	if f == nil || !a.countFileDownload(w, r, p.Share, f.Name) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	a.serveFile(w, r, f, false)
}

func (a *App) handleSharePreview(w http.ResponseWriter, r *http.Request) {
	p := a.loadShare(w, r)
	if p == nil {
		return
	}
	if p.Locked || !p.CanPreview {
		http.Redirect(w, r, "/s/"+p.Share.Token, http.StatusSeeOther)
		return
	}
	if f := a.target(w, r, p); f != nil {
		a.serveFile(w, r, f, true)
	}
}

func (a *App) handleShareZip(w http.ResponseWriter, r *http.Request) {
	p := a.loadShare(w, r)
	if p == nil {
		return
	}
	if p.Locked || p.Folder == nil {
		http.Redirect(w, r, "/s/"+p.Share.Token, http.StatusSeeOther)
		return
	}
	if r.Method == http.MethodHead { // a link checker, not a download
		w.Header().Set("Content-Type", "application/zip")
		return
	}
	if !a.countDownload(w, r, p.Share, "zip") {
		return
	}
	files, err := a.shareFiles(p)
	if err != nil {
		serverError(w, err)
		return
	}
	a.streamZipFiles(w, p.Folder.Name, files)
}

// shareFiles lists everything inside a shared folder.
func (a *App) shareFiles(p *sharePage) ([]*File, error) {
	if p.libDir != "" {
		files, _ := libTree(p.libDir)
		return files, nil
	}
	return a.store.treeFiles(p.Folder.ID)
}

// shareLabel names what a share points at, for the audit log.
func (a *App) shareLabel(sh *Share) string {
	if sh.LibraryID != nil {
		name := ""
		if l := a.findLibrary(*sh.LibraryID); l != nil {
			name = l.Name
		}
		return strings.TrimSuffix(name+":/"+sh.LibraryPath, "/")
	}
	if sh.FileID != nil {
		if f, _ := a.store.getFile(*sh.FileID); f != nil {
			return f.Name
		}
	} else if sh.FolderID != nil {
		if d, _ := a.store.getFolder(*sh.FolderID); d != nil {
			return d.Name + "/"
		}
	}
	return sh.ID
}

func shareDetail(sh *Share) string {
	var bits []string
	if sh.HasPassword {
		bits = append(bits, "password")
	}
	if sh.ExpiresAt != nil {
		bits = append(bits, "expires")
	}
	if sh.MaxDownloads != nil {
		bits = append(bits, "max "+strconv.FormatInt(*sh.MaxDownloads, 10)+" downloads")
	}
	return strings.Join(bits, ", ")
}
