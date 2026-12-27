package stdx

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/go-sphere/httpx"
)

// The tests in the listener_*_test.go files need a real connection: the
// in-process requests of the shared suite cannot show when bytes reach a client,
// how a connection ends, or what Stop does to one in flight.

// listenEngine builds an engine that serves on a loopback address once started,
// and returns that address.
func listenEngine(tb testing.TB, opts ...Option) (httpx.Engine, string) {
	tb.Helper()
	addr := reserveAddr(tb)
	return New(append([]Option{WithAddr(addr)}, opts...)...), addr
}

// reserveAddr picks a free loopback port. It is released before the engine
// binds it, so another process could take it in between.
func reserveAddr(tb testing.TB) string {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("reserve addr: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// startServing runs engine.Start in the background and waits until addr
// accepts connections. The cleanup stops the engine and requires Start to
// have returned nil, as it must once Stop ended it.
func startServing(tb testing.TB, engine httpx.Engine, addr string) {
	tb.Helper()
	served := make(chan error, 1)
	go func() { served <- engine.Start() }()
	tb.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = engine.Stop(ctx)
		select {
		case err := <-served:
			if err != nil {
				tb.Errorf("Start = %v after Stop, want nil", err)
			}
		case <-time.After(5 * time.Second):
			tb.Error("Start did not return after Stop")
		}
	})
	waitReachable(tb, engine, addr)
}

func waitReachable(tb testing.TB, engine httpx.Engine, addr string) {
	tb.Helper()
	client := oneShotClient(200 * time.Millisecond)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if engine.IsRunning() {
			resp, err := client.Get("http://" + addr + "/__httpx_ready__")
			if err == nil {
				if resp != nil {
					_ = resp.Body.Close()
				}
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	tb.Fatalf("engine on %s did not become reachable", addr)
}

func dialable(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// oneShotClient closes each connection after its response. A pooled keep-alive
// connection would outlive the request a test is about.
func oneShotClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &http.Transport{DisableKeepAlives: true}}
}

// A panic with http.ErrAbortHandler abandons one request: the client sees the
// connection close without an answer and the server keeps serving. Recovery
// middleware re-panics it by convention, so no layer above the adapter can keep
// it from net/http.
func TestAbortHandlerPanicDropsConnection(t *testing.T) {
	recovery := func(next httpx.Handler) httpx.Handler {
		return func(ctx httpx.Context) error {
			defer func() {
				if rec := recover(); rec != nil {
					panic(rec)
				}
			}()
			return next(ctx)
		}
	}
	abort := func(httpx.Context) error { panic(http.ErrAbortHandler) }

	engine, addr := listenEngine(t)
	engine.Use(recovery, func(next httpx.Handler) httpx.Handler {
		return func(ctx httpx.Context) error {
			if ctx.Path() == "/unmatched" {
				return abort(ctx)
			}
			return next(ctx)
		}
	})
	r := engine.Group("")
	r.GET("/abort", abort)
	r.GET("/buffered", func(ctx httpx.Context) error {
		ctx.Status(http.StatusTeapot)
		ctx.SetHeader("X-Started", "1")
		return abort(ctx)
	})
	r.GET("/ok", func(ctx httpx.Context) error { return ctx.Text(http.StatusOK, "ok") })
	startServing(t, engine, addr)

	client := oneShotClient(5 * time.Second)
	for _, path := range []string{"/abort", "/buffered", "/unmatched"} {
		resp, err := client.Get("http://" + addr + path)
		if err == nil && resp != nil {
			_ = resp.Body.Close()
			t.Errorf("GET %s answered %d, want the connection closed without an answer", path, resp.StatusCode)
		}
	}

	resp, err := client.Get("http://" + addr + "/ok")
	if err != nil || resp == nil {
		t.Fatalf("the server stopped serving: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("GET /ok = %d %q, want 200 ok", resp.StatusCode, body)
	}
}
