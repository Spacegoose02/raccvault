package main

import (
	"bytes"
	"crypto/ecdh"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
)

// Browser-encrypted request links.
//
// Each person can set up an encryption key in their browser: an ECDH P-256
// key pair whose private half is wrapped with a passphrase (PBKDF2 +
// AES-GCM) before it is sent here. The server only ever stores the public
// key and the wrapped private key, so it can't read encrypted uploads.
//
// On an encrypted request link the uploader's browser encrypts each file
// for the owner's public key (ephemeral ECDH, HKDF-SHA256, AES-256-GCM in
// 1 MiB chunks) before it leaves their machine, file name included. The
// owner's browser unwraps the private key with the passphrase and decrypts
// on download. See web/static/rvcrypto.js for the file format.

const migrationV8 = `
ALTER TABLE users ADD COLUMN enc_key TEXT;
ALTER TABLE requests ADD COLUMN encrypted INTEGER NOT NULL DEFAULT 0;
`

const (
	encMagic = "RVENC01\n"
	encExt   = ".rvenc"
)

// EncKey is what's stored: the public key and the passphrase-wrapped
// private key, both opaque to the server apart from validation.
type EncKey struct {
	Public  json.RawMessage `json:"public"`  // JWK {kty:"EC", crv:"P-256", x, y}
	Wrapped json.RawMessage `json:"wrapped"` // {v, kdf, iter, salt, iv, data}
	Created int64           `json:"created_at"`
}

type pubJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	D   string `json:"d"`
}

// validatePublicJWK makes sure the key is a real P-256 public key and
// nothing more (no private part sent by mistake).
func validatePublicJWK(raw json.RawMessage) error {
	var k pubJWK
	if err := json.Unmarshal(raw, &k); err != nil {
		return errors.New("public key isn't valid JSON")
	}
	if k.Kty != "EC" || k.Crv != "P-256" || k.D != "" {
		return errors.New("public key must be a P-256 public key")
	}
	x, err1 := base64.RawURLEncoding.DecodeString(k.X)
	y, err2 := base64.RawURLEncoding.DecodeString(k.Y)
	if err1 != nil || err2 != nil || len(x) != 32 || len(y) != 32 {
		return errors.New("public key coordinates are invalid")
	}
	pt := append([]byte{4}, append(x, y...)...)
	if _, err := ecdh.P256().NewPublicKey(pt); err != nil {
		return errors.New("public key isn't on the P-256 curve")
	}
	return nil
}

func validateWrapped(raw json.RawMessage) error {
	var w struct {
		V    int    `json:"v"`
		Kdf  string `json:"kdf"`
		Iter int    `json:"iter"`
		Salt string `json:"salt"`
		IV   string `json:"iv"`
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &w); err != nil || w.V != 1 || w.Kdf != "PBKDF2-SHA256" || w.Iter < 100000 ||
		w.Salt == "" || w.IV == "" || w.Data == "" || len(raw) > 8<<10 {
		return errors.New("wrapped private key is invalid")
	}
	return nil
}

func (s *Store) getEncKey(userID int64) (*EncKey, error) {
	var raw sql.NullString
	if err := s.db.QueryRow(`SELECT enc_key FROM users WHERE id=?`, userID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if !raw.Valid || raw.String == "" {
		return nil, nil
	}
	var k EncKey
	if err := json.Unmarshal([]byte(raw.String), &k); err != nil {
		return nil, err
	}
	return &k, nil
}

func (a *App) handleGetEncKey(w http.ResponseWriter, r *http.Request, u *User) {
	k, err := a.store.getEncKey(u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": k})
}

func (a *App) handlePutEncKey(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct {
		Public   json.RawMessage `json:"public"`
		Wrapped  json.RawMessage `json:"wrapped"`
		Password string          `json:"password"`
		Code     string          `json:"code"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	if err := validatePublicJWK(body.Public); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateWrapped(body.Wrapped); err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	old, err := a.store.getEncKey(u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	// Replacing a key makes earlier encrypted files unreadable, so it needs
	// the account password (or a 2FA code) when there is one.
	if old != nil && (u.HasPassword || a.store.has2FA(u.ID)) {
		ok, err := a.requireReauth(u, body.Password, body.Code)
		if err != nil {
			serverError(w, err)
			return
		}
		if !ok {
			httpError(w, http.StatusForbidden, "enter your account password to replace your encryption key")
			return
		}
	}
	k := EncKey{Public: body.Public, Wrapped: body.Wrapped, Created: now()}
	if _, err := a.store.db.Exec(`UPDATE users SET enc_key=? WHERE id=?`, mustJSON(k), u.ID); err != nil {
		serverError(w, err)
		return
	}
	action := "encryption.setup"
	if old != nil {
		action = "encryption.replace"
	}
	a.audit(r, u, action, "", "")
	writeJSON(w, http.StatusOK, map[string]any{"key": k})
}

// checkEncrypted makes sure an upload to an encrypted request link really
// is an encrypted file, so a broken or hostile client can't slip plain
// files in.
func (a *App) checkEncrypted(up *Upload) error {
	f, err := os.Open(a.partPath(up.ID))
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, len(encMagic))
	if _, err := io.ReadFull(f, head); err != nil || !bytes.Equal(head, []byte(encMagic)) {
		return httpErr{http.StatusBadRequest, "this link only accepts files encrypted in the browser"}
	}
	return nil
}

func isEncryptedName(name string) bool { return strings.HasSuffix(strings.ToLower(name), encExt) }
