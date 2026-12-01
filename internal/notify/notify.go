// Package notify is the Notification Service (design.md §6.1): writers
// publish the latest journal seq of a namespace on Redis, and the notify
// role forwards it to subscribed clients over WebSocket. Notifications are
// hints only; clients always read the journal with ListChanges.
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"dropboxlike/internal/access"
	"dropboxlike/internal/auth"
	"dropboxlike/internal/metrics"
	"dropboxlike/internal/notify/wire"
)

const (
	channelPrefix = "dbx:ns:"
	// PingInterval is how often the server pings every client.
	PingInterval = 30 * time.Second
	writeTimeout = 10 * time.Second
	// maxNamespaces bounds the subscriptions of one connection.
	maxNamespaces = 1000
)

// Channel is the Redis channel of a namespace.
func Channel(nsID int64) string { return channelPrefix + strconv.FormatInt(nsID, 10) }

// Publisher implements metadata.Notifier on Redis.
type Publisher struct {
	Redis *redis.Client
	Log   *slog.Logger
}

// Changed publishes seq on the namespace's channel. Failures are logged:
// clients still find the change by polling.
func (p *Publisher) Changed(ctx context.Context, nsID, seq int64) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := p.Redis.Publish(ctx, Channel(nsID), strconv.FormatInt(seq, 10)).Err(); err != nil {
		p.Log.WarnContext(ctx, "publish change notification failed", "ns_id", nsID, "err", err)
	}
}

// Hub serves the WebSocket endpoint. It subscribes on Redis only to the
// namespaces that have local subscribers.
type Hub struct {
	redis  *redis.Client
	db     *pgxpool.Pool
	signer *auth.Signer
	log    *slog.Logger
	ps     *redis.PubSub

	// Roles caches namespace roles; nil reads PostgreSQL every time.
	Roles *access.Roles
	// Origins are the host patterns of web pages allowed to connect
	// (DBX_WEB_ORIGINS). Requests without an Origin header (desktop
	// clients) and same-origin requests are always allowed.
	Origins []string

	mu      sync.Mutex
	subs    map[int64]map[*conn]struct{}
	conns   map[*conn]struct{}
	closing bool
	wg      sync.WaitGroup
}

// NewHub returns a hub; call Run to start delivering notifications.
func NewHub(rdb *redis.Client, db *pgxpool.Pool, signer *auth.Signer, log *slog.Logger) *Hub {
	return &Hub{
		redis: rdb, db: db, signer: signer, log: log,
		ps:    rdb.Subscribe(context.Background()),
		subs:  map[int64]map[*conn]struct{}{},
		conns: map[*conn]struct{}{},
	}
}

// Run forwards Redis messages until ctx is cancelled, then tells every
// client to reconnect elsewhere and closes the connections.
func (h *Hub) Run(ctx context.Context) error {
	msgs := h.ps.Channel()
	health := time.NewTicker(PingInterval)
	defer health.Stop()
	for {
		select {
		case <-ctx.Done():
			h.closeAll(true)
			done := make(chan struct{})
			go func() { h.wg.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				h.log.Warn("websocket connections did not close in time")
			}
			return h.ps.Close()
		case m, ok := <-msgs:
			if !ok {
				return errors.New("redis subscription closed")
			}
			h.dispatch(m)
		case <-health.C:
			// Messages published while Redis is unreachable are lost; drop
			// the clients so they poll and, on reconnect, get the latest seq.
			if err := h.redis.Ping(ctx).Err(); err != nil && ctx.Err() == nil {
				h.log.Warn("redis unreachable, disconnecting clients", "err", err)
				h.closeAll(false)
			}
		}
	}
}

func (h *Hub) dispatch(m *redis.Message) {
	ns, err := strconv.ParseInt(strings.TrimPrefix(m.Channel, channelPrefix), 10, 64)
	if err != nil {
		return
	}
	seq, err := strconv.ParseInt(m.Payload, 10, 64)
	if err != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.subs[ns] {
		c.post(ns, seq)
	}
}

func (h *Hub) closeAll(shutdown bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	reason := kickRedisDown
	if shutdown {
		h.closing = true
		reason = kickShutdown
	}
	for c := range h.conns {
		c.kick(reason)
	}
}

