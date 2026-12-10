package main

import (
	"strings"
	"testing"
	"time"
)

func TestSanitizeName(t *testing.T) {
	cases := map[string]string{
		"report.pdf":            "report.pdf",
		"../../etc/passwd":      "passwd",
		`C:\Users\me\photo.jpg`: "photo.jpg",
		"a/b/c.txt":             "c.txt",
		"bad\x00\x1fname\x7f":   "badname",
		"":                      "file",
		".":                     "file",
		"..":                    "file",
		"/":                     "file",
	}
	for in, want := range cases {
		if got := sanitizeName(in); got != want {
			t.Errorf("sanitizeName(%q) = %q, want %q", in, got, want)
		}
	}
	if got := sanitizeName(strings.Repeat("x", 300)); len(got) != 255 {
		t.Errorf("long name not truncated to 255, got %d", len(got))
	}
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"Photos", "my file.txt", " padded ", strings.Repeat("a", 255)} {
		if !validName(ok) {
			t.Errorf("validName(%q) = false", ok)
		}
	}
	for _, bad := range []string{"", "   ", ".", "..", "a/b", `a\b`, strings.Repeat("a", 256)} {
		if validName(bad) {
			t.Errorf("validName(%q) = true", bad)
		}
	}
}

func TestPreviewKind(t *testing.T) {
	cases := []struct{ name, want string }{
		{"a.png", "image"}, {"a.JPG", "image"}, {"a.mp4", "video"}, {"a.mp3", "audio"},
		{"a.pdf", "pdf"}, {"a.txt", "text"}, {"main.go", "text"}, {"notes.md", "text"},
		{"logo.svg", "text"}, // never rendered as an image: SVG can carry script
		{"a.zip", ""}, {"a.exe", ""}, {"noext", ""},
	}
	for _, c := range cases {
		if got := previewKind(c.name, detectMime(c.name)); got != c.want {
			t.Errorf("previewKind(%q) = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestDetectMime(t *testing.T) {
	if got := detectMime("x.unknownext"); got != "application/octet-stream" {
		t.Errorf("unknown extension: %q", got)
	}
	if got := detectMime("X.PNG"); got != "image/png" {
		t.Errorf("upper-case extension: %q", got)
	}
}

func TestHumanSize(t *testing.T) {
	cases := map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KB", 1536: "1.5 KB", 5 << 20: "5.0 MB", 3 << 40: "3.0 TB", 2048 << 40: "2048.0 TB"}
	for in, want := range cases {
		if got := humanSize(in); got != want {
			t.Errorf("humanSize(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestParseHours(t *testing.T) {
	if p, err := parseHours(0); err != nil || p != nil {
		t.Errorf("0 hours should mean never: %v %v", p, err)
	}
	p, err := parseHours(2)
	if err != nil || p == nil {
		t.Fatalf("parseHours(2): %v", err)
	}
	if d := *p - time.Now().Unix(); d < 7190 || d > 7210 {
		t.Errorf("2 hours from now is off by %ds", d-7200)
	}
	for _, bad := range []float64{-1, 24*365*10 + 1} {
		if _, err := parseHours(bad); err == nil {
			t.Errorf("parseHours(%v) should fail", bad)
		}
	}
}

func TestSplitSet(t *testing.T) {
	s := splitSet(" Admins, ops ,,")
	if len(s) != 2 || !s["admins"] || !s["ops"] {
		t.Errorf("splitSet = %v", s)
	}
}

func TestParseCIDRs(t *testing.T) {
	nets, err := parseCIDRs("10.0.0.0/8, 172.17.0.1, ::1")
	if err != nil || len(nets) != 3 {
		t.Fatalf("parseCIDRs: %v %v", nets, err)
	}
	if ones, _ := nets[1].Mask.Size(); ones != 32 {
		t.Errorf("bare IPv4 should become /32, got /%d", ones)
	}
	if ones, _ := nets[2].Mask.Size(); ones != 128 {
		t.Errorf("bare IPv6 should become /128, got /%d", ones)
	}
	if _, err := parseCIDRs("not-an-ip"); err == nil {
		t.Error("expected an error for garbage")
	}
}

func TestRateLimiter(t *testing.T) {
	l := newRateLimiter(3, time.Minute)
	for i := 0; i < 3; i++ {
		if !l.allow("k") {
			t.Fatalf("hit %d refused", i)
		}
	}
	if l.allow("k") {
		t.Error("4th hit allowed")
	}
	if !l.allow("other") {
		t.Error("keys must be independent")
	}
	short := newRateLimiter(1, 20*time.Millisecond)
	short.allow("k")
	time.Sleep(30 * time.Millisecond)
	if !short.allow("k") {
		t.Error("window did not slide")
	}
}

func TestShareActive(t *testing.T) {
	past, future, two := now()-10, now()+3600, int64(2)
	cases := []struct {
		sh   Share
		want bool
	}{
		{Share{}, true},
		{Share{ExpiresAt: &future}, true},
		{Share{ExpiresAt: &past}, false},
		{Share{MaxDownloads: &two, DownloadCount: 1}, true},
		{Share{MaxDownloads: &two, DownloadCount: 2}, false},
	}
	for i, c := range cases {
		if got := c.sh.Active(); got != c.want {
			t.Errorf("case %d: Active() = %v", i, got)
		}
	}
}

func TestRequestOpen(t *testing.T) {
	past, one := now()-1, int64(1)
	if !(&Request{}).Open() {
		t.Error("unlimited request should be open")
	}
	if (&Request{ExpiresAt: &past}).Open() {
		t.Error("expired request should be closed")
	}
	if (&Request{MaxFiles: &one, FileCount: 1}).Open() {
		t.Error("full request should be closed")
	}
}

func TestSettingsValidate(t *testing.T) {
	base := func() Settings { return Settings{PasswordLogin: true, ClamAV: ClamAV{OnInfected: "block"}} }

	s := base()
	s.PublicURL = " https://files.example.com/ "
	if err := s.validate(Settings{}); err != nil || s.PublicURL != "https://files.example.com" {
		t.Errorf("public URL not normalised: %q %v", s.PublicURL, err)
	}

	bad := []func(*Settings){
		func(s *Settings) { s.PublicURL = "files.example.com" },
		func(s *Settings) { s.MaxUploadMB = -1 },
		func(s *Settings) { s.PasswordLogin = false }, // locks everyone out
		func(s *Settings) { s.ForwardAuth = ForwardAuth{Enabled: true, Header: "Remote-User"} },
		func(s *Settings) { s.ForwardAuth = ForwardAuth{Enabled: true, Header: "", TrustedProxies: "10.0.0.1"} },
		func(s *Settings) { s.ClamAV = ClamAV{Enabled: true} },
		func(s *Settings) {
			s.Providers = []OIDCProvider{{Name: "X", ClientID: "c", Issuer: "ftp://x", ClientSecret: "s"}}
		},
		func(s *Settings) { s.Providers = []OIDCProvider{{Name: "X", ClientID: "c", Issuer: "https://x"}} }, // no secret
	}
	for i, mutate := range bad {
		s := base()
		mutate(&s)
		if err := s.validate(Settings{}); err == nil {
			t.Errorf("bad settings case %d accepted", i)
		}
	}

	// A provider saved without a secret keeps the old one.
	old := Settings{Providers: []OIDCProvider{{ID: "p1", ClientSecret: "kept"}}}
	s = base()
	s.Providers = []OIDCProvider{{ID: "p1", Name: "Pocket", ClientID: "c", Issuer: "https://id.example.com/"}}
	if err := s.validate(old); err != nil {
		t.Fatal(err)
	}
	if s.Providers[0].ClientSecret != "kept" || s.Providers[0].Issuer != "https://id.example.com" {
		t.Errorf("provider = %+v", s.Providers[0])
	}
	if r := s.redacted(); r.Providers[0].ClientSecret != "" || !r.Providers[0].HasSecret {
		t.Error("redacted() leaks the client secret")
	}
	if s.Providers[0].ClientSecret != "kept" {
		t.Error("redacted() modified the original")
	}
}
