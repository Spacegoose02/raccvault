package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	"rsc.io/qr"
)

// Two-factor sign-in with an authenticator app (TOTP, RFC 6238) plus
// single-use recovery codes. It protects password sign-ins; single sign-on
// providers do their own second factor.

const migrationV7 = `
ALTER TABLE users ADD COLUMN totp_secret TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN totp_pending TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN totp_last_step INTEGER NOT NULL DEFAULT 0;
CREATE TABLE recovery_codes (
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	code_hash TEXT NOT NULL,
	PRIMARY KEY (user_id, code_hash)
);
`


var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

func newTOTPSecret() string {
	b := make([]byte, 20)
	rand.Read(b)
	return b32.EncodeToString(b)
}

func totpAt(secret string, step int64) string {
	key, err := b32.DecodeString(strings.ToUpper(strings.ReplaceAll(secret, " ", "")))
	if err != nil {
		return ""
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	m := hmac.New(sha1.New, key)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", v%1000000)
}

// checkTOTP accepts the current code or one step either side (clock drift)
// and returns the matching step, which must be newer than lastStep so a
// code can't be replayed.
func checkTOTP(secret, code string, lastStep int64, t time.Time) (int64, bool) {
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	if len(code) != 6 {
		return 0, false
	}
	now := t.Unix() / 30
	for _, s := range []int64{now - 1, now, now + 1} {
		if s > lastStep && subtle.ConstantTimeCompare([]byte(totpAt(secret, s)), []byte(code)) == 1 {
			return s, true
		}
	}
	return 0, false
}

func (s *Store) totp(userID int64) (secret, pending string, last int64, err error) {
	err = s.db.QueryRow(`SELECT totp_secret, totp_pending, totp_last_step FROM users WHERE id=?`, userID).Scan(&secret, &pending, &last)
	return
}

func (s *Store) has2FA(userID int64) bool {
	sec, _, _, err := s.totp(userID)
	return err == nil && sec != ""
}

func normCode(c string) string {
	return strings.ToLower(strings.NewReplacer(" ", "", "-", "").Replace(strings.TrimSpace(c)))
}

// verifySecondFactor checks an authenticator code or a recovery code (used up).
func (s *Store) verifySecondFactor(userID int64, code string) (bool, error) {
	secret, _, last, err := s.totp(userID)
	if err != nil {
		return false, err
	}
	if step, ok := checkTOTP(secret, code, last, time.Now()); ok {
		// Conditional update: two requests racing with the same code can't both win.
		r, err := s.db.Exec(`UPDATE users SET totp_last_step=? WHERE id=? AND totp_last_step<?`, step, userID, step)
		if err != nil {
			return false, err
		}
		n, _ := r.RowsAffected()
		return n == 1, nil
	}
	r, err := s.db.Exec(`DELETE FROM recovery_codes WHERE user_id=? AND code_hash=?`, userID, hashToken(normCode(code)))
	if err != nil {
		return false, err
	}
	n, _ := r.RowsAffected()
	return n == 1, nil
}

func (s *Store) newRecoveryCodes(userID int64) ([]string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM recovery_codes WHERE user_id=?`, userID); err != nil {
		return nil, err
	}
	codes := make([]string, 10)
	for i := range codes {
		raw := strings.ToLower(b32.EncodeToString(randBytes(5)))[:8]
		codes[i] = raw[:4] + "-" + raw[4:]
		if _, err := tx.Exec(`INSERT INTO recovery_codes(user_id, code_hash) VALUES(?,?)`, userID, hashToken(normCode(codes[i]))); err != nil {
			return nil, err
		}
	}
	return codes, tx.Commit()
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func (s *Store) recoveryLeft(userID int64) int {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM recovery_codes WHERE user_id=?`, userID).Scan(&n)
	return n
}

