package blobstore

import (
	"context"
	"strings"
	"time"
)

// Prefixed returns a BlobStore that keeps every key of s under prefix, so
// several users of one bucket cannot see or delete each other's objects
// (tests next to a development environment, for example). Keys passed in
// and returned are without the prefix.
func Prefixed(s BlobStore, prefix string) BlobStore { return prefixed{s, prefix} }

type prefixed struct {
	s      BlobStore
	prefix string
}

func (p prefixed) PresignPut(ctx context.Context, key string, size int64, sha256 []byte, ttl time.Duration) (PresignedRequest, error) {
	return p.s.PresignPut(ctx, p.prefix+key, size, sha256, ttl)
}

func (p prefixed) PresignGet(ctx context.Context, key string, ttl time.Duration) (PresignedRequest, error) {
	return p.s.PresignGet(ctx, p.prefix+key, ttl)
}

func (p prefixed) Stat(ctx context.Context, key string) (BlobInfo, error) {
	info, err := p.s.Stat(ctx, p.prefix+key)
	info.Key = strings.TrimPrefix(info.Key, p.prefix)
	return info, err
}

func (p prefixed) Delete(ctx context.Context, key string) error {
	return p.s.Delete(ctx, p.prefix+key)
}

func (p prefixed) List(ctx context.Context, prefix string, fn func(BlobInfo) error) error {
	return p.s.List(ctx, p.prefix+prefix, func(info BlobInfo) error {
		info.Key = strings.TrimPrefix(info.Key, p.prefix)
		return fn(info)
	})
}
