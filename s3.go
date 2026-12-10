package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A small S3 client (AWS Signature V4) for offsite backups. It covers what
// backups need: put (with multipart for large files), get, head, delete and
// list, and works with AWS, Backblaze B2, Wasabi, Cloudflare R2, MinIO and
// other S3-compatible services.

type S3Settings struct {
	Enabled   bool   `json:"enabled"`
	Endpoint  string `json:"endpoint"` // https://s3.us-west-004.backblazeb2.com
	Region    string `json:"region"`
	Bucket    string `json:"bucket"`
	Prefix    string `json:"prefix"` // folder inside the bucket, e.g. raccvault/
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key,omitempty"`
	HasSecret bool   `json:"has_secret"`
	PathStyle bool   `json:"path_style"` // MinIO and most self-hosted servers
	Keep      int    `json:"keep"`
}

func (s *S3Settings) validate() error {
	s.Endpoint = strings.TrimRight(strings.TrimSpace(s.Endpoint), "/")
	s.Bucket, s.Region, s.AccessKey = strings.TrimSpace(s.Bucket), strings.TrimSpace(s.Region), strings.TrimSpace(s.AccessKey)
	s.Prefix = strings.Trim(strings.TrimSpace(s.Prefix), "/")
	for _, ch := range s.Prefix {
		if !(ch == '/' || ch == '-' || ch == '_' || ch == '.' || ('a' <= ch && ch <= 'z') || ('A' <= ch && ch <= 'Z') || ('0' <= ch && ch <= '9')) {
			return errors.New("S3: the folder inside the bucket may only use letters, numbers, / - _ and .")
		}
	}
	if s.Prefix != "" {
		s.Prefix += "/"
	}
	if s.Keep < 1 {
		s.Keep = 7
	}
	if s.Region == "" {
		s.Region = "us-east-1"
	}
	if !s.Enabled {
		return nil
	}
	u, err := url.Parse(s.Endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" {
		return errors.New("S3: the endpoint must look like https://s3.example.com")
	}
	if s.Bucket == "" || s.AccessKey == "" {
		return errors.New("S3: bucket and access key are required")
	}
	return nil
}

type s3Client struct {
	cfg  S3Settings
	hc   *http.Client
	now  func() time.Time
	part int64 // multipart part size
}

func newS3(cfg S3Settings) *s3Client {
	return &s3Client{cfg: cfg, hc: &http.Client{Timeout: 0}, now: time.Now, part: s3PartSize}
}

const unsignedPayload = "UNSIGNED-PAYLOAD"

// s3PartSize is the multipart chunk size (a variable so tests can shrink it).
var s3PartSize int64 = 64 << 20

func (c *s3Client) objectURL(key string, q url.Values) *url.URL {
	u, _ := url.Parse(c.cfg.Endpoint)
	key = c.cfg.Prefix + key
	if c.cfg.PathStyle {
		u.Path = "/" + c.cfg.Bucket + "/" + key
	} else {
		u.Host = c.cfg.Bucket + "." + u.Host
		u.Path = "/" + key
	}
	u.RawPath = awsEscape(u.Path) // so the URL and the signature encode it the same way
	u.RawQuery = canonicalQuery(q)
	return u
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var cq []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			cq = append(cq, strings.ReplaceAll(awsEscape(k), "/", "%2F")+"="+strings.ReplaceAll(awsEscape(v), "/", "%2F"))
		}
	}
	return strings.Join(cq, "&")
}

// awsEscape encodes a path the way SigV4 wants (RFC 3986, "/" kept).
func awsEscape(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		ch := p[i]
		if ('A' <= ch && ch <= 'Z') || ('a' <= ch && ch <= 'z') || ('0' <= ch && ch <= '9') || strings.IndexByte("-_.~/", ch) >= 0 {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

func hmacSHA(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return m.Sum(nil)
}

// sign adds SigV4 headers. payloadHash is the hex SHA-256 of the body or
// UNSIGNED-PAYLOAD.
func (c *s3Client) sign(req *http.Request, payloadHash string) {
	t := c.now().UTC()
	amzDate := t.Format("20060102T150405Z")
	day := t.Format("20060102")
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	req.Header.Set("Host", req.URL.Host)

	var names []string
	for k := range req.Header {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "range" || lk == "content-md5" || lk == "content-type" || strings.HasPrefix(lk, "x-amz-") {
			names = append(names, lk)
		}
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, n := range names {
		v := req.Header.Get(n)
		if n == "host" {
			v = req.URL.Host
		}
		canonHeaders.WriteString(n + ":" + strings.TrimSpace(v) + "\n")
	}
	signed := strings.Join(names, ";")
	canonical := strings.Join([]string{req.Method, awsEscape(req.URL.Path), canonicalQuery(req.URL.Query()),
		canonHeaders.String(), signed, payloadHash}, "\n")
	scope := day + "/" + c.cfg.Region + "/s3/aws4_request"
	h := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(h[:])
	k := hmacSHA([]byte("AWS4"+c.cfg.SecretKey), day)
	k = hmacSHA(k, c.cfg.Region)
	k = hmacSHA(k, "s3")
	k = hmacSHA(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA(k, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+c.cfg.AccessKey+"/"+scope+
		", SignedHeaders="+signed+", Signature="+sig)
}

type s3Error struct {
	Status  int
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func (e *s3Error) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("S3: HTTP %d", e.Status)
	}
	return fmt.Sprintf("S3: %s (%s)", e.Message, e.Code)
}

func isNotFound(err error) bool {
	var se *s3Error
	return errors.As(err, &se) && se.Status == http.StatusNotFound
}

// do sends a request. body may be nil; it must be re-readable from the
// start for retries, so callers pass a ReadSeeker.
func (c *s3Client) do(ctx context.Context, method, key string, q url.Values, body io.ReadSeeker, size int64, hdr map[string]string) (*http.Response, error) {
	var last error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt*attempt) * time.Second):
			}
			if body != nil {
				body.Seek(0, io.SeekStart)
			}
		}
		u := c.objectURL(key, q)
		req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
		if err != nil {
			return nil, err
		}
		if body != nil {
			req.Body = io.NopCloser(body)
			req.ContentLength = size
			req.GetBody = func() (io.ReadCloser, error) { body.Seek(0, io.SeekStart); return io.NopCloser(body), nil }
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		payload := unsignedPayload
		if body == nil {
			payload = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		}
		c.sign(req, payload)
		res, err := c.hc.Do(req)
		if err != nil {
			last = err
			continue
		}
		if res.StatusCode < 300 {
			return res, nil
		}
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		res.Body.Close()
		se := &s3Error{Status: res.StatusCode}
		xml.Unmarshal(b, se)
		if res.StatusCode >= 500 || res.StatusCode == 429 {
			last = se
			continue
		}
		return nil, se
	}
	return nil, last
}