func (s *Store) disable2FA(userID int64) error {
	if _, err := s.db.Exec(`UPDATE users SET totp_secret='', totp_pending='', totp_last_step=0 WHERE id=?`, userID); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM recovery_codes WHERE user_id=?`, userID)
	return err
}

// ---------- login tickets ----------
// After a correct password, a short-lived signed ticket stands in for the
// password while the person types their code.

type loginTicket struct {
	UserID int64 `json:"u"`
	Exp    int64 `json:"e"`
}

func (a *App) issueTicket(userID int64) string {
	b, _ := json.Marshal(loginTicket{userID, time.Now().Add(5 * time.Minute).Unix()})
	return base64.RawURLEncoding.EncodeToString(b) + "." + a.sign(b)
}

func (a *App) readTicket(t string) (int64, bool) {
	payload, sig, ok := strings.Cut(t, ".")
	if !ok {
		return 0, false
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil || !hmac.Equal([]byte(sig), []byte(a.sign(b))) {
		return 0, false
	}
	var lt loginTicket
	if json.Unmarshal(b, &lt) != nil || lt.Exp < time.Now().Unix() {
		return 0, false
	}
	return lt.UserID, true
}

func (a *App) handleLogin2FA(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Requested-With") != "raccvault" {
		httpError(w, http.StatusForbidden, "missing X-Requested-With header")
		return
	}
	if !a.limiter.allow("login:" + clientIP(r)) {
		httpError(w, http.StatusTooManyRequests, "too many attempts, try again in a minute")
		return
	}
	var body struct{ Ticket, Code string }
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	uid, ok := a.readTicket(body.Ticket)
	if !ok {
		httpError(w, http.StatusUnauthorized, "that took too long; sign in again")
		return
	}
	u, err := a.store.getUser(uid)
	if err != nil || u == nil || u.Disabled {
		httpError(w, http.StatusUnauthorized, "sign in again")
		return
	}
	ok, err = a.store.verifySecondFactor(uid, body.Code)
	if err != nil {
		serverError(w, err)
		return
	}
	if !ok {
		a.auditAs(r, u.ID, u.Username, "login.failed", "2fa", "")
		httpError(w, http.StatusUnauthorized, "wrong code")
		return
	}
	if err := a.startSession(w, u); err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "login", "password + 2fa", "")
	writeJSON(w, http.StatusOK, u)
}

// ---------- account endpoints ----------

func (a *App) handle2FAStatus(w http.ResponseWriter, r *http.Request, u *User) {
	writeJSON(w, http.StatusOK, map[string]any{"enabled": a.store.has2FA(u.ID), "recovery_left": a.store.recoveryLeft(u.ID),
		"applies": u.HasPassword})
}

func (a *App) handle2FASetup(w http.ResponseWriter, r *http.Request, u *User) {
	if a.store.has2FA(u.ID) {
		httpError(w, http.StatusConflict, "two-factor sign-in is already on")
		return
	}
	secret := newTOTPSecret()
	if _, err := a.store.db.Exec(`UPDATE users SET totp_pending=? WHERE id=?`, secret, u.ID); err != nil {
		serverError(w, err)
		return
	}
	issuer := "RaccVault"
	if pu := a.settings().PublicURL; pu != "" {
		if p, err := url.Parse(pu); err == nil {
			issuer = "RaccVault (" + p.Host + ")"
		}
	}
	otp := "otpauth://totp/" + url.PathEscape(issuer+":"+u.Username) + "?" + url.Values{
		"secret": {secret}, "issuer": {issuer}, "algorithm": {"SHA1"}, "digits": {"6"}, "period": {"30"}}.Encode()
	code, err := qr.Encode(otp, qr.M)
	if err != nil {
		serverError(w, err)
		return
	}
	code.Scale = 6
	writeJSON(w, http.StatusOK, map[string]any{"secret": secret, "otpauth": otp,
		"qr": "data:image/png;base64," + base64.StdEncoding.EncodeToString(code.PNG())})
}

func (a *App) handle2FAEnable(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct{ Code string }
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	_, pending, _, err := a.store.totp(u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	if pending == "" {
		httpError(w, http.StatusBadRequest, "start the setup first")
		return
	}
	step, ok := checkTOTP(pending, body.Code, 0, time.Now())
	if !ok {
		httpError(w, http.StatusBadRequest, "that code doesn't match; check the time on your phone and try the next code")
		return
	}
	if _, err := a.store.db.Exec(`UPDATE users SET totp_secret=totp_pending, totp_pending='', totp_last_step=? WHERE id=?`, step, u.ID); err != nil {
		serverError(w, err)
		return
	}
	codes, err := a.store.newRecoveryCodes(u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "2fa.enable", u.Username, "")
	writeJSON(w, http.StatusOK, map[string]any{"recovery_codes": codes})
}

// requireReauth checks a current password or 2FA code for sensitive changes.
func (a *App) requireReauth(u *User, password, code string) (bool, error) {
	if code != "" && a.store.has2FA(u.ID) {
		return a.store.verifySecondFactor(u.ID, code)
	}
	if password != "" {
		var hash string
		if err := a.store.db.QueryRow(`SELECT password_hash FROM users WHERE id=?`, u.ID).Scan(&hash); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil, nil
	}
	return false, nil
}

func (a *App) handle2FADisable(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct{ Password, Code string }
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	ok, err := a.requireReauth(u, body.Password, body.Code)
	if err != nil {
		serverError(w, err)
		return
	}
	if !ok {
		httpError(w, http.StatusForbidden, "enter your password or a current code to turn this off")
		return
	}
	if err := a.store.disable2FA(u.ID); err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "2fa.disable", u.Username, "")
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handle2FARecovery(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct{ Password, Code string }
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	if !a.store.has2FA(u.ID) {
		httpError(w, http.StatusBadRequest, "two-factor sign-in is off")
		return
	}
	if ok, err := a.requireReauth(u, body.Password, body.Code); err != nil || !ok {
		httpError(w, http.StatusForbidden, "enter your password or a current code")
		return
	}
	codes, err := a.store.newRecoveryCodes(u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "2fa.recovery_codes", u.Username, strconv.Itoa(len(codes))+" new codes")
	writeJSON(w, http.StatusOK, map[string]any{"recovery_codes": codes})
}
