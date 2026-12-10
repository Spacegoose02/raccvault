package main

import (
	"bufio"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSMTP is a tiny in-process SMTP server that records what it receives.
type fakeSMTP struct {
	ln   net.Listener
	mu   sync.Mutex
	msgs []sentMail
	auth []string
}

type sentMail struct {
	From string
	To   []string
	Data string
}

func newFakeSMTP(t *testing.T) *fakeSMTP {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeSMTP{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *fakeSMTP) port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *fakeSMTP) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	say := func(l string) { c.Write([]byte(l + "\r\n")) }
	say("220 fake ESMTP")
	var cur sentMail
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		cmd := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			say("250-fake")
			say("250 AUTH PLAIN")
		case strings.HasPrefix(cmd, "AUTH"):
			s.mu.Lock()
			s.auth = append(s.auth, line)
			s.mu.Unlock()
			say("235 ok")
		case strings.HasPrefix(cmd, "MAIL FROM:"):
			cur = sentMail{From: strings.Trim(line[10:], "<>")}
			say("250 ok")
		case strings.HasPrefix(cmd, "RCPT TO:"):
			cur.To = append(cur.To, strings.Trim(line[8:], "<>"))
			say("250 ok")
		case cmd == "DATA":
			say("354 go ahead")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			cur.Data = b.String()
			s.mu.Lock()
			s.msgs = append(s.msgs, cur)
			s.mu.Unlock()
			say("250 queued")
		case cmd == "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func (s *fakeSMTP) sent() []sentMail {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sentMail(nil), s.msgs...)
}

// withMail turns on email in the test app, pointed at a fake server.
func (e *testEnv) withMail(t *testing.T) *fakeSMTP {
	srv := newFakeSMTP(t)
	s := e.app.settings()
	s.PublicURL = "https://files.example.com"
	s.SMTP = SMTP{Enabled: true, Host: "127.0.0.1", Port: srv.port(), Security: "none", From: "RaccVault <vault@example.com>"}
	if err := e.app.applySettings(s); err != nil {
		t.Fatal(err)
	}
	e.app.mail.delay = time.Hour // tests send with flushAlerts, so timing never matters
	return srv
}

func setEmail(t *testing.T, c *client, email string, n *Notify) {
	t.Helper()
	body := map[string]any{"email": email}
	if n != nil {
		body["notify"] = n
	}
	expectStatus(t, c.do("PATCH", "/api/me", body), http.StatusOK)
}

func TestAccountSettings(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("gina")
	var me struct {
		User         User `json:"user"`
		EmailEnabled bool `json:"email_enabled"`
	}
	c.get("/api/me").json(t, &me)
	if !me.User.Notify.Uploads || me.User.Notify.Downloads || !me.User.Notify.Storage {
		t.Errorf("default alerts = %+v", me.User.Notify)
	}
	if me.EmailEnabled {
		t.Error("email reported as enabled before an admin set it up")
	}
	for _, bad := range []string{"nope", "a@b", "Gina <g@example.com>"} {
		expectStatus(t, c.do("PATCH", "/api/me", map[string]any{"email": bad}), http.StatusBadRequest)
	}
	res := c.do("PATCH", "/api/me", map[string]any{"email": " gina@example.com ", "display_name": "Gina G", "notify": Notify{Downloads: true}})
	expectStatus(t, res, http.StatusOK)
	var u User
	res.json(t, &u)
	if u.Email != "gina@example.com" || u.DisplayName != "Gina G" || !u.Notify.Downloads || u.Notify.Uploads {
		t.Errorf("updated user = %+v", u)
	}
	// Users can't make themselves admin through this endpoint.
	c.do("PATCH", "/api/me", map[string]any{"is_admin": true, "quota_mb": 0})
	c.get("/api/me").json(t, &me)
	if me.User.IsAdmin {
		t.Fatal("PATCH /api/me escalated privileges")
	}
}

func TestEmailOnRequestUploadIsDigested(t *testing.T) {
	e := newTestEnv(t)
	mail := e.withMail(t)
	c := e.adminClient()
	setEmail(t, c, "owner@example.com", nil)
	req := createRequest(t, c, map[string]any{"title": "Wedding photos"})
	g := e.anon()
	for i := 0; i < 3; i++ {
		g.uploadVia("/r/"+req.Token+"/uploads", "img"+strconv.Itoa(i)+".jpg", []byte("jpeg"), "", "Aunt May")
	}
	e.app.flushAlerts()
	msgs := mail.sent()
	if len(msgs) != 1 {
		t.Fatalf("got %d emails, want 1 digest", len(msgs))
	}
	m := msgs[0]
	if m.From != "vault@example.com" || len(m.To) != 1 || m.To[0] != "owner@example.com" {
		t.Errorf("envelope = %+v", m)
	}
	for _, want := range []string{"Subject: =?utf-8?q?RaccVault:_3_files_received_in", "img0.jpg", "img2.jpg", "from Aunt May",
		"https://files.example.com/#files", "From: \"RaccVault\" <vault@example.com>"} {
		if !strings.Contains(m.Data, want) {
			t.Errorf("email lacks %q:\n%s", want, m.Data)
		}
	}
}

