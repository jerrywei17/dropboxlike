package clientapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"dropboxlike/internal/notify/wire"
)

// silenceLimit: the server pings every 30 s, so this much silence means the
// connection is dead (design.md §6.1).
const silenceLimit = 75 * time.Second

// Notifications keeps a notification WebSocket open until ctx is done,
// reconnecting with backoff. It calls changed for every "changed" message
// and online(true/false) as the connection comes and goes, so the caller
// can fall back to polling while offline. Notifications are hints: the
// caller still pulls the journal.
func (s *Session) Notifications(ctx context.Context, nsIDs []int64, log *slog.Logger,
	changed func(nsID, latestSeq int64), online func(bool)) {
	backoff := time.Second
	force := false
	for ctx.Err() == nil {
		start := time.Now()
		reconnect, err := s.notifyOnce(ctx, nsIDs, force, changed, online)
		online(false)
		if ctx.Err() != nil {
			return
		}
		force = errors.Is(err, errUnauthorized)
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		wait := backoff/2 + rand.N(backoff)
		if reconnect {
			wait = rand.N(10 * time.Second) // server restart: spread the herd
		} else {
			backoff = min(backoff*2, time.Minute)
		}
		if err != nil {
			log.Debug("notification connection lost", "err", err.Error(), "retry_in", wait.Round(time.Millisecond))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

var errUnauthorized = errors.New("notify: access token rejected")

func (s *Session) notifyOnce(ctx context.Context, nsIDs []int64, force bool,
	changed func(int64, int64), online func(bool)) (reconnect bool, err error) {
	base := s.Credentials().NotifyURL
	if base == "" {
		return false, errors.New("no notify URL configured")
	}
	tok, err := s.token(ctx, force)
	if err != nil {
		return false, err
	}
	dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	c, resp, err := websocket.Dial(dctx, strings.TrimSuffix(base, "/")+wire.Path, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}},
	})
	cancel()
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return false, errUnauthorized
		}
		return false, err
	}
	defer c.CloseNow()
	c.SetReadLimit(64 << 10)

	sub, _ := json.Marshal(wire.Message{Type: wire.TypeSubscribe, NSIDs: nsIDs})
	if err := c.Write(ctx, websocket.MessageText, sub); err != nil {
		return false, err
	}
	online(true)
	for {
		rctx, cancel := context.WithTimeout(ctx, silenceLimit)
		_, data, err := c.Read(rctx)
		cancel()
		if err != nil {
			if websocket.CloseStatus(err) == wire.CloseTokenExpired {
				return false, nil // reconnect with a fresh token
			}
			return false, err
		}
		var m wire.Message
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.Type {
		case wire.TypeChanged:
			changed(m.NSID, m.LatestSeq)
		case wire.TypeReconnect:
			c.Close(websocket.StatusNormalClosure, "")
			return true, nil
		case wire.TypeError:
			return false, errors.New("notify: " + m.Error)
		}
	}
}
