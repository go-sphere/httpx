package stdx

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-sphere/httpx"
)

// A client declaring Content-Length > limit that stalls instead of sending the
// body must get 413 + Connection: close immediately rather than hanging the server.
func TestLimitRequestBodySlowlorisReturns413WithoutWaiting(t *testing.T) {
	const limit = 1024
	engine, addr := listenEngine(t, WithMaxBodySize(limit))
	engine.Group("").POST("/slowloris", func(ctx httpx.Context) error {
		raw, err := ctx.BodyRaw()
		if err != nil {
			return err
		}
		return ctx.Text(http.StatusOK, fmt.Sprint(len(raw)))
	})
	startServing(t, engine, addr)

	const contentLen = 4096

	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	reqHead := fmt.Sprintf("POST /slowloris HTTP/1.1\r\nHost: %s\r\nContent-Length: %d\r\n\r\npartial", addr, contentLen)
	if _, err := io.WriteString(conn, reqHead); err != nil {
		t.Fatalf("write headers: %v", err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("read 413 response without closing request body: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
	if !resp.Close && !strings.EqualFold(resp.Header.Get("Connection"), "close") {
		t.Fatalf("Connection = %q (Close=%v), want close", resp.Header.Get("Connection"), resp.Close)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("reading 413 response body / EOF: %v", err)
	}
}

// A client that streams a body far over the limit, without waiting for
// Expect: 100-continue, must read the 413 rather than fail writing the body
// into a connection the server has already closed. The server has to keep the
// connection open for the client's reads while it refuses the body.
func TestStreamedOversizedBodyGets413(t *testing.T) {
	const (
		limit = 1 << 20
		size  = 3 * limit
		runs  = 30
	)
	scopes := []struct {
		name       string
		engineMax  int64
		middleware []httpx.Middleware
	}{
		{"WithMaxBodySize", limit, nil},
		{"LimitBody", 0, []httpx.Middleware{httpx.LimitBody(limit)}},
		{"LimitBodyInsideWithMaxBodySize", 2 * size, []httpx.Middleware{httpx.LimitBody(limit)}},
	}
	for _, scope := range scopes {
		t.Run(scope.name, func(t *testing.T) {
			engine, addr := listenEngine(t, WithMaxBodySize(scope.engineMax))
			engine.Group("", scope.middleware...).POST("/upload", func(ctx httpx.Context) error {
				raw, err := ctx.BodyRaw()
				if err != nil {
					return err
				}
				return ctx.Text(http.StatusOK, fmt.Sprint(len(raw)))
			})
			startServing(t, engine, addr)

			// Keep-alive, as clients normally are: a request carrying
			// Connection: close makes net/http close at once whatever the handler does.
			transport := &http.Transport{}
			defer transport.CloseIdleConnections()
			client := &http.Client{Timeout: 10 * time.Second, Transport: transport}
			failures := 0
			var lastErr error
			for range runs {
				req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/upload", io.LimitReader(zeroReader{}, size))
				if err != nil {
					t.Fatalf("build request: %v", err)
				}
				req.ContentLength = size
				resp, err := client.Do(req)
				if err != nil {
					failures++
					lastErr = err
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusRequestEntityTooLarge {
					t.Fatalf("status = %d, want 413", resp.StatusCode)
				}
			}
			if failures > 0 {
				t.Fatalf("%d of %d requests failed instead of reading the 413, last: %v", failures, runs, lastErr)
			}
		})
	}
}

// zeroReader yields an endless stream of zero bytes.
type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