func (c *s3Client) putBytes(ctx context.Context, key string, b []byte) error {
	res, err := c.do(ctx, "PUT", key, nil, bytes.NewReader(b), int64(len(b)), nil)
	if err == nil {
		res.Body.Close()
	}
	return err
}

// putFile uploads a file, in parts when it's large.
func (c *s3Client) putFile(ctx context.Context, key, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() <= c.part {
		res, err := c.do(ctx, "PUT", key, nil, f, fi.Size(), nil)
		if err == nil {
			res.Body.Close()
		}
		return err
	}
	res, err := c.do(ctx, "POST", key, url.Values{"uploads": {""}}, nil, 0, nil)
	if err != nil {
		return err
	}
	var init struct {
		UploadID string `xml:"UploadId"`
	}
	err = xml.NewDecoder(res.Body).Decode(&init)
	res.Body.Close()
	if err != nil || init.UploadID == "" {
		return fmt.Errorf("S3: couldn't start a multipart upload: %v", err)
	}
	abort := func() {
		if r, err := c.do(context.Background(), "DELETE", key, url.Values{"uploadId": {init.UploadID}}, nil, 0, nil); err == nil {
			r.Body.Close()
		}
	}
	type part struct {
		Number int    `xml:"PartNumber"`
		ETag   string `xml:"ETag"`
	}
	var parts []part
	for n, off := 1, int64(0); off < fi.Size(); n, off = n+1, off+c.part {
		size := min(c.part, fi.Size()-off)
		sec := io.NewSectionReader(f, off, size)
		res, err := c.do(ctx, "PUT", key, url.Values{"partNumber": {strconv.Itoa(n)}, "uploadId": {init.UploadID}}, sec, size, nil)
		if err != nil {
			abort()
			return err
		}
		res.Body.Close()
		parts = append(parts, part{Number: n, ETag: res.Header.Get("ETag")})
	}
	body, _ := xml.Marshal(struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Parts   []part   `xml:"Part"`
	}{Parts: parts})
	res, err = c.do(ctx, "POST", key, url.Values{"uploadId": {init.UploadID}}, bytes.NewReader(body), int64(len(body)),
		map[string]string{"Content-Type": "application/xml"})
	if err != nil {
		abort()
		return err
	}
	// Some servers report errors inside a 200 response.
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if bytes.Contains(b, []byte("<Error>")) {
		abort()
		se := &s3Error{Status: 500}
		xml.Unmarshal(b, se)
		return se
	}
	return nil
}

func (c *s3Client) get(ctx context.Context, key string) (io.ReadCloser, error) {
	res, err := c.do(ctx, "GET", key, nil, nil, 0, nil)
	if err != nil {
		return nil, err
	}
	return res.Body, nil
}

func (c *s3Client) del(ctx context.Context, key string) error {
	res, err := c.do(ctx, "DELETE", key, nil, nil, 0, nil)
	if err == nil {
		res.Body.Close()
	}
	return err
}

type s3Object struct {
	Key  string `xml:"Key"`
	Size int64  `xml:"Size"`
}

// list returns every object under prefix (relative to the configured
// prefix), following continuation tokens.
func (c *s3Client) list(ctx context.Context, prefix string) ([]s3Object, error) {
	var out []s3Object
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {c.cfg.Prefix + prefix}, "max-keys": {"1000"}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		saved := c.cfg.Prefix
		c.cfg.Prefix = ""
		res, err := c.do(ctx, "GET", "", q, nil, 0, nil)
		c.cfg.Prefix = saved
		if err != nil {
			return nil, err
		}
		var page struct {
			Contents  []s3Object `xml:"Contents"`
			Truncated bool       `xml:"IsTruncated"`
			Next      string     `xml:"NextContinuationToken"`
		}
		err = xml.NewDecoder(res.Body).Decode(&page)
		res.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("S3 list: %w", err)
		}
		for _, o := range page.Contents {
			o.Key = strings.TrimPrefix(o.Key, c.cfg.Prefix)
			out = append(out, o)
		}
		if !page.Truncated || page.Next == "" {
			return out, nil
		}
		token = page.Next
	}
}
