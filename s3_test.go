package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The examples from AWS's "Signature Calculations for the Authorization
// Header" documentation for S3.
func TestS3SignatureAWSExamples(t *testing.T) {
	c := newS3(S3Settings{Endpoint: "https://s3.amazonaws.com", Region: "us-east-1", Bucket: "examplebucket",
		AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"})
	c.now = func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) }
	empty := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	cases := []struct {
		key  string
		q    url.Values
		hdr  map[string]string
		want string
	}{
		{"test.txt", nil, map[string]string{"Range": "bytes=0-9"}, "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"},
		{"", url.Values{"lifecycle": {""}}, nil, "fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543"},
		{"", url.Values{"max-keys": {"2"}, "prefix": {"J"}}, nil, "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	}
	for _, tc := range cases {
		req, _ := http.NewRequest("GET", c.objectURL(tc.key, tc.q).String(), nil)
		for k, v := range tc.hdr {
			req.Header.Set(k, v)
		}
		c.sign(req, empty)
		if got := req.Header.Get("Authorization"); !strings.HasSuffix(got, "Signature="+tc.want) {
			t.Errorf("%s %v: %s", tc.key, tc.q, got)
		}
	}
}

func TestS3SettingsValidation(t *testing.T) {
	for _, s := range []S3Settings{
		{Enabled: true, Endpoint: "s3.example.com", Bucket: "b", AccessKey: "k"},
		{Enabled: true, Endpoint: "https://s3.example.com/path", Bucket: "b", AccessKey: "k"},
		{Enabled: true, Endpoint: "https://s3.example.com", AccessKey: "k"},
		{Enabled: true, Endpoint: "https://s3.example.com", Bucket: "b", AccessKey: "k", Prefix: "my backups"},
	} {
		if err := s.validate(); err == nil {
			t.Errorf("%+v accepted", s)
		}
	}
	ok := S3Settings{Enabled: true, Endpoint: " https://s3.example.com/ ", Bucket: "b", AccessKey: "k", Prefix: "/raccvault/"}
	if err := ok.validate(); err != nil || ok.Prefix != "raccvault/" || ok.Endpoint != "https://s3.example.com" || ok.Region != "us-east-1" {
		t.Fatalf("%+v %v", ok, err)
	}
}
