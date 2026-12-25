package conformance

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/go-sphere/httpx"
)

// A panic with http.ErrAbortHandler abandons one request: the client sees the
// connection close without an answer and the server keeps serving. Recovery
// middleware re-panics it by convention, so no layer above the adapter can keep
// it from the framework. Needs a real listener, and it is a test of the process
// as much as of the response: an adapter that lets the panic out ends it.
func TestAbortHandlerPanicDropsConnectionConformance(t *testing.T) {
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

	for _, a := range adapters() {
		t.Run(a.Name, func(t *testing.T) {
			engine, addr := a.serve(t, serveConfig{})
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
				if err == nil {
					_ = resp.Body.Close()
					t.Errorf("GET %s answered %d, want the connection closed without an answer", path, resp.StatusCode)
				}
			}

			resp, err := client.Get("http://" + addr + "/ok")
			if err != nil {
				t.Fatalf("the server stopped serving: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || string(body) != "ok" {
				t.Fatalf("GET /ok = %d %q, want 200 ok", resp.StatusCode, body)
			}
		})
	}
}
