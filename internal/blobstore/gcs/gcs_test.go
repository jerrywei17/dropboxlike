package gcs

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"dropboxlike/internal/blobstore"
)

// The canonical request is the part GCS recomputes; any byte off and every
// upload fails with a signature mismatch, so pin it exactly.
func TestCanonicalRequest(t *testing.T) {
	got, signed := canonicalRequest("PUT", "/b/blocks/1/ab/x", map[string]string{
		"x-goog-date":           "20261201T090000Z",
		"host":                  host,
		"content-length":        "5",
		"x-goog-content-sha256": "abcd",
	}, "abcd")
	want := "PUT\n/b/blocks/1/ab/x\n\n" +
		"content-length:5\nhost:storage.googleapis.com\nx-goog-content-sha256:abcd\nx-goog-date:20261201T090000Z\n" +
		"\ncontent-length;host;x-goog-content-sha256;x-goog-date\nabcd"
	if got != want {
		t.Errorf("canonical request:\n%q\nwant\n%q", got, want)
	}
	if signed != "content-length;host;x-goog-content-sha256;x-goog-date" {
		t.Errorf("signed headers = %q", signed)
	}
}

func TestEscapePath(t *testing.T) {
	for in, want := range map[string]string{
		"blocks/1/ab/abcdef": "blocks/1/ab/abcdef",
		"e2e/x y/a+b":        "e2e/x%20y/a%2Bb",
		"a/ü":                "a/%C3%BC",
	} {
		if got := escapePath(in); got != want {
			t.Errorf("escapePath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPresignPut(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var signedInput []byte
	s := &Store{
		bucket: "dbx-blocks",
		signer: "signer@p.iam.gserviceaccount.com",
		now:    func() time.Time { return time.Date(2026, 12, 1, 9, 30, 5, 0, time.FixedZone("x", 8*3600)) },
		sign: func(_ context.Context, b []byte) ([]byte, error) {
			signedInput = b
			d := sha256.Sum256(b)
			return rsa.SignPKCS1v15(nil, key, crypto.SHA256, d[:])
		},
	}
	sum := sha256.Sum256([]byte("hello"))
	pr, err := s.PresignPut(context.Background(), "blocks/7/2c/f00", 5, sum[:], 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Method != http.MethodPut || pr.URL != "https://storage.googleapis.com/dbx-blocks/blocks/7/2c/f00" {
		t.Errorf("request = %s %s", pr.Method, pr.URL)
	}
	hexSum := hex.EncodeToString(sum[:])
	for k, want := range map[string]string{
		"Content-Length":        "5",
		"X-Goog-Content-Sha256": hexSum,
		"X-Goog-Date":           "20261201T013005Z", // UTC
	} {
		if got := pr.Header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	auth := pr.Header.Get("Authorization")
	prefix := "GOOG4-RSA-SHA256 Credential=signer@p.iam.gserviceaccount.com/20261201/auto/storage/goog4_request, " +
		"SignedHeaders=content-length;host;x-goog-content-sha256;x-goog-date, Signature="
	if !strings.HasPrefix(auth, prefix) {
		t.Fatalf("Authorization = %q", auth)
	}

	canonical, _ := canonicalRequest("PUT", "/dbx-blocks/blocks/7/2c/f00", map[string]string{
		"content-length": "5", "host": host, "x-goog-content-sha256": hexSum, "x-goog-date": "20261201T013005Z",
	}, hexSum)
	d := sha256.Sum256([]byte(canonical))
	wantInput := "GOOG4-RSA-SHA256\n20261201T013005Z\n20261201/auto/storage/goog4_request\n" + hex.EncodeToString(d[:])
	if string(signedInput) != wantInput {
		t.Errorf("string to sign = %q, want %q", signedInput, wantInput)
	}
	sig, err := hex.DecodeString(strings.TrimPrefix(auth, prefix))
	if err != nil {
		t.Fatal(err)
	}
	si := sha256.Sum256(signedInput)
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, si[:], sig); err != nil {
		t.Errorf("signature does not verify: %v", err)
	}
}

func TestPresignPutValidates(t *testing.T) {
	s := &Store{bucket: "b", signer: "s", now: time.Now, sign: func(context.Context, []byte) ([]byte, error) { return nil, nil }}
	ctx := context.Background()
	sum := sha256.Sum256(nil)
	if _, err := s.PresignPut(ctx, "k", 1, []byte("short"), time.Minute); err == nil {
		t.Error("want error for bad hash length")
	}
	if _, err := s.PresignPut(ctx, "k", -1, sum[:], time.Minute); err == nil {
		t.Error("want error for negative size")
	}
	if _, err := s.PresignPut(ctx, "k", 1, sum[:], MaxPutTTL+time.Second); err == nil {
		t.Error("want error for ttl beyond the header-signing window")
	}
}

// testStore returns a Store on a real bucket, or skips. Needs ADC that can
// call signBlob as DBX_TEST_GCS_SIGNER and use DBX_TEST_GCS_BUCKET.
func testStore(t *testing.T) *Store {
	t.Helper()
	bucket, signer := os.Getenv("DBX_TEST_GCS_BUCKET"), os.Getenv("DBX_TEST_GCS_SIGNER")
	if bucket == "" || signer == "" {
		t.Skip("set DBX_TEST_GCS_BUCKET and DBX_TEST_GCS_SIGNER to run against GCS")
	}
	s, err := New(context.Background(), Config{Bucket: bucket, Signer: signer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func testBlob(t *testing.T, s *Store) (key string, data []byte, sum [32]byte) {
	t.Helper()
	data = make([]byte, 256<<10)
	_, _ = rand.Read(data)
	sum = sha256.Sum256(data)
	key = "test/" + base64.RawURLEncoding.EncodeToString(sum[:6]) + "/blob"
	t.Cleanup(func() { _ = s.Delete(context.Background(), key) })
	return key, data, sum
}

// TestIntegration is the proof behind design.md §12.2: GCS itself rejects a
// body that does not match the signed SHA-256 and stores nothing.
func TestIntegration(t *testing.T) {
	s := testStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	key, data, sum := testBlob(t, s)

	if _, err := s.Stat(ctx, key); !errors.Is(err, blobstore.ErrNotFound) {
		t.Fatalf("Stat before upload = %v, want ErrNotFound", err)
	}
	req, err := s.PresignPut(ctx, key, int64(len(data)), sum[:], MaxPutTTL)
	if err != nil {
		t.Fatal(err)
	}

	tampered := bytes.Clone(data)
	tampered[len(tampered)/2] ^= 0xff
	if code, body := do(t, req, tampered, nil); code < 400 || code >= 500 {
		t.Errorf("upload with wrong content = %d, want 4xx: %s", code, body)
	} else {
		t.Logf("wrong content rejected: %d %s", code, body)
	}
	if code, body := do(t, req, data[:len(data)-1], nil); code < 400 || code >= 500 {
		t.Errorf("upload with wrong length = %d, want 4xx: %s", code, body)
	}
	if code, body := do(t, req, data, func(h http.Header) { h.Del("X-Goog-Content-Sha256") }); code < 400 || code >= 500 {
		t.Errorf("upload without x-goog-content-sha256 = %d, want 4xx: %s", code, body)
	}
	if _, err := s.Stat(ctx, key); !errors.Is(err, blobstore.ErrNotFound) {
		t.Fatalf("Stat after rejected uploads = %v, want ErrNotFound", err)
	}

	if code, body := do(t, req, data, nil); code != http.StatusOK {
		t.Fatalf("upload = %d: %s", code, body)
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
	if resp.StatusCode != http.StatusOK || !bytes.Equal(got, data) {
		t.Errorf("download = %d, equal %v", resp.StatusCode, bytes.Equal(got, data))
	}

	prefix := strings.TrimSuffix(key, "blob")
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

// TestIntegrationWindow pins how long a header-signed request lives, which
// MaxPutTTL (and URLTTL in blockstore) must not exceed.
func TestIntegrationWindow(t *testing.T) {
	s := testStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, c := range []struct {
		age time.Duration
		ok  bool
	}{
		{MaxPutTTL - time.Minute, true},
		{MaxPutTTL + 5*time.Minute, false},
	} {
		key, data, sum := testBlob(t, s)
		s.now = func() time.Time { return time.Now().Add(-c.age) }
		req, err := s.PresignPut(ctx, key, int64(len(data)), sum[:], MaxPutTTL)
		if err != nil {
			t.Fatal(err)
		}
		code, body := do(t, req, data, nil)
		if ok := code == http.StatusOK; ok != c.ok {
			t.Errorf("signed %s ago: %d, want ok=%v: %s", c.age, code, c.ok, body)
		} else {
			t.Logf("signed %s ago: %d", c.age, code)
		}
	}
	s.now = time.Now
}

func do(t *testing.T, pr blobstore.PresignedRequest, body []byte, edit func(http.Header)) (int, string) {
	t.Helper()
	req, err := http.NewRequest(pr.Method, pr.URL, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range pr.Header {
		if strings.EqualFold(k, "Content-Length") {
			continue // set by net/http from the body; still signed
		}
		req.Header[k] = v
	}
	if edit != nil {
		edit(req.Header)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	resp.Body.Close()
	return resp.StatusCode, string(b)
}
