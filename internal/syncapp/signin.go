// Package syncapp is the part of the RaccVault Sync desktop app that doesn't
// depend on Windows: signing in, remembering which folders to sync, and
// keeping them synced in the background.
package syncapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SignIn trades a username and password for an API token, the way the web
// app would, so nobody has to make one by hand.
type SignIn struct {
	Server string // set by FindServer
	Device string // names the token, e.g. the computer's name
	HTTP   *http.Client

	ticket  string
	cookies []*http.Cookie
}

// ErrNeedCode means the password was right and Code must be called next.
var ErrNeedCode = errors.New("enter the 6-digit code from your authenticator app")

// serverError is a refusal in the server's own words.
type serverError struct {
	status int
	msg    string
}

func (e *serverError) Error() string { return e.msg }

func (s *SignIn) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.Server+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "raccvault")
	req.Header.Set("User-Agent", "raccvault-sync-app")
	for _, c := range s.cookies {
		req.AddCookie(c)
	}
	hc := s.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		var e struct{ Error string }
		if json.Unmarshal(b, &e) != nil || e.Error == "" {
			e.Error = "the server answered " + res.Status
		}
		return &serverError{res.StatusCode, e.Error}
	}
	if c := res.Cookies(); len(c) > 0 {
		s.cookies = c
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(b, out); err != nil {
		return errNotRaccVault
	}
	return nil
}

var errNotRaccVault = errors.New("there's no RaccVault at that address")

// FindServer checks an address as people type it ("files.example.com",
// "192.168.1.10:8080") and sets s.Server to the full one. Without http:// or
// https:// it tries https. It falls back to unencrypted http only for
// addresses on the local network, because the password is sent next.
func (s *SignIn) FindServer(ctx context.Context, addr string) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return errors.New("enter your RaccVault address, the one you open in your browser")
	}
	try := []string{addr}
	explicit := strings.Contains(addr, "://")
	if !explicit {
		try = []string{"https://" + addr}
	}
	u, err := url.Parse(try[0])
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("that doesn't look like a web address")
	}
	local := isLocal(u.Hostname())
	if !explicit && local {
		try = append(try, "http://"+addr)
	}
	var first error
	for _, t := range try {
		u, _ := url.Parse(t)
		// Only the origin: people paste addresses with a page or #hash on the end.
		s.Server = u.Scheme + "://" + u.Host
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		var opt struct {
			PasswordLogin *bool `json:"password_login"`
		}
		err := s.call(cctx, "GET", "/api/auth/options", nil, &opt)
		cancel()
		if err == nil && opt.PasswordLogin != nil {
			if !*opt.PasswordLogin {
				return ErrNoPasswordLogin
			}
			return nil
		}
		var se *serverError
		if err == nil || errors.As(err, &se) {
			err = errNotRaccVault
		}
		if first == nil || errors.Is(err, errNotRaccVault) {
			first = err
		}
	}
	s.Server = ""
	if errors.Is(first, errNotRaccVault) {
		return first
	}
	if !explicit && !local {
		return fmt.Errorf("can't connect securely to %s. Check the address and that the server is on (%s)", u.Host, shortNetError(first))
	}
	return fmt.Errorf("can't connect to %s. Check the address and that the server is on (%s)", u.Host, shortNetError(first))
}

// ErrNoPasswordLogin means the server only offers single sign-on.
var ErrNoPasswordLogin = errors.New("this server only allows single sign-on. In RaccVault, open Account, create an API token with full access, and paste it as the password")

func isLocal(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
	}
	host = strings.ToLower(host)
	if !strings.Contains(host, ".") {
		return true // "tower", "localhost"
	}
	for _, s := range []string{".local", ".lan", ".home", ".internal", ".home.arpa"} {
		if strings.HasSuffix(host, s) {
			return true
		}
	}
	return false
}

func shortNetError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "no answer"
	}
	return err.Error()
}

// Password signs in. It returns a new API token, or ErrNeedCode for accounts
// with two-factor sign-in.
func (s *SignIn) Password(ctx context.Context, user, pass string) (string, error) {
	var out struct {
		TwoFactor bool `json:"two_factor"`
		Ticket    string
	}
	if err := s.call(ctx, "POST", "/api/login", map[string]string{"username": user, "password": pass}, &out); err != nil {
		return "", err
	}
	if out.TwoFactor {
		s.ticket = out.Ticket
		return "", ErrNeedCode
	}
	return s.token(ctx)
}

// Code finishes a two-factor sign-in with an authenticator or recovery code.
func (s *SignIn) Code(ctx context.Context, code string) (string, error) {
	if err := s.call(ctx, "POST", "/api/login/2fa", map[string]string{"ticket": s.ticket, "code": code}, nil); err != nil {
		return "", err
	}
	return s.token(ctx)
}

// token makes the app's own API token and ends the web session.
func (s *SignIn) token(ctx context.Context) (string, error) {
	name := "Sync app"
	if s.Device != "" {
		name += " on " + s.Device
	}
	var t struct{ Token string }
	err := s.call(ctx, "POST", "/api/tokens", map[string]any{"name": name}, &t)
	s.call(ctx, "POST", "/api/logout", nil, nil)
	s.cookies = nil
	if err == nil && t.Token == "" {
		err = errNotRaccVault
	}
	return t.Token, err
}
