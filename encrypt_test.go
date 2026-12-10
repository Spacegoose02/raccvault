package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
)

func testEncKey(t *testing.T) map[string]any {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub := k.PublicKey().Bytes() // 0x04 || X || Y
	b := base64.RawURLEncoding.EncodeToString
	return map[string]any{
		"public":  map[string]string{"kty": "EC", "crv": "P-256", "x": b(pub[1:33]), "y": b(pub[33:])},
		"wrapped": map[string]any{"v": 1, "kdf": "PBKDF2-SHA256", "iter": 600000, "salt": "c2FsdA", "iv": "aXY", "data": "ZGF0YQ"},
	}
}

func TestEncryptionKeySetup(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("erin")
	var got struct {
		Key *EncKey `json:"key"`
	}
	c.get("/api/me/encryption").json(t, &got)
	if got.Key != nil {
		t.Fatal("new users have no key")
	}
	// A request link can't be encrypted before there's a key.
	expectStatus(t, c.do("POST", "/api/requests", map[string]any{"title": "Docs", "encrypted": true}), http.StatusBadRequest)

	good := testEncKey(t)
	bad := []func(m map[string]any){
		func(m map[string]any) { m["public"].(map[string]string)["d"] = "c2VjcmV0" }, // private part
		func(m map[string]any) { m["public"].(map[string]string)["crv"] = "P-384" },
		func(m map[string]any) { m["public"].(map[string]string)["y"] = m["public"].(map[string]string)["x"] }, // not on the curve
		func(m map[string]any) { m["wrapped"].(map[string]any)["iter"] = 1000 },
		func(m map[string]any) { delete(m, "wrapped") },
	}
	for i, mut := range bad {
		k := testEncKey(t)
		mut(k)
		if r := c.do("PUT", "/api/me/encryption", k); r.StatusCode != http.StatusBadRequest {
			t.Errorf("bad key %d accepted: %d", i, r.StatusCode)
		}
	}
	expectStatus(t, c.do("PUT", "/api/me/encryption", good), http.StatusOK)
	c.get("/api/me/encryption").json(t, &got)
	if got.Key == nil || !strings.Contains(string(got.Key.Public), good["public"].(map[string]string)["x"]) {
		t.Fatalf("key = %+v", got.Key)
	}
	// Replacing it needs the account password.
	expectStatus(t, c.do("PUT", "/api/me/encryption", testEncKey(t)), http.StatusForbidden)
	k2 := testEncKey(t)
	k2["password"] = "wrong"
	expectStatus(t, c.do("PUT", "/api/me/encryption", k2), http.StatusForbidden)
	k2["password"] = "erin-password"
	expectStatus(t, c.do("PUT", "/api/me/encryption", k2), http.StatusOK)
	// Tokens can read it (the sync app could use it one day) but it's per user.
	var other struct {
		Key *EncKey `json:"key"`
	}
	e.newUser("finn").get("/api/me/encryption").json(t, &other)
	if other.Key != nil {
		t.Fatal("keys leaked between users")
	}
}

func TestEncryptedRequestLink(t *testing.T) {
	e := newTestEnv(t)
	c := e.newUser("gwen")
	key := testEncKey(t)
	expectStatus(t, c.do("PUT", "/api/me/encryption", key), http.StatusOK)
	var req Request
	r := c.do("POST", "/api/requests", map[string]any{"title": "Tax documents", "encrypted": true})
	expectStatus(t, r, http.StatusCreated)
	r.json(t, &req)
	if !req.Encrypted {
		t.Fatal("request not marked encrypted")
	}

	guest := e.anon()
	page := guest.get("/r/" + req.Token)
	expectStatus(t, page, http.StatusOK)
	x := key["public"].(map[string]string)["x"]
	if !strings.Contains(page.str(), "data-key=") || !strings.Contains(page.str(), x) || !strings.Contains(page.str(), "End-to-end encrypted") {
		t.Fatal("request page should carry the owner's public key")
	}
	if strings.Contains(page.str(), "c2FsdA") {
		t.Fatal("request page must not include the wrapped private key")
	}

	base := "/r/" + req.Token + "/uploads"
	// Plain names are refused up front.
	expectStatus(t, guest.do("POST", base, map[string]any{"name": "w2.pdf", "size": 10}), http.StatusBadRequest)
	// A .rvenc name with plain content is refused when it completes, and
	// nothing is kept.
	plain := []byte("%PDF-1.7 not encrypted at all")
	r = guest.do("POST", base, map[string]any{"name": "encrypted-x.rvenc", "size": len(plain)})
	expectStatus(t, r, http.StatusCreated)
	var up struct {
		ID string `json:"id"`
	}
	r.json(t, &up)
	r = guest.request("PATCH", base+"/"+up.ID, bytes.NewReader(plain), map[string]string{"Upload-Offset": "0", "Content-Type": "application/offset+octet-stream"})
	expectStatus(t, r, http.StatusBadRequest)
	if files := c.browse("").Files; len(files) != 0 {
		t.Fatalf("plain upload was kept: %s", names(files))
	}
	// A real encrypted file goes through.
	blob := append([]byte(encMagic), bytes.Repeat([]byte{0xAB}, 5000)...)
	f := guest.uploadVia(base, "encrypted-abc.rvenc", blob, "", "Accountant")
	if f.Name != "encrypted-abc.rvenc" || f.Preview != "" {
		t.Fatalf("file = %+v", f)
	}
	// Plain request links are unaffected.
	var plainReq Request
	c.do("POST", "/api/requests", map[string]any{"title": "Photos"}).json(t, &plainReq)
	if plainReq.Encrypted || strings.Contains(guest.get("/r/"+plainReq.Token).str(), "data-key=") {
		t.Fatal("plain link shows encryption")
	}
	guest.uploadVia("/r/"+plainReq.Token+"/uploads", "pic.jpg", []byte("jpeg"), "", "")
}
