package conformance

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-sphere/httpx"
)

// runningKey carries the channel the slow handler closes once it has started.
type runningKey struct{}

// A net/http middleware may answer and return while the chain below it still
// runs, as http.TimeoutHandler does. The frameworks reuse their contexts, so
// the late chain must not reach the one serving somebody else's request. Needs
// real connections: only concurrent traffic makes the pools hand a context on.
func TestLateChainStaysOutOfOtherRequests(t *testing.T) {
	for _, a := range adapters() {
		t.Run(a.Name, func(t *testing.T) {
			// These two run the chain on a context of its own; on the others
			// a chain using the context after the middleware answered is
			// documented as unsupported, and only waiting for it is promised.
			isolated := a.Name == "stdx" || a.Name == "ginx"
			engine, addr := a.serve(t, serveConfig{})
			var late sync.WaitGroup
			engine.Group("", a.StdMiddleware(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					running := make(chan struct{})
					req = req.WithContext(context.WithValue(req.Context(), runningKey{}, running))
					late.Go(func() { next.ServeHTTP(httptest.NewRecorder(), req) })
					<-running
					http.Error(w, "gave up", http.StatusServiceUnavailable)
				})
			})).GET("/slow/:id", func(ctx httpx.Context) error {
				id := ctx.Param("id")
				close(ctx.Context().Value(runningKey{}).(chan struct{}))
				time.Sleep(3 * time.Millisecond)
				if !isolated {
					return nil
				}
				if got := ctx.Param("id"); got != id {
					t.Errorf("the late handler of %s reads Param %q", id, got)
				}
				ctx.Set("late", id)
				ctx.SetHeader("X-Late", id)
				return ctx.Text(http.StatusOK, "late "+id)
			})
			engine.Group("").GET("/fast/:id", func(ctx httpx.Context) error {
				if v, ok := ctx.Get("late"); ok {
					return ctx.Text(http.StatusConflict, fmt.Sprint(v))
				}
				return ctx.Text(http.StatusOK, ctx.Param("id"))
			})
			startServing(t, engine, addr)

			var clients sync.WaitGroup
			for g := range 8 {
				clients.Go(func() {
					client := &http.Client{Timeout: 5 * time.Second}
					defer client.CloseIdleConnections()
					for i := range 25 {
						id := fmt.Sprintf("%d-%d", g, i)
						for _, want := range []struct {
							path   string
							status int
							body   string
						}{
							{"/slow/" + id, http.StatusServiceUnavailable, "gave up\n"},
							{"/fast/" + id, http.StatusOK, id},
						} {
							resp, err := client.Get("http://" + addr + want.path)
							if err != nil {
								t.Errorf("GET %s: %v", want.path, err)
								continue
							}
							body, _ := io.ReadAll(resp.Body)
							_ = resp.Body.Close()
							if resp.StatusCode != want.status || string(body) != want.body || resp.Header.Get("X-Late") != "" {
								t.Errorf("GET %s: status=%d body=%q X-Late=%q, want %d %q", want.path,
									resp.StatusCode, body, resp.Header.Get("X-Late"), want.status, want.body)
							}
						}
					}
				})
			}
			clients.Wait()
			late.Wait()
		})
	}
}
