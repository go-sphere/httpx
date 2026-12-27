package stdx

import (
	"bufio"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sphere/httpx"
)

// Over a real connection, data written before the stream callback finishes must
// reach the client. The handler blocks on a gate until the first event has been
// read, so the test passes only if flushing actually works mid-stream.
func TestStreamIncrementalDelivery(t *testing.T) {
	assertStreamIncremental(t, nil)
}

// A net/http middleware around the route must not turn a stream into one
// buffered response: the first event still arrives while the callback runs.
func TestStreamThroughStdMiddlewareIsIncremental(t *testing.T) {
	headers := assertStreamIncremental(t, AdaptStdMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Std", "staged")
			next.ServeHTTP(w, r)
		})
	}))
	if got := headers.Get("X-Std"); got != "staged" {
		t.Errorf("X-Std = %q, want %q", got, "staged")
	}
}

// assertStreamIncremental serves a two-event stream behind mw (when non-nil)
// on a real listener and fails unless the first event is read before the
// callback is allowed to finish. It returns the response headers for checks.
func assertStreamIncremental(t *testing.T, mw httpx.Middleware) http.Header {
	t.Helper()
	engine, addr := listenEngine(t)
	router := engine.Group("")
	if mw != nil {
		router.Use(mw)
	}

	gate := make(chan struct{})
	var once sync.Once
	openGate := func() { once.Do(func() { close(gate) }) }
	defer openGate()

	router.GET("/sse", func(ctx httpx.Context) error {
		s, ok := httpx.AsStreamer(ctx)
		if !ok {
			return httpx.NewInternalServerError("Streamer not supported")
		}
		return s.Stream(http.StatusOK, "text/event-stream", func(w io.Writer) error {
			if _, err := io.WriteString(w, "data: one\n\n"); err != nil {
				return err
			}
			<-gate
			_, err := io.WriteString(w, "data: two\n\n")
			return err
		})
	})

	startServing(t, engine, addr)

	reqCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+addr+"/sse", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := oneShotClient(0).Do(req)
	if err != nil || resp == nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	reader := bufio.NewReader(resp.Body)
	first, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("reading first event: %v", err)
	}
	if first != "data: one\n" {
		t.Fatalf("first line = %q", first)
	}
	openGate()
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("reading remainder: %v", err)
	}
	if !strings.Contains(string(rest), "data: two") {
		t.Fatalf("remainder = %q, want it to contain %q", rest, "data: two")
	}
	return resp.Header
}

