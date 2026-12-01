// Package gcs implements blobstore.BlobStore on Google Cloud Storage.
//
// Uploads are not query-string signed URLs: those carry UNSIGNED-PAYLOAD, so
// GCS could check only MD5 / CRC32C, never the block's SHA-256. Instead the
// server signs a header-authenticated V4 request (GOOG4-RSA-SHA256) whose
// payload hash and x-goog-content-sha256 are the block hash; GCS verifies the
// body against it, so an object that exists is an object whose content was
// verified (design.md §4.2, §12.2). This holds only for a single-request PUT:
// resumable uploads ignore x-goog-content-sha256 and must never be used.
//
// Signing uses IAM signBlob on behalf of a service account, so no key is
// stored anywhere: locally the caller's ADC needs
// roles/iam.serviceAccountTokenCreator on that account, on GKE the pod's
// Workload Identity account signs for itself.
package gcs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	credentials "cloud.google.com/go/iam/credentials/apiv1"
	"cloud.google.com/go/iam/credentials/apiv1/credentialspb"
	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"

	"dropboxlike/internal/blobstore"
)

const (
	host      = "storage.googleapis.com"
	algorithm = "GOOG4-RSA-SHA256"

	// MaxPutTTL is how long a header-authenticated request stays valid: GCS
	// accepts it only within a fixed window around x-goog-date, so the TTL
	// cannot be chosen freely. The integration test checks the window.
	MaxPutTTL = 15 * time.Minute
)

// Config holds the GCS settings.
type Config struct {
	Bucket string
	// Signer is the service account email whose key signs requests (through
	// IAM signBlob). Its permissions on the bucket are what the signed
	// requests get.
	Signer string
}

// Store is a GCS-backed blobstore.BlobStore.
type Store struct {
	bucket string
	signer string
	client *storage.Client
	iam    *credentials.IamCredentialsClient
	sign   func(ctx context.Context, b []byte) ([]byte, error)
	now    func() time.Time
}

var _ blobstore.BlobStore = (*Store)(nil)

// New creates a Store with Application Default Credentials. It does not
// contact GCS.
func New(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("gcs: bucket is required")
	}
	if cfg.Signer == "" {
		return nil, errors.New("gcs: signer service account is required")
	}
	client, err := storage.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("gcs: storage client: %w", err)
	}
	iam, err := credentials.NewIamCredentialsClient(ctx)
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("gcs: iam credentials client: %w", err)
	}
	s := &Store{bucket: cfg.Bucket, signer: cfg.Signer, client: client, iam: iam, now: time.Now}
	s.sign = s.signBlob
	return s, nil
}

// Close releases the API clients.
func (s *Store) Close() error {
	return errors.Join(s.client.Close(), s.iam.Close())
}

func (s *Store) signBlob(ctx context.Context, b []byte) ([]byte, error) {
	resp, err := s.iam.SignBlob(ctx, &credentialspb.SignBlobRequest{
		Name:    "projects/-/serviceAccounts/" + s.signer,
		Payload: b,
	})
	if err != nil {
		return nil, fmt.Errorf("gcs: sign blob: %w", err)
	}
	return resp.GetSignedBlob(), nil
}