// KickDevice closes the connections of a revoked device with
// wire.CloseDeviceRevoked (design.md §9.1).
func (h *Hub) KickDevice(device uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.conns {
		if c.device == device {
			c.kick(kickRevoked)
		}
	}
}

type kickReason int

const (
	kickShutdown kickReason = iota + 1
	kickRedisDown
	kickRevoked
)

func (h *Hub) register(c *conn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing {
		return false
	}
	h.conns[c] = struct{}{}
	h.wg.Add(1)
	metrics.NotifyConnections.Inc()
	return true
}

func (h *Hub) unregister(c *conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.conns, c)
	metrics.NotifyConnections.Dec()
	var gone []string
	for ns := range c.nss {
		delete(h.subs[ns], c)
		if len(h.subs[ns]) == 0 {
			delete(h.subs, ns)
			gone = append(gone, Channel(ns))
		}
	}
	if len(gone) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := h.ps.Unsubscribe(ctx, gone...); err != nil {
			h.log.Warn("redis unsubscribe failed", "err", err)
		}
	}
	h.wg.Done()
}

// subscribe adds c to ns. Only the reader goroutine of c calls it.
func (h *Hub) subscribe(ctx context.Context, c *conn, ns int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, live := h.conns[c]; !live {
		return errors.New("connection closed")
	}
	if c.nss[ns] {
		return nil
	}
	if len(h.subs[ns]) == 0 {
		if err := h.ps.Subscribe(ctx, Channel(ns)); err != nil {
			return err
		}
		h.subs[ns] = map[*conn]struct{}{}
	}
	h.subs[ns][c] = struct{}{}
	c.nss[ns] = true
	return nil
}

// ServeHTTP upgrades an authenticated request to a notification stream.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, ok := bearerToken(r)
	if !ok {
		http.Error(w, "missing bearer token", http.StatusUnauthorized)
		return
	}
	p, exp, err := h.signer.VerifyExpiry(token)
	if err != nil {
		http.Error(w, "invalid or expired access token", http.StatusUnauthorized)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:   []string{wire.Subprotocol},
		OriginPatterns: h.Origins,
	})
	if err != nil {
		return // Accept already wrote the response
	}
	ws.SetReadLimit(64 << 10)
	c := &conn{
		ws: ws, user: p.UserID, device: p.DeviceID,
		pending: map[int64]int64{},
		wake:    make(chan struct{}, 1),
		kicked:  make(chan kickReason, 1),
		nss:     map[int64]bool{},
	}
	if !h.register(c) {
		ws.Close(websocket.StatusGoingAway, "shutting down")
		return
	}
	defer h.unregister(c)
	h.log.Debug("notify client connected", "user_id", p.UserID)

	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancel()
	go func() {
		defer cancel()
		h.read(ctx, c)
	}()

	expired := time.NewTimer(time.Until(exp))
	defer expired.Stop()
	ping := time.NewTicker(PingInterval)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done(): // the client went away or broke the protocol
			metrics.NotifyDisconnects.WithLabelValues("client").Inc()
			ws.CloseNow()
			return
		case <-expired.C:
			metrics.NotifyDisconnects.WithLabelValues("token_expired").Inc()
			ws.Close(wire.CloseTokenExpired, "access token expired")
			return
		case reason := <-c.kicked:
			switch reason {
			case kickShutdown:
				metrics.NotifyDisconnects.WithLabelValues("shutdown").Inc()
				_ = c.write(ctx, wire.Message{Type: wire.TypeReconnect})
				ws.Close(websocket.StatusGoingAway, "server shutting down")
			case kickRevoked:
				metrics.NotifyDisconnects.WithLabelValues("revoked").Inc()
				ws.Close(wire.CloseDeviceRevoked, "device signed out")
			default:
				metrics.NotifyDisconnects.WithLabelValues("redis_down").Inc()
				ws.Close(websocket.StatusTryAgainLater, "notifications unavailable")
			}
			return
		case <-ping.C:
			if c.write(ctx, wire.Message{Type: wire.TypePing}) != nil {
				metrics.NotifyDisconnects.WithLabelValues("write_failed").Inc()
				return
			}
		case <-c.wake:
			for _, m := range c.take() {
				if c.write(ctx, m) != nil {
					metrics.NotifyDisconnects.WithLabelValues("write_failed").Inc()
					return
				}
			}
		}
	}
}

