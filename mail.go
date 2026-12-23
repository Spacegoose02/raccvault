package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Email alerts. Admins set up an SMTP server in Settings; each user picks
// which alerts they want on their Account page. Alerts that tend to come in
// bursts (a guest dropping 40 photos into a request link) are collected for
// a short while and sent as one email.

type SMTP struct {
	Enabled     bool   `json:"enabled"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Security    string `json:"security"` // "starttls" (default), "tls" or "none"
	Username    string `json:"username"`
	Password    string `json:"password,omitempty"`
	HasPassword bool   `json:"has_password"`
	From        string `json:"from"`
}

func (m *SMTP) validate(old SMTP) error {
	m.Host, m.Username, m.From = strings.TrimSpace(m.Host), strings.TrimSpace(m.Username), strings.TrimSpace(m.From)
	switch m.Security {
	case "tls", "none":
	default:
		m.Security = "starttls"
	}
	if m.Port == 0 {
		m.Port = map[string]int{"tls": 465, "starttls": 587, "none": 25}[m.Security]
	}
	if m.Password == "" && m.Username != "" && m.Username == old.Username && m.Host == old.Host {
		m.Password = old.Password
	}
	if m.Username == "" {
		m.Password = ""
	}
	m.HasPassword = false
	if !m.Enabled {
		return nil
	}
	if m.Host == "" || strings.ContainsAny(m.Host, " /:") {
		return errors.New("email: enter the SMTP server's host name, like smtp.gmail.com")
	}
	if m.Port < 1 || m.Port > 65535 {
		return errors.New("email: port must be between 1 and 65535")
	}
	if _, err := mail.ParseAddress(m.From); err != nil {
		return errors.New(`email: the From address must look like files@example.com or "RaccVault <files@example.com>"`)
	}
	return nil
}

// headerSafe drops control characters so user-supplied text (file names,
// uploader names) can't inject mail headers.
func headerSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, s)
}

func buildMessage(from *mail.Address, to []string, subject, body string) []byte {
	var b strings.Builder
	h := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	h("From", from.String())
	h("To", strings.Join(to, ", "))
	h("Subject", mime.QEncoding.Encode("utf-8", headerSafe(subject)))
	h("Date", time.Now().Format(time.RFC1123Z))
	h("Message-ID", "<"+randomHex(12)+"@raccvault>")
	h("MIME-Version", "1.0")
	h("Content-Type", "text/plain; charset=utf-8")
	h("Content-Transfer-Encoding", "8bit")
	h("Auto-Submitted", "auto-generated")
	b.WriteString("\r\n")
	body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")
	b.WriteString(body)
	if !strings.HasSuffix(body, "\r\n") {
		b.WriteString("\r\n")
	}
	return []byte(b.String())
}

// sendMail delivers one message over SMTP.
func sendMail(cfg SMTP, to []string, subject, body string) error {
	from, err := mail.ParseAddress(cfg.From)
	if err != nil {
		return fmt.Errorf("bad From address: %w", err)
	}
	for i, t := range to {
		a, err := mail.ParseAddress(t)
		if err != nil {
			return fmt.Errorf("bad recipient %q", t)
		}
		to[i] = a.Address
	}
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	tlsCfg := &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	if cfg.Security == "tls" {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("can't reach %s: %w", addr, err)
	}
	conn.SetDeadline(time.Now().Add(time.Minute))
	c, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()
	if cfg.Security == "starttls" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return errors.New("the server doesn't offer STARTTLS; pick another security option")
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("STARTTLS: %w", err)
		}
	}
	if cfg.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)); err != nil {
			return fmt.Errorf("sign-in to the mail server failed: %w", err)
		}
	}
	if err := c.Mail(from.Address); err != nil {
		return err
	}
	for _, t := range to {
		if err := c.Rcpt(t); err != nil {
			return fmt.Errorf("recipient %s refused: %w", t, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(buildMessage(from, to, subject, body)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

// ---------- alert digests ----------

type notifier struct {
	mu      sync.Mutex
	pending map[string]*digest
	delay   time.Duration
	wg      sync.WaitGroup
}

type digest struct {
	timer  *time.Timer
	userID int64
	kind   string
	title  string
	link   string
	lines  []string
}

// alert queues one line for a user's digest of this kind and group. It
// returns immediately; the email goes out once delay has passed since the
// digest's first line, carrying every line added meanwhile.
func (a *App) alert(userID int64, kind, group, title, link, line string) {
	s := a.settings()
	if !s.SMTP.Enabled {
		return
	}
	u, err := a.store.getUser(userID)
	if err != nil || u == nil || u.Disabled || u.Email == "" || !u.wants(kind) {
		return
	}
	n := &a.mail
	key := fmt.Sprintf("%d|%s|%s", userID, kind, group)
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.pending == nil {
		n.pending = map[string]*digest{}
	}
	d := n.pending[key]
	if d == nil {
		d = &digest{userID: userID, kind: kind, title: title, link: link}
		n.pending[key] = d
		n.wg.Add(1)
		d.timer = time.AfterFunc(n.delay, func() {
			defer n.wg.Done()
			n.mu.Lock()
			delete(n.pending, key)
			n.mu.Unlock()
			a.sendDigest(d)
		})
	}
	if len(d.lines) < 200 {
		d.lines = append(d.lines, line)
	} else if len(d.lines) == 200 {
		d.lines = append(d.lines, "… and more")
	}
}

func (u *User) wants(kind string) bool {
	switch kind {
	case "uploads":
		return u.Notify.Uploads
	case "downloads":
		return u.Notify.Downloads
	case "storage":
		return u.Notify.Storage
	case "security", "integrity":
		return u.Notify.Security
	}
	return false
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

func (a *App) sendDigest(d *digest) {
	s := a.settings()
	u, err := a.store.getUser(d.userID)
	if err != nil || u == nil || u.Email == "" || !s.SMTP.Enabled {
		return
	}
	n := len(d.lines)
	var subject, intro string
	switch d.kind {
	case "uploads":
		subject = fmt.Sprintf("%s received in “%s”", plural(n, "file", "files"), d.title)
		intro = fmt.Sprintf("New uploads arrived through your request link “%s”:", d.title)
	case "downloads":
		if n == 1 {
			subject = "Your link to " + d.title + " was downloaded"
		} else {
			subject = fmt.Sprintf("Your link to %s was downloaded %d times", d.title, n)
		}
		intro = "Someone used your share link to " + d.title + ":"
	case "storage":
		subject = d.title
		intro = ""
	case "security":
		subject = "Malware found: " + plural(n, "file", "files") + " blocked"
		intro = "The malware scanner flagged these uploads:"
	case "integrity":
		subject = d.title
		intro = "RaccVault needs an admin to look at this:"
	}
	var body strings.Builder
	name := u.DisplayName
	if name == "" {
		name = u.Username
	}
	fmt.Fprintf(&body, "Hi %s,\n\n", name)
	if intro != "" {
		body.WriteString(intro + "\n\n")
	}
	for _, l := range d.lines {
		if d.kind == "storage" {
			body.WriteString(l + "\n")
		} else {
			body.WriteString("  • " + l + "\n")
		}
	}
	if d.link != "" && s.PublicURL != "" {
		fmt.Fprintf(&body, "\nOpen RaccVault: %s%s\n", s.PublicURL, d.link)
	}
	body.WriteString("\n—\nRaccVault. Change which emails you get under Account in RaccVault.\n")
	if err := sendMail(s.SMTP, []string{u.Email}, "RaccVault: "+subject, body.String()); err != nil {
		log.Printf("email to %s: %v", u.Username, err)
		a.auditAs(nil, u.ID, u.Username, "email.failed", subject, err.Error())
		return
	}
	a.auditAs(nil, u.ID, u.Username, "email.sent", subject, "")
}

// flushAlerts sends every queued alert now and waits until all are out.
// Used on shutdown so a restart doesn't drop alerts.
func (a *App) flushAlerts() {
	n := &a.mail
	n.mu.Lock()
	var due []*digest
	for key, d := range n.pending {
		if d.timer.Stop() { // not yet fired: we send it ourselves
			delete(n.pending, key)
			due = append(due, d)
		}
	}
	n.mu.Unlock()
	for _, d := range due {
		a.sendDigest(d)
		n.wg.Done()
	}
	n.wg.Wait()
}

// ---------- alert triggers ----------

func folderLink(id *string) string {
	if id == nil {
		return "/#files"
	}
	return "/#files/" + *id
}

func (a *App) alertRequestUpload(req *Request, f *File) {
	line := f.Name + " (" + humanSize(f.Size) + ")"
	if f.Uploader != "" {
		line += " from " + headerSafe(f.Uploader)
	}
	a.alert(req.OwnerID, "uploads", req.ID, req.Title, folderLink(f.FolderID), line)
}

func (a *App) alertShareDownload(sh *Share, what, ip string) {
	owner, err := a.shareOwner(sh)
	if err != nil || owner == 0 {
		return
	}
	line := time.Now().UTC().Format("2 Jan 15:04 UTC") + ", " + what
	if ip != "" {
		line += ", from " + ip
	}
	if sh.MaxDownloads != nil {
		line += fmt.Sprintf(" (%d of %d downloads used)", sh.DownloadCount+1, *sh.MaxDownloads)
	}
	a.alert(owner, "downloads", sh.ID, a.shareLabel(sh), "/#shares", line)
}

// alertQuota emails a user the moment an upload takes them past 90% of
// their quota, and again past 100% (possible with versions and request links).
func (a *App) alertQuota(ownerID, added int64) {
	if added <= 0 || !a.settings().SMTP.Enabled {
		return
	}
	u, err := a.store.getUser(ownerID)
	if err != nil || u == nil {
		return
	}
	limit := a.quotaBytes(u)
	if limit == 0 {
		return
	}
	used, err := a.store.usedBytes(ownerID)
	if err != nil {
		return
	}
	before := used - added
	for _, pct := range []int64{100, 90} {
		mark := limit * pct / 100
		if before < mark && used >= mark {
			title := fmt.Sprintf("you've used %d%% of your storage", used*100/limit)
			a.alert(ownerID, "storage", "quota", title, "/#trash",
				fmt.Sprintf("You're using %s of your %s storage. Emptying the trash and deleting old versions frees space.", humanSize(used), humanSize(limit)))
			return
		}
	}
}

func (a *App) alertMalware(ownerID int64, name, signature string, deleted bool) {
	action := "blocked"
	if deleted {
		action = "deleted"
	}
	owner := ""
	if u, _ := a.store.getUser(ownerID); u != nil {
		owner = u.Username
	}
	line := fmt.Sprintf("%s (%s), %s", name, signature, action)
	notified := map[int64]bool{}
	if ownerID != 0 {
		a.alert(ownerID, "security", "malware", "", "/#files", line)
		notified[ownerID] = true
	}
	admins, _ := a.store.admins()
	for _, ad := range admins {
		if !notified[ad.ID] {
			a.alert(ad.ID, "security", "malware", "", "/#admin/activity", line+", owned by "+owner)
		}
	}
}

// ---------- endpoints ----------

func (a *App) handleTestEmail(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct {
		SMTP SMTP   `json:"smtp"`
		To   string `json:"to"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	body.SMTP.Enabled = true
	if err := body.SMTP.validate(a.settings().SMTP); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	to := strings.TrimSpace(body.To)
	if to == "" {
		to = u.Email
	}
	if to == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": "Add your email address under Account first, or type one in."})
		return
	}
	err := sendMail(body.SMTP, []string{to}, "RaccVault test email",
		"This is a test from RaccVault. If you can read it, email alerts are working.\n")
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "Sent to " + to + ". Check the inbox (and spam folder)."})
}

// handleUpdateMe lets people change their own email, display name and alerts.
func (a *App) handleUpdateMe(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct {
		Email       *string `json:"email"`
		DisplayName *string `json:"display_name"`
		Notify      *Notify `json:"notify"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	up := userUpdate{}
	if body.Email != nil {
		e := strings.TrimSpace(*body.Email)
		if e != "" {
			addr, err := mail.ParseAddress(e)
			if err != nil || addr.Name != "" || !strings.Contains(addr.Address, ".") {
				httpError(w, http.StatusBadRequest, "that doesn't look like an email address")
				return
			}
			e = addr.Address
		}
		up.Email = &e
	}
	if body.DisplayName != nil {
		d := headerSafe(strings.TrimSpace(*body.DisplayName))
		if len(d) > 100 {
			httpError(w, http.StatusBadRequest, "display name is too long")
			return
		}
		up.Display = &d
	}
	if err := a.store.updateUser(u.ID, up); err != nil {
		serverError(w, err)
		return
	}
	if body.Notify != nil {
		if err := a.store.setNotify(u.ID, *body.Notify); err != nil {
			serverError(w, err)
			return
		}
	}
	nu, err := a.store.getUser(u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, nu)
}
