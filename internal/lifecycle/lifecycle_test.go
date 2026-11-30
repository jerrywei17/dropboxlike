package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestReadyz(t *testing.T) {
	h := NewHealth(time.Second)
	h.AddCheck("db", func(context.Context) error { return nil })
	mux := http.NewServeMux()
	h.Register(mux)

	get := func(path string) (int, readyResponse) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		var body readyResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec.Code, body
	}

	if code, _ := get("/healthz"); code != http.StatusOK {
		t.Errorf("/healthz = %d", code)
	}
	if code, body := get("/readyz"); code != http.StatusOK || body.Checks["db"] != "ok" {
		t.Errorf("/readyz = %d %+v", code, body)
	}

	h.AddCheck("redis", func(context.Context) error { return errors.New("redis://secret@host down") })
	code, body := get("/readyz")
	if code != http.StatusServiceUnavailable || body.Checks["redis"] != "fail" || body.Checks["db"] != "ok" {
		t.Errorf("/readyz with failing check = %d %+v", code, body)
	}

	h.SetDraining()
	if code, body := get("/readyz"); code != http.StatusServiceUnavailable || body.Status != "draining" {
		t.Errorf("/readyz while draining = %d %+v", code, body)
	}
	if code, _ := get("/healthz"); code != http.StatusOK {
		t.Errorf("/healthz while draining = %d", code)
	}
}

func TestReadyzCheckTimeout(t *testing.T) {
	h := NewHealth(20 * time.Millisecond)
	h.AddCheck("slow", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
	mux := http.NewServeMux()
	h.Register(mux)
	rec := httptest.NewRecorder()
	start := time.Now()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("code = %d", rec.Code)
	}
	if time.Since(start) > time.Second {
		t.Error("check timeout not applied")
	}
}

func TestGracefulShutdown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + ln.Addr().String()

	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, r *http.Request) {
		<-release
		_, _ = io.WriteString(w, "done")
	})

	taskStopped := make(chan struct{})
	s := &Server{
		Log:      slog.New(slog.DiscardHandler),
		Mux:      mux,
		Health:   NewHealth(time.Second),
		Shutdown: 5 * time.Second,
		Tasks: []func(context.Context) error{func(ctx context.Context) error {
			<-ctx.Done()
			close(taskStopped)
			return nil
		}},
	}

	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- s.Serve(ctx, ln) }()

	waitReady(t, url)

	// Start an in-flight request, then request shutdown.
	slowBody := make(chan string, 1)
	go func() {
		resp, err := http.Get(url + "/slow")
		if err != nil {
			slowBody <- "error: " + err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		slowBody <- string(b)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	time.Sleep(50 * time.Millisecond)
	close(release)

	if got := <-slowBody; got != "done" {
		t.Errorf("in-flight request = %q, want done", got)
	}
	select {
	case err := <-runErr:
		if err != nil {
			t.Errorf("Serve returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
	select {
	case <-taskStopped:
	default:
		t.Error("task was not stopped")
	}
}

func TestTaskFailureStopsServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	s := &Server{
		Log:      slog.New(slog.DiscardHandler),
		Mux:      http.NewServeMux(),
		Health:   NewHealth(time.Second),
		Shutdown: time.Second,
		Tasks:    []func(context.Context) error{func(context.Context) error { return boom }},
	}
	if err := s.Serve(context.Background(), ln); !errors.Is(err, boom) {
		t.Errorf("Serve = %v, want %v", err, boom)
	}
}

func waitReady(t *testing.T, url string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url + "/readyz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("server never became ready")
}