// read handles subscribe messages until the connection fails.
func (h *Hub) read(ctx context.Context, c *conn) {
	for {
		typ, data, err := c.ws.Read(ctx)
		if err != nil {
			return
		}
		var m wire.Message
		if typ != websocket.MessageText || json.Unmarshal(data, &m) != nil || m.Type != wire.TypeSubscribe {
			c.ws.Close(websocket.StatusPolicyViolation, "expected a subscribe message")
			return
		}
		if len(c.nss)+len(m.NSIDs) > maxNamespaces {
			c.ws.Close(websocket.StatusPolicyViolation, "too many namespaces")
			return
		}
		for _, ns := range m.NSIDs {
			if err := h.subscribeOne(ctx, c, ns); err != nil {
				if ctx.Err() == nil {
					h.log.Warn("notify subscribe failed", "ns_id", ns, "err", err)
					c.ws.Close(websocket.StatusInternalError, "subscribe failed")
				}
				return
			}
		}
	}
}

func (h *Hub) subscribeOne(ctx context.Context, c *conn, ns int64) error {
	check := func() (access.Role, error) { return access.Check(ctx, h.db, c.user, ns, false) }
	if h.Roles != nil {
		check = func() (access.Role, error) { return h.Roles.Check(ctx, c.user, ns, false) }
	}
	if _, err := check(); err != nil {
		c.postError(ns, "no access to namespace")
		return nil
	}
	// Subscribe before reading the latest seq, so nothing falls in between.
	if err := h.subscribe(ctx, c, ns); err != nil {
		return err
	}
	var next int64
	if err := h.db.QueryRow(ctx, `SELECT next_seq FROM namespaces WHERE ns_id = $1`, ns).Scan(&next); err != nil {
		return err
	}
	c.post(ns, next-1)
	return nil
}

// conn is one client connection. The handler goroutine is its only writer.
type conn struct {
	ws     *websocket.Conn
	user   int64
	device uuid.UUID
	nss    map[int64]bool // guarded by Hub.mu

	mu      sync.Mutex
	pending map[int64]int64 // ns → newest seq not yet sent
	errs    []wire.Message
	wake    chan struct{}
	kicked  chan kickReason
}

func (c *conn) post(ns, seq int64) {
	c.mu.Lock()
	if cur, ok := c.pending[ns]; !ok || seq > cur {
		c.pending[ns] = seq
	}
	c.mu.Unlock()
	c.signal()
}

func (c *conn) postError(ns int64, msg string) {
	c.mu.Lock()
	c.errs = append(c.errs, wire.Message{Type: wire.TypeError, NSID: ns, Error: msg})
	c.mu.Unlock()
	c.signal()
}

func (c *conn) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *conn) kick(reason kickReason) {
	select {
	case c.kicked <- reason:
	default:
	}
}

// take returns the queued messages; several notifications for one
// namespace collapse into the newest.
func (c *conn) take() []wire.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.errs
	c.errs = nil
	for ns, seq := range c.pending {
		out = append(out, wire.Message{Type: wire.TypeChanged, NSID: ns, LatestSeq: seq})
	}
	clear(c.pending)
	return out
}

func (c *conn) write(ctx context.Context, m wire.Message) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if err := c.ws.Write(ctx, websocket.MessageText, b); err != nil {
		return err
	}
	metrics.NotifyMessages.WithLabelValues(m.Type).Inc()
	return nil
}

// bearerToken returns the access token of an upgrade request: the
// Authorization header (desktop clients), or for browsers, which cannot
// set headers on a WebSocket, the subprotocol list
// "dbx.v1, bearer.<token>" (design.md §6.6).
func bearerToken(r *http.Request) (string, bool) {
	if h := r.Header.Get("Authorization"); h != "" {
		return strings.CutPrefix(h, "Bearer ")
	}
	var token string
	dbx := false
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, proto := range strings.Split(v, ",") {
			proto = strings.TrimSpace(proto)
			if t, ok := strings.CutPrefix(proto, wire.BearerProtocolPrefix); ok {
				token = t
			} else if proto == wire.Subprotocol {
				dbx = true
			}
		}
	}
	return token, dbx && token != ""
}
