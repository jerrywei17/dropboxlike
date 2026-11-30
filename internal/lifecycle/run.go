package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"
)

// Server runs one server role: an HTTP listener (health endpoints plus any
// role routes) and optional background tasks, with graceful shutdown.
type Server struct {
	Log      *slog.Logger
	Addr     string
	Mux      *http.ServeMux // already has role routes; health is added by Run
	Health   *Health
	Drain    time.Duration // keep serving, not ready, before stopping
	Shutdown time.Duration // max wait for in-flight requests and tasks

	// Tasks run until their context is cancelled at shutdown. A task that
	// returns a non-nil error before shutdown stops the whole server.
	Tasks []func(ctx context.Context) error
}

// Run serves until ctx is cancelled (normally by SIGTERM/SIGINT), then shuts
// down in order: mark not-ready, wait Drain, stop accepting requests and wait
// for in-flight ones, stop tasks. It returns nil on a clean shutdown.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.Addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", s.Addr, err)
	}
	return s.Serve(ctx, ln)
}

// Serve is Run with a caller-provided listener (used by tests).
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	s.Health.Register(s.Mux)
	srv := &http.Server{
		Handler:           s.Mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	taskCtx, stopTasks := context.WithCancel(context.WithoutCancel(ctx))
	defer stopTasks()

	// failed receives the first fatal error from the listener or a task.
	failed := make(chan error, 1+len(s.Tasks))
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			failed <- fmt.Errorf("http server: %w", err)
		}
	}()

	var tasks sync.WaitGroup
	for _, task := range s.Tasks {
		tasks.Add(1)
		go func() {
			defer tasks.Done()
			if err := task(taskCtx); err != nil && taskCtx.Err() == nil {
				failed <- err
			}
		}()
	}

	s.Log.Info("server started", "addr", ln.Addr().String())

	var runErr error
	select {
	case <-ctx.Done():
		s.Log.Info("shutdown requested")
	case runErr = <-failed:
		s.Log.Error("fatal error, shutting down", "err", runErr)
	}

	s.Health.SetDraining()
	if runErr == nil && s.Drain > 0 {
		s.Log.Info("draining", "duration", s.Drain)
		time.Sleep(s.Drain)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), s.Shutdown)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		s.Log.Warn("http shutdown incomplete", "err", err)
		_ = srv.Close()
	}

	stopTasks()
	done := make(chan struct{})
	go func() { tasks.Wait(); close(done) }()
	select {
	case <-done:
	case <-shutdownCtx.Done():
		s.Log.Warn("background tasks did not stop before timeout")
	}

	s.Log.Info("server stopped")
	return runErr
}
