// Package transfer moves whole folders between the local disk and the
// server: chunking, two-phase commit, and parallel block transfer through
// presigned URLs. It is the M1 one-shot upload/download; the sync engine of
// M2 builds on the same pieces.
package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"time"

	dbxv1 "dropboxlike/proto/dbx/v1"
)

// Defaults from design.md §7.6.
const (
	DefaultUploadParallel   = 4
	DefaultDownloadParallel = 8
	blockAttempts           = 5
)

// errExpired means the presigned URL is no longer accepted; get a new one.
var errExpired = errors.New("presigned URL rejected (expired)")

// permanent marks an error that retrying cannot fix.
type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }

// retry runs fn with exponential backoff and jitter until it succeeds,
// returns a permanent error, or attempts run out.
func retry(ctx context.Context, attempts int, fn func() error) error {
	delay := time.Second
	var err error
	for i := 0; i < attempts; i++ {
		if err = fn(); err == nil {
			return nil
		}
		var p permanent
		if errors.As(err, &p) || errors.Is(err, errExpired) || ctx.Err() != nil {
			return err
		}
		if i == attempts-1 {
			break
		}
		sleep := delay/2 + rand.N(delay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sleep):
		}
		delay = min(delay*2, 5*time.Minute)
	}
	return err
}

func newRequest(ctx context.Context, t *dbxv1.BlockTransfer, body []byte) (*http.Request, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, t.GetMethod(), t.GetUrl(), r)
	if err != nil {
		return nil, permanent{err}
	}
	for k, v := range t.GetHeaders() {
		if http.CanonicalHeaderKey(k) == "Content-Length" {
			continue // set through ContentLength; it is still signed
		}
		req.Header.Set(k, v)
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	return req, nil
}

func statusError(resp *http.Response) error {
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	err := fmt.Errorf("object store: %s: %s", resp.Status, bytes.TrimSpace(msg))
	switch {
	case resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: %v", errExpired, err)
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout:
		return err
	default:
		return permanent{err}
	}
}

// putBlock uploads one block with its presigned request.
func putBlock(ctx context.Context, hc *http.Client, t *dbxv1.BlockTransfer, data []byte) error {
	return retry(ctx, blockAttempts, func() error {
		req, err := newRequest(ctx, t, data)
		if err != nil {
			return err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return statusError(resp)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	})
}

// getBlock downloads one block into buf (resized to size) and verifies
// its hash, so a corrupt or wrong object is never written to disk.
func getBlock(ctx context.Context, hc *http.Client, t *dbxv1.BlockTransfer, size int64, buf []byte) ([]byte, error) {
	err := retry(ctx, blockAttempts, func() error {
		req, err := newRequest(ctx, t, nil)
		if err != nil {
			return err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return statusError(resp)
		}
		buf = buf[:0]
		w := bytes.NewBuffer(buf)
		n, err := io.Copy(w, io.LimitReader(resp.Body, size+1))
		if err != nil {
			return err
		}
		buf = w.Bytes()
		if n != size {
			return fmt.Errorf("block has %d bytes, want %d", n, size)
		}
		if sum := sha256.Sum256(buf); !bytes.Equal(sum[:], t.GetHash()) {
			return errors.New("downloaded block does not match its hash")
		}
		return nil
	})
	return buf, err
}

// NewHTTPClient returns the client used for block transfers.
func NewHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 32
	return &http.Client{Transport: tr, Timeout: 5 * time.Minute}
}
