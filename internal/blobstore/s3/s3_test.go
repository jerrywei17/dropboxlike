package s3

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"dropboxlike/internal/blobstore"
)

func testConfig() Config {
	return Config{
		Endpoint:       "http://minio:9000",
		PublicEndpoint: "http://localhost:9000",
		Region:         "us-east-1",
		Bucket:         "dbx-blocks",
		AccessKey:      "access",
		SecretKey:      "secret",
	}
}

// Presigning must work offline and use the public endpoint: the internal
// host (minio:9000) is unreachable from the desktop client.
func TestPresignUsesPublicEndpoint(t *testing.T) {
	s, err := New(testConfig())
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("hello"))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	put, err := s.PresignPut(ctx, "blocks/1/ab/abcd", 5, sum[:], 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(put.URL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "localhost:9000" {
		t.Errorf("host = %q, want localhost:9000", u.Host)
	}
	if put.Method != http.MethodPut {
		t.Errorf("method = %q", put.Method)
	}
	if got := u.Query().Get("X-Amz-Expires"); got != "900" {
		t.Errorf("X-Amz-Expires = %q", got)
	}
	signed := u.Query().Get("X-Amz-SignedHeaders")
	for _, h := range []string{"content-length", "x-amz-checksum-sha256", "host"} {
		if !strings.Contains(signed, h) {
			t.Errorf("signed headers %q missing %s", signed, h)
		}
	}
	if got := put.Header.Get("X-Amz-Checksum-Sha256"); got != base64.StdEncoding.EncodeToString(sum[:]) {
		t.Errorf("checksum header = %q", got)
	}
	if got := put.Header.Get("Content-Length"); got != "5" {
		t.Errorf("content-length header = %q", got)
	}

	get, err := s.PresignGet(ctx, "blocks/1/ab/abcd", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if u, _ := url.Parse(get.URL); u.Host != "localhost:9000" {
		t.Errorf("get host = %q", u.Host)
	}
}

func TestPresignPutValidates(t *testing.T) {
	s, err := New(testConfig())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PresignPut(context.Background(), "k", 1, []byte("short"), time.Minute); err == nil {
		t.Error("want error for bad hash length")
	}
}

func TestNewValidates(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"no bucket":    func(c *Config) { c.Bucket = "" },
		"no region":    func(c *Config) { c.Region = "" },
		"bad endpoint": func(c *Config) { c.Endpoint = "minio:9000" },
	} {
		cfg := testConfig()
		mutate(&cfg)
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

// TestIntegration runs against a real MinIO (e.g. `make deps`). It is skipped
// unless DBX_TEST_S3=1; it reads the usual DBX_BLOB_* variables.
func TestIntegration(t *testing.T) {
	if os.Getenv("DBX_TEST_S3") != "1" {
		t.Skip("set DBX_TEST_S3=1 and DBX_BLOB_* to run against MinIO")
	}
	cfg := Config{
		Endpoint:       os.Getenv("DBX_BLOB_ENDPOINT"),
		PublicEndpoint: os.Getenv("DBX_BLOB_PUBLIC_ENDPOINT"),
		Region:         "us-east-1",
		Bucket:         os.Getenv("DBX_BLOB_BUCKET"),
		AccessKey:      os.Getenv("DBX_BLOB_ACCESS_KEY"),
		SecretKey:      os.Getenv("DBX_BLOB_SECRET_KEY"),
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if ok, err := s.BucketExists(ctx); err != nil || !ok {
		t.Fatalf("bucket exists = %v, %v", ok, err)
	}

	data := make([]byte, 64<<10)
	_, _ = rand.Read(data)
	sum := sha256.Sum256(data)
	prefix := "test/" + base64.RawURLEncoding.EncodeToString(sum[:6]) + "/"
	key := prefix + "blob"
	t.Cleanup(func() { _ = s.Delete(context.Background(), key) })

	if _, err := s.Stat(ctx, key); !errors.Is(err, blobstore.ErrNotFound) {
		t.Fatalf("Stat before upload = %v, want ErrNotFound", err)
	}

	req, err := s.PresignPut(ctx, key, int64(len(data)), sum[:], time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	// Content that does not match the signed checksum must be rejected.
	tampered := bytes.Clone(data)
	tampered[0] ^= 0xff
	if code := do(t, req, tampered); code < 400 {
		t.Errorf("upload with wrong content = %d, want 4xx", code)
	}
	if code := do(t, req, data); code != http.StatusOK {
		t.Fatalf("upload = %d", code)
	}

	info, err := s.Stat(ctx, key)
	if err != nil || info.Size != int64(len(data)) {
		t.Fatalf("Stat = %+v, %v", info, err)
	}

	get, err := s.PresignGet(ctx, key, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(get.URL)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Equal(got, data) {
		t.Error("downloaded content differs")
	}

	var keys []string
	if err := s.List(ctx, prefix, func(b blobstore.BlobInfo) error { keys = append(keys, b.Key); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys[0] != key {
		t.Errorf("List = %v", keys)
	}

	if err := s.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, key); err != nil {
		t.Errorf("second Delete = %v, want nil", err)
	}
	if _, err := s.Stat(ctx, key); !errors.Is(err, blobstore.ErrNotFound) {
		t.Errorf("Stat after delete = %v", err)
	}
}

func do(t *testing.T, pr blobstore.PresignedRequest, body []byte) int {
	t.Helper()
	req, err := http.NewRequest(pr.Method, pr.URL, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range pr.Header {
		if strings.EqualFold(k, "Content-Length") {
			continue // set by net/http from the body
		}
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}