func TestEmailRespectsPreferences(t *testing.T) {
	e := newTestEnv(t)
	mail := e.withMail(t)
	c := e.adminClient()
	setEmail(t, c, "owner@example.com", &Notify{}) // everything off
	req := createRequest(t, c, map[string]any{"title": "Quiet"})
	e.anon().uploadVia("/r/"+req.Token+"/uploads", "a.txt", []byte("a"), "", "")
	f := c.upload("b.txt", []byte("b"), "")
	sh := c.share("files", f.ID, nil)
	e.anon().get("/s/" + sh.Token + "/download")
	e.app.flushAlerts()
	if n := len(mail.sent()); n != 0 {
		t.Errorf("sent %d emails to someone who turned alerts off", n)
	}

	// No address: nothing sent, nothing crashes.
	bob := e.newUser("bob")
	r2 := createRequest(t, bob, map[string]any{"title": "Bob's"})
	e.anon().uploadVia("/r/"+r2.Token+"/uploads", "a.txt", []byte("a"), "", "")
	e.app.flushAlerts()
	if n := len(mail.sent()); n != 0 {
		t.Errorf("sent %d emails to a user without an address", n)
	}
}

func TestEmailOnShareDownload(t *testing.T) {
	e := newTestEnv(t)
	mail := e.withMail(t)
	c := e.adminClient()
	setEmail(t, c, "owner@example.com", &Notify{Downloads: true})
	f := c.upload("contract.pdf", []byte("%PDF"), "")
	sh := c.share("files", f.ID, map[string]any{"max_downloads": 5})
	e.anon().get("/s/" + sh.Token + "/download")
	e.anon().get("/s/" + sh.Token + "/download")
	e.app.flushAlerts()
	msgs := mail.sent()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Data, "contract.pdf") || !strings.Contains(msgs[0].Data, "2 of 5 downloads used") {
		t.Fatalf("download emails = %+v", msgs)
	}
}

func TestEmailOnQuotaThreshold(t *testing.T) {
	e := newTestEnv(t)
	mail := e.withMail(t)
	admin := e.adminClient()
	c := e.newUser("hal")
	setEmail(t, c, "hal@example.com", nil)
	u, _ := e.app.store.checkPassword("hal", "hal-password")
	expectStatus(t, admin.do("PATCH", "/api/admin/users/"+itoa(u.ID), map[string]any{"quota_mb": 1}), http.StatusNoContent)

	c.upload("a.bin", payload("a", 500_000), "") // ~48%: no email
	e.app.flushAlerts()
	if len(mail.sent()) != 0 {
		t.Fatal("email sent below the threshold")
	}
	c.upload("b.bin", payload("b", 500_000), "") // crosses 90%
	c.upload("c.bin", payload("c", 10), "")      // still above: no repeat
	e.app.flushAlerts()
	msgs := mail.sent()
	if len(msgs) != 1 || !strings.Contains(msgs[0].Data, "of your 1.0 MB storage") {
		t.Fatalf("quota emails = %+v", msgs)
	}
}

func TestEmailOnMalware(t *testing.T) {
	e := newTestEnv(t)
	mail := e.withMail(t)
	admin := e.adminClient()
	setEmail(t, admin, "admin@example.com", nil)
	c := e.newUser("ivy")
	setEmail(t, c, "ivy@example.com", nil)
	f := c.upload("game.exe", []byte("bad"), "")
	e.app.alertMalware(e.app.store.fileOwner(f.ID), f.Name, "Win.Trojan.Test", false)
	e.app.flushAlerts()
	got := map[string]string{}
	for _, m := range mail.sent() {
		got[m.To[0]] = m.Data
	}
	if !strings.Contains(got["ivy@example.com"], "game.exe (Win.Trojan.Test), blocked") {
		t.Errorf("owner email:\n%s", got["ivy@example.com"])
	}
	if !strings.Contains(got["admin@example.com"], "owned by ivy") {
		t.Errorf("admin email:\n%s", got["admin@example.com"])
	}
}

func TestEmailFlushOnShutdown(t *testing.T) {
	e := newTestEnv(t)
	mail := e.withMail(t)
	e.app.mail.delay = time.Hour
	c := e.adminClient()
	setEmail(t, c, "owner@example.com", nil)
	req := createRequest(t, c, map[string]any{"title": "Late"})
	e.anon().uploadVia("/r/"+req.Token+"/uploads", "a.txt", []byte("a"), "", "")
	start := time.Now()
	e.app.flushAlerts()
	if time.Since(start) > 5*time.Second || len(mail.sent()) != 1 {
		t.Fatalf("flush on shutdown: %d emails after %v", len(mail.sent()), time.Since(start))
	}
}

