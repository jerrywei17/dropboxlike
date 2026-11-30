// Package blobstore defines the object-storage abstraction used by all server
// code. Business code depends only on BlobStore; the SDKs live in the backend
// packages (s3 for MinIO, gcs for Google Cloud Storage). See design.md §12.2.
//
// Clients never receive storage credentials, only presigned requests.
package blobstore

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// ErrNotFound is returned by Stat when the object does not exist.
var ErrNotFound = errors.New("blobstore: object not found")

// BlobInfo describes a stored object.
type BlobInfo struct {
	Key     string
	Size    int64
	ModTime time.Time
}

// PresignedRequest is an HTTP request the client performs directly against
// the object store. Every header in Header is covered by the signature and
// must be sent unchanged, otherwise the store rejects the request.
type PresignedRequest struct {
	Method string
	URL    string
	Header http.Header
}

// BlobStore is the only way server code talks to object storage.
type BlobStore interface {
	// PresignPut returns a request that uploads exactly size bytes whose
	// SHA-256 is sha256 to key. The store rejects any other content.
	PresignPut(ctx context.Context, key string, size int64, sha256 []byte, ttl time.Duration) (PresignedRequest, error)
	// PresignGet returns a request that downloads key.
	PresignGet(ctx context.Context, key string, ttl time.Duration) (PresignedRequest, error)
	// Stat returns ErrNotFound if key does not exist.
	Stat(ctx context.Context, key string) (BlobInfo, error)
	// Delete removes key. Deleting a missing key is not an error.
	Delete(ctx context.Context, key string) error
	// List calls fn for every object under prefix, stopping at fn's first error.
	List(ctx context.Context, prefix string, fn func(BlobInfo) error) error
}