// PresignPut signs a single-request PUT whose Content-Length and payload
// SHA-256 are part of the signature, so GCS stores nothing but the declared
// content.
func (s *Store) PresignPut(ctx context.Context, key string, size int64, sum []byte, ttl time.Duration) (blobstore.PresignedRequest, error) {
	if len(sum) != sha256.Size {
		return blobstore.PresignedRequest{}, fmt.Errorf("gcs: sha256 must be 32 bytes, got %d", len(sum))
	}
	if size < 0 {
		return blobstore.PresignedRequest{}, fmt.Errorf("gcs: negative size %d", size)
	}
	if ttl > MaxPutTTL {
		return blobstore.PresignedRequest{}, fmt.Errorf("gcs: put ttl %s exceeds the %s window of header-signed requests", ttl, MaxPutTTL)
	}
	now := s.now().UTC()
	payload := hex.EncodeToString(sum)
	headers := map[string]string{
		"content-length":        strconv.FormatInt(size, 10),
		"host":                  host,
		"x-goog-content-sha256": payload,
		"x-goog-date":           now.Format("20060102T150405Z"),
	}
	path := "/" + s.bucket + "/" + escapePath(key)
	canonical, signed := canonicalRequest(http.MethodPut, path, headers, payload)
	scope := now.Format("20060102") + "/auto/storage/goog4_request"
	digest := sha256.Sum256([]byte(canonical))
	toSign := strings.Join([]string{algorithm, headers["x-goog-date"], scope, hex.EncodeToString(digest[:])}, "\n")

	sig, err := s.sign(ctx, []byte(toSign))
	if err != nil {
		return blobstore.PresignedRequest{}, err
	}
	h := http.Header{}
	h.Set("Authorization", fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		algorithm, s.signer, scope, signed, hex.EncodeToString(sig)))
	h.Set("Content-Length", headers["content-length"])
	h.Set("X-Goog-Content-Sha256", payload)
	h.Set("X-Goog-Date", headers["x-goog-date"])
	return blobstore.PresignedRequest{Method: http.MethodPut, URL: "https://" + host + path, Header: h}, nil
}

// canonicalRequest builds the V4 canonical request (no query string) and the
// signed-headers list; header names must already be lowercase.
func canonicalRequest(method, path string, headers map[string]string, payload string) (canonical, signed string) {
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, k := range names {
		b.WriteString(k + ":" + strings.TrimSpace(headers[k]) + "\n")
	}
	signed = strings.Join(names, ";")
	return strings.Join([]string{method, path, "", b.String(), signed, payload}, "\n"), signed
}

// escapePath percent-encodes an object name for the request path, keeping
// '/' as a separator (RFC 3986 unreserved characters stay as they are).
func escapePath(key string) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = strings.ReplaceAll(url.PathEscape(p), "+", "%2B")
	}
	return strings.Join(parts, "/")
}

// PresignGet returns a query-string signed GET URL; clients verify the
// downloaded block against its hash themselves.
func (s *Store) PresignGet(ctx context.Context, key string, ttl time.Duration) (blobstore.PresignedRequest, error) {
	u, err := s.client.Bucket(s.bucket).SignedURL(key, &storage.SignedURLOptions{
		GoogleAccessID: s.signer,
		SignBytes:      func(b []byte) ([]byte, error) { return s.sign(ctx, b) },
		Method:         http.MethodGet,
		Expires:        s.now().Add(ttl),
		Scheme:         storage.SigningSchemeV4,
	})
	if err != nil {
		return blobstore.PresignedRequest{}, fmt.Errorf("gcs: presign get: %w", err)
	}
	return blobstore.PresignedRequest{Method: http.MethodGet, URL: u, Header: http.Header{}}, nil
}

// Stat returns blobstore.ErrNotFound for a missing key.
func (s *Store) Stat(ctx context.Context, key string) (blobstore.BlobInfo, error) {
	a, err := s.client.Bucket(s.bucket).Object(key).Attrs(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return blobstore.BlobInfo{}, blobstore.ErrNotFound
	}
	if err != nil {
		return blobstore.BlobInfo{}, fmt.Errorf("gcs: stat: %w", err)
	}
	return blobstore.BlobInfo{Key: a.Name, Size: a.Size, ModTime: a.Updated}, nil
}

// Delete removes key; a missing key is not an error.
func (s *Store) Delete(ctx context.Context, key string) error {
	err := s.client.Bucket(s.bucket).Object(key).Delete(ctx)
	if err != nil && !errors.Is(err, storage.ErrObjectNotExist) {
		return fmt.Errorf("gcs: delete: %w", err)
	}
	return nil
}

// List walks every object under prefix.
func (s *Store) List(ctx context.Context, prefix string, fn func(blobstore.BlobInfo) error) error {
	q := &storage.Query{Prefix: prefix}
	if err := q.SetAttrSelection([]string{"Name", "Size", "Updated"}); err != nil {
		return fmt.Errorf("gcs: list: %w", err)
	}
	it := s.client.Bucket(s.bucket).Objects(ctx, q)
	for {
		a, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("gcs: list: %w", err)
		}
		if err := fn(blobstore.BlobInfo{Key: a.Name, Size: a.Size, ModTime: a.Updated}); err != nil {
			return err
		}
	}
}