func TestEmailHeaderInjection(t *testing.T) {
	e := newTestEnv(t)
	mail := e.withMail(t)
	c := e.adminClient()
	setEmail(t, c, "owner@example.com", nil)
	req := createRequest(t, c, map[string]any{"title": "Inbox"})
	e.anon().uploadVia("/r/"+req.Token+"/uploads", "x.txt", []byte("x"), "", "Eve\r\nBcc: victim@example.com")
	e.app.flushAlerts()
	msgs := mail.sent()
	if len(msgs) != 1 {
		t.Fatalf("emails = %d", len(msgs))
	}
	if strings.Contains(msgs[0].Data, "\r\nBcc:") || len(msgs[0].To) != 1 {
		t.Errorf("header injection got through:\n%s", msgs[0].Data)
	}
}

func TestSMTPSettings(t *testing.T) {
	e := newTestEnv(t)
	fake := newFakeSMTP(t)
	admin := e.adminClient()
	var got struct {
		Settings Settings `json:"settings"`
	}
	admin.get("/api/admin/settings").json(t, &got)
	s := got.Settings
	s.SMTP = SMTP{Enabled: true, Host: "smtp.example.com", Security: "tls", Username: "vault", Password: "app-password", From: "files@example.com"}
	expectStatus(t, admin.do("PUT", "/api/admin/settings", s), http.StatusOK)
	if p := e.app.settings().SMTP; p.Port != 465 || p.Password != "app-password" {
		t.Errorf("saved SMTP = %+v", p)
	}
	admin.get("/api/admin/settings").json(t, &got)
	if got.Settings.SMTP.Password != "" || !got.Settings.SMTP.HasPassword {
		t.Error("SMTP password leaked to the browser")
	}
	expectStatus(t, admin.do("PUT", "/api/admin/settings", got.Settings), http.StatusOK)
	if e.app.settings().SMTP.Password != "app-password" {
		t.Error("SMTP password lost on re-save")
	}
	bad := got.Settings
	bad.SMTP.From = "not an address"
	expectStatus(t, admin.do("PUT", "/api/admin/settings", bad), http.StatusBadRequest)

	// Test button: sends straight away using the form's (unsaved) values.
	var out struct {
		OK      bool   `json:"ok"`
		Message string `json:"message"`
	}
	res := admin.do("POST", "/api/admin/settings/test-email", map[string]any{
		"smtp": SMTP{Host: "127.0.0.1", Port: fake.port(), Security: "none", From: "files@example.com"}, "to": "me@example.com"})
	expectStatus(t, res, http.StatusOK)
	res.json(t, &out)
	if !out.OK || len(fake.sent()) != 1 {
		t.Fatalf("test email: %+v", out)
	}
	res = admin.do("POST", "/api/admin/settings/test-email", map[string]any{
		"smtp": SMTP{Host: "127.0.0.1", Port: 1, Security: "none", From: "files@example.com"}, "to": "me@example.com"})
	res.json(t, &out)
	if out.OK || !strings.Contains(out.Message, "can't reach") {
		t.Errorf("unreachable server: %+v", out)
	}
	expectStatus(t, e.newUser("joe").do("POST", "/api/admin/settings/test-email", map[string]any{}), http.StatusForbidden)
}

func TestSMTPAuthOverPlaintextIsRefusedRemotely(t *testing.T) {
	// net/smtp only sends a password without TLS to localhost.
	fake := newFakeSMTP(t)
	err := sendMail(SMTP{Host: "127.0.0.1", Port: fake.port(), Security: "none", Username: "u", Password: "p", From: "a@example.com"},
		[]string{"b@example.com"}, "hi", "body")
	if err != nil {
		t.Fatalf("localhost plaintext auth: %v", err)
	}
	if len(fake.auth) != 1 {
		t.Error("AUTH not sent")
	}
	// STARTTLS mode against a server without STARTTLS must fail, not downgrade.
	err = sendMail(SMTP{Host: "127.0.0.1", Port: fake.port(), Security: "starttls", From: "a@example.com"},
		[]string{"b@example.com"}, "hi", "body")
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Errorf("starttls downgrade: %v", err)
	}
}

func TestEmailDigestTimer(t *testing.T) {
	e := newTestEnv(t)
	mail := e.withMail(t)
	e.app.mail.delay = 20 * time.Millisecond
	c := e.adminClient()
	setEmail(t, c, "owner@example.com", nil)
	req := createRequest(t, c, map[string]any{"title": "Timer"})
	e.anon().uploadVia("/r/"+req.Token+"/uploads", "a.txt", []byte("a"), "", "")
	deadline := time.Now().Add(5 * time.Second)
	for len(mail.sent()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(mail.sent()) != 1 {
		t.Fatal("digest timer never sent the email")
	}
}
