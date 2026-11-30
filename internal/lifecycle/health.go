// Package lifecycle provides the pieces every server role shares: /healthz and
// /readyz endpoints and graceful shutdown on SIGTERM.
package lifecycle

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// CheckFunc reports whether a dependency is usable. It must honour ctx.
type CheckFunc func(ctx context.Context) error

// Health serves /healthz (liveness: the process is up) and /readyz
// (readiness: dependencies are reachable and we are not shutting down).
type Health struct {
	timeout  time.Duration
	mu       sync.Mutex
	checks   []namedCheck
	draining atomic.Bool
}

type namedCheck struct {
	name string
	fn   CheckFunc
}

// NewHealth returns a Health whose readiness checks each get timeout.
func NewHealth(timeout time.Duration) *Health {
	return &Health{timeout: timeout}
}

// AddCheck registers a readiness check.
func (h *Health) AddCheck(name string, fn CheckFunc) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.checks = append(h.checks, namedCheck{name, fn})
}

// SetDraining makes /readyz fail from now on, so load balancers stop sending
// new traffic before the server stops.
func (h *Health) SetDraining() { h.draining.Store(true) }

// Register mounts /healthz and /readyz on mux.
func (h *Health) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", h.serveLive)
	mux.HandleFunc("GET /readyz", h.serveReady)
}

func (h *Health) serveLive(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type readyResponse struct {
	Status string            `json:"status"`
	Checks map[string]string `json:"checks,omitempty"`
}

func (h *Health) serveReady(w http.ResponseWriter, r *http.Request) {
	if h.draining.Load() {
		writeJSON(w, http.StatusServiceUnavailable, readyResponse{Status: "draining"})
		return
	}

	h.mu.Lock()
	checks := append([]namedCheck(nil), h.checks...)
	h.mu.Unlock()

	results := make([]error, len(checks))
	var wg sync.WaitGroup
	for i, c := range checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
			defer cancel()
			results[i] = c.fn(ctx)
		}()
	}
	wg.Wait()

	resp := readyResponse{Status: "ok", Checks: map[string]string{}}
	code := http.StatusOK
	for i, c := range checks {
		if results[i] != nil {
			// Report only that the check failed; error text can carry hosts
			// or credentials from connection strings.
			resp.Checks[c.name] = "fail"
			resp.Status = "unavailable"
			code = http.StatusServiceUnavailable
		} else {
			resp.Checks[c.name] = "ok"
		}
	}
	writeJSON(w, code, resp)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
