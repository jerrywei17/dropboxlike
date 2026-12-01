package transfer

import (
	"context"
	"io"
	"net/http"

	"golang.org/x/time/rate"
)

// Bandwidth limits (design.md §7.6): one token bucket for uploads and one
// for downloads, shared by every block transfer of an HTTP client made by
// NewLimitedHTTPClient. Metadata calls (gRPC) are not limited.

// limitBurst is the most read at once while limited.
const limitBurst = 64 << 10

// Limits holds the upload and download limits; change them at any time,
// transfers in progress follow.
type Limits struct {
	up, down *rate.Limiter
}

// NewLimits returns unlimited limits.
func NewLimits() *Limits {
	return &Limits{up: rate.NewLimiter(rate.Inf, limitBurst), down: rate.NewLimiter(rate.Inf, limitBurst)}
}

// Set sets the limits in bytes per second; 0 or less is unlimited.
func (l *Limits) Set(up, down int64) {
	set(l.up, up)
	set(l.down, down)
}

func set(lim *rate.Limiter, bps int64) {
	if bps <= 0 {
		lim.SetLimit(rate.Inf)
		return
	}
	lim.SetLimit(rate.Limit(bps))
}

// Get returns the limits in bytes per second (0: unlimited).
func (l *Limits) Get() (up, down int64) { return get(l.up), get(l.down) }

func get(lim *rate.Limiter) int64 {
	if lim.Limit() == rate.Inf {
		return 0
	}
	return int64(lim.Limit())
}

// NewLimitedHTTPClient is NewHTTPClient with request bodies (uploads) and
// response bodies (downloads) read no faster than l allows.
func NewLimitedHTTPClient(l *Limits) *http.Client {
	c := NewHTTPClient()
	c.Transport = &limitedTransport{base: c.Transport, l: l}
	return c
}

type limitedTransport struct {
	base http.RoundTripper
	l    *Limits
}

func (t *limitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil && req.Body != http.NoBody {
		r := req.Clone(req.Context())
		r.Body = &limitedBody{rc: req.Body, lim: t.l.up, ctx: req.Context()}
		if req.GetBody != nil {
			r.GetBody = func() (io.ReadCloser, error) {
				b, err := req.GetBody()
				if err != nil {
					return nil, err
				}
				return &limitedBody{rc: b, lim: t.l.up, ctx: req.Context()}, nil
			}
		}
		req = r
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &limitedBody{rc: resp.Body, lim: t.l.down, ctx: req.Context()}
	return resp, nil
}

type limitedBody struct {
	rc  io.ReadCloser
	lim *rate.Limiter
	ctx context.Context
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.lim.Limit() == rate.Inf {
		return b.rc.Read(p)
	}
	if len(p) > limitBurst {
		p = p[:limitBurst]
	}
	n, err := b.rc.Read(p)
	if n > 0 {
		if werr := b.lim.WaitN(b.ctx, n); werr != nil && err == nil {
			err = werr
		}
	}
	return n, err
}

func (b *limitedBody) Close() error { return b.rc.Close() }

// limitedBlockRate is the throughput one block transfer is given while a
// limit is set. Under a limit, more parallel transfers only split the
// bandwidth, and each block takes longer to finish: an interruption then
// loses more half-transferred blocks (design.md §7.6).
const limitedBlockRate = 4 << 20

// limitedParallel lowers par to about one transfer per limitedBlockRate
// of the limit that applies to hc, if any.
func limitedParallel(hc *http.Client, par int, upload bool) int {
	t, ok := hc.Transport.(*limitedTransport)
	if !ok {
		return par
	}
	up, down := t.l.Get()
	limit := down
	if upload {
		limit = up
	}
	if limit <= 0 {
		return par
	}
	return min(par, max(1, int(limit/limitedBlockRate)))
}

func (d *Downloader) parallel() int {
	par := d.Parallel
	if par <= 0 {
		par = DefaultDownloadParallel
	}
	if d.HTTP != nil {
		par = limitedParallel(d.HTTP, par, false)
	}
	return par
}

func (u *Uploader) parallel() int {
	par := u.Parallel
	if par <= 0 {
		par = DefaultUploadParallel
	}
	if u.HTTP != nil {
		par = limitedParallel(u.HTTP, par, true)
	}
	return par
}
