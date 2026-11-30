// Package s3 implements blobstore.BlobStore on the S3 API via minio-go. It is
// used with MinIO locally.
package s3

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"dropboxlike/internal/blobstore"
)

// Config holds the S3 connection settings.
type Config struct {
	// Endpoint is used for server-side calls (Stat, Delete, List).
	Endpoint string
	// PublicEndpoint is the host written into presigned URLs; it must be
	// reachable by clients. The host is part of the signature, so URLs
	// cannot be rewritten after signing.
	PublicEndpoint string
	Region         string
	Bucket         string
	AccessKey      string
	SecretKey      string
}

// Store is an S3-backed blobstore.BlobStore.
type Store struct {
	bucket string
	client *minio.Client // talks to Endpoint
	signer *minio.Client // signs URLs for PublicEndpoint; never dials
}

var _ blobstore.BlobStore = (*Store)(nil)

// New creates a Store. It does not contact the object store.
func New(cfg Config) (*Store, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("s3: bucket is required")
	}
	if cfg.Region == "" {
		// Presigning needs the region; with it set, minio-go never calls
		// GetBucketLocation, so the signer does not need network access.
		return nil, errors.New("s3: region is required")
	}
	public := cfg.PublicEndpoint
	if public == "" {
		public = cfg.Endpoint
	}
	client, err := newClient(cfg.Endpoint, cfg)
	if err != nil {
		return nil, fmt.Errorf("s3: endpoint: %w", err)
	}
	signer, err := newClient(public, cfg)
	if err != nil {
		return nil, fmt.Errorf("s3: public endpoint: %w", err)
	}
	return &Store{bucket: cfg.Bucket, client: client, signer: signer}, nil
}

func newClient(endpoint string, cfg Config) (*minio.Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	if u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("want http(s)://host[:port], got %q", endpoint)
	}
	return minio.New(u.Host, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure: u.Scheme == "https",
		Region: cfg.Region,
	})
}

// PresignPut binds Content-Length and x-amz-checksum-sha256 into the
// signature, so the store accepts only the declared content.
func (s *Store) PresignPut(ctx context.Context, key string, size int64, sha256 []byte, ttl time.Duration) (blobstore.PresignedRequest, error) {
	if len(sha256) != 32 {
		return blobstore.PresignedRequest{}, fmt.Errorf("s3: sha256 must be 32 bytes, got %d", len(sha256))
	}
	if size < 0 {
		return blobstore.PresignedRequest{}, fmt.Errorf("s3: negative size %d", size)
	}
	h := http.Header{}
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	h.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(sha256))
	u, err := s.signer.PresignHeader(ctx, http.MethodPut, s.bucket, key, ttl, nil, h)
	if err != nil {
		return blobstore.PresignedRequest{}, fmt.Errorf("s3: presign put: %w", err)
	}
	return blobstore.PresignedRequest{Method: http.MethodPut, URL: u.String(), Header: h}, nil
}

// PresignGet returns a presigned GET request.
func (s *Store) PresignGet(ctx context.Context, key string, ttl time.Duration) (blobstore.PresignedRequest, error) {
	u, err := s.signer.PresignedGetObject(ctx, s.bucket, key, ttl, nil)
	if err != nil {
		return blobstore.PresignedRequest{}, fmt.Errorf("s3: presign get: %w", err)
	}
	return blobstore.PresignedRequest{Method: http.MethodGet, URL: u.String(), Header: http.Header{}}, nil
}

// Stat returns blobstore.ErrNotFound for a missing key.
func (s *Store) Stat(ctx context.Context, key string) (blobstore.BlobInfo, error) {
	info, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		if minio.ToErrorResponse(err).Code == minio.NoSuchKey {
			return blobstore.BlobInfo{}, blobstore.ErrNotFound
		}
		return blobstore.BlobInfo{}, fmt.Errorf("s3: stat: %w", err)
	}
	return blobstore.BlobInfo{Key: info.Key, Size: info.Size, ModTime: info.LastModified}, nil
}

// Delete removes key; S3 treats deleting a missing key as success.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("s3: delete: %w", err)
	}
	return nil
}

// List walks every object under prefix.
func (s *Store) List(ctx context.Context, prefix string, fn func(blobstore.BlobInfo) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // stops the listing goroutine if fn fails early
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if obj.Err != nil {
			return fmt.Errorf("s3: list: %w", obj.Err)
		}
		if err := fn(blobstore.BlobInfo{Key: obj.Key, Size: obj.Size, ModTime: obj.LastModified}); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// BucketExists reports whether the configured bucket exists. Used by
// readiness checks and integration tests.
func (s *Store) BucketExists(ctx context.Context) (bool, error) {
	return s.client.BucketExists(ctx, s.bucket)
}