// The first flush commits the status line and headers, so a client waiting for
// them — an EventSource opening its connection — gets them before the handler
// writes any body. The handler blocks until the client has the headers.
func TestFlushSendsHeadersBeforeBody(t *testing.T) {
	engine, addr := listenEngine(t)
	gate := make(chan struct{})
	var once sync.Once
	openGate := func() { once.Do(func() { close(gate) }) }
	defer openGate()

	engine.Group("").GET("/early", func(ctx httpx.Context) error {
		f, ok := httpx.AsFlusher(ctx)
		if !ok {
			return httpx.NewInternalServerError("the context does not implement httpx.Flusher")
		}
		ctx.SetHeader("X-Early", "1")
		if err := f.Flush(); err != nil {
			return err
		}
		<-gate
		return ctx.Text(http.StatusOK, "late")
	})
	startServing(t, engine, addr)

	reqCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+addr+"/early", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := oneShotClient(0).Do(req)
	if err != nil || resp == nil {
		t.Fatalf("headers did not arrive before the body: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Early") != "1" {
		t.Fatalf("status=%d X-Early=%q, want 200 %q", resp.StatusCode, resp.Header.Get("X-Early"), "1")
	}
	openGate()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
}

// Stream sends the status line and headers before its callback runs, so a
// client gets them while the callback is still waiting for its first event.
func TestStreamSendsHeadersBeforeFirstWrite(t *testing.T) {
	engine, addr := listenEngine(t)
	gate := make(chan struct{})
	var once sync.Once
	openGate := func() { once.Do(func() { close(gate) }) }
	defer openGate()

	engine.Group("").GET("/stream/early", func(ctx httpx.Context) error {
		s, ok := httpx.AsStreamer(ctx)
		if !ok {
			return httpx.NewInternalServerError("Streamer not supported")
		}
		return s.Stream(http.StatusOK, "text/event-stream", func(w io.Writer) error {
			<-gate
			_, err := io.WriteString(w, "data: late\n\n")
			return err
		})
	})
	startServing(t, engine, addr)

	reqCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+addr+"/stream/early", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := oneShotClient(0).Do(req)
	if err != nil || resp == nil {
		t.Fatalf("headers did not arrive before the first write: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status=%d Content-Type=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	openGate()
	body, err := io.ReadAll(resp.Body)
	if err != nil || !strings.Contains(string(body), "data: late") {
		t.Fatalf("body=%q err=%v", body, err)
	}
}

// Headers a net/http middleware sets before calling next must reach the client
// on a streamed response too, where the header block leaves before the handler
// returns.
func TestStdMiddlewareHeadersReachStream(t *testing.T) {
	engine, addr := listenEngine(t)
	router := engine.Group("")
	router.Use(AdaptStdMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Std", "staged")
			w.Header().Set("X-Both", "middleware")
			w.Header().Set("Content-Type", "application/json")
			next.ServeHTTP(w, r)
		})
	}))
	router.GET("/sse", func(ctx httpx.Context) error {
		ctx.SetHeader("X-Both", "handler")
		s, ok := httpx.AsStreamer(ctx)
		if !ok {
			return httpx.NewInternalServerError("Streamer not supported")
		}
		return s.Stream(http.StatusOK, "text/event-stream", func(w io.Writer) error {
			_, err := io.WriteString(w, "data: one\n\n")
			return err
		})
	})
	startServing(t, engine, addr)

	res, err := oneShotClient(10 * time.Second).Get("http://" + addr + "/sse")
	if err != nil || res == nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, read error = %v", res.StatusCode, err)
	}
	if got := res.Header.Values("X-Std"); len(got) != 1 || got[0] != "staged" {
		t.Errorf("X-Std = %q, want exactly [\"staged\"]", got)
	}
	if got := res.Header.Values("X-Both"); len(got) != 1 || got[0] != "handler" {
		t.Errorf("X-Both = %q, want the handler's value only", got)
	}
	if got := res.Header.Values("Content-Type"); len(got) != 1 || got[0] != "text/event-stream" {
		t.Errorf("Content-Type = %q, want the stream's [\"text/event-stream\"]", got)
	}
	if string(body) != "data: one\n\n" {
		t.Errorf("body = %q, want %q", body, "data: one\n\n")
	}
}

// gzipStdWriter is an eager compression middleware's writer: it announces
// Content-Encoding before next runs and compresses whatever reaches it.
type gzipStdWriter struct {
	http.ResponseWriter
	zw *gzip.Writer
}

func (w gzipStdWriter) Write(b []byte) (int, error) { return w.zw.Write(b) }

func (w gzipStdWriter) Flush() {
	_ = w.zw.Flush()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// A Content-Encoding a net/http middleware staged before next must describe
// the body the client receives, so a stream has to go through its writer.
func TestStdMiddlewareContentEncodingMatchesStream(t *testing.T) {
	engine, addr := listenEngine(t)
	router := engine.Group("")
	router.Use(AdaptStdMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			next.ServeHTTP(gzipStdWriter{ResponseWriter: w, zw: zw}, r)
			_ = zw.Close()
		})
	}))
	router.GET("/sse", func(ctx httpx.Context) error {
		s, ok := httpx.AsStreamer(ctx)
		if !ok {
			return httpx.NewInternalServerError("Streamer not supported")
		}
		return s.Stream(http.StatusOK, "text/event-stream", func(w io.Writer) error {
			_, err := io.WriteString(w, "data: one\n\n")
			return err
		})
	})
	startServing(t, engine, addr)

	reqCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+addr+"/sse", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}}).Do(req)
	if err != nil || resp == nil {
		t.Fatalf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body io.Reader = resp.Body
	if resp.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(resp.Body)
		if err != nil {
			t.Fatalf("Content-Encoding is gzip but the body is not: %v", err)
		}
		body = zr
	}
	b, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("read body (Content-Encoding %q): %v", resp.Header.Get("Content-Encoding"), err)
	}
	if string(b) != "data: one\n\n" {
		t.Errorf("decoded body = %q (Content-Encoding %q), want %q", b, resp.Header.Get("Content-Encoding"), "data: one\n\n")
	}
}
