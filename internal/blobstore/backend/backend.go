// Package backend opens the BlobStore selected by DBX_BLOB_BACKEND. It is the
// only place that knows every implementation, so commands share one switch.
package backend

import (
	"context"
	"fmt"

	"dropboxlike/internal/blobstore"
	"dropboxlike/internal/blobstore/gcs"
	"dropboxlike/internal/blobstore/s3"
	"dropboxlike/internal/config"
)

// Open returns the configured store and a function that releases it. The
// caller must have checked config.RequireBlob.
func Open(ctx context.Context, cfg config.Blob) (blobstore.BlobStore, func() error, error) {
	switch cfg.Backend {
	case "s3":
		s, err := s3.New(s3.Config{
			Endpoint:       cfg.Endpoint,
			PublicEndpoint: cfg.PublicEndpoint,
			Region:         cfg.Region,
			Bucket:         cfg.Bucket,
			AccessKey:      cfg.AccessKey,
			SecretKey:      cfg.SecretKey,
		})
		return s, func() error { return nil }, err
	case "gcs":
		s, err := gcs.New(ctx, gcs.Config{Bucket: cfg.Bucket, Signer: cfg.Signer})
		if err != nil {
			return nil, nil, err
		}
		return s, s.Close, nil
	default:
		return nil, nil, fmt.Errorf("blob backend %q is not supported", cfg.Backend)
	}
}
