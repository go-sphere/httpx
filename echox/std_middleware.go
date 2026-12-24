package echox

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"sync"

	"github.com/go-sphere/httpx"
	"github.com/labstack/echo/v4"
)

// AdaptStdMiddleware wraps a plain net/http middleware
// (func(http.Handler) http.Handler) as httpx.Middleware, giving access to the
// otel/chi/gzip ecosystem. Request mutations (including context values) and
// response-writer wrapping are propagated to the downstream httpx chain.
// If the middleware responds without calling the next handler, the chain is
// short-circuited.
//
// A middleware that runs next on another goroutine and returns before it, as
// http.TimeoutHandler does, is not supported: the chain below shares echo's
// context with it. The adapter waits for the chain to end, so no other request
// is affected, but the timeout does not free the connection earlier.
func AdaptStdMiddleware(middleware func(http.Handler) http.Handler) httpx.Middleware {
	if middleware == nil {
		return func(next httpx.Handler) httpx.Handler { return next }
	}
	return func(next httpx.Handler) httpx.Handler {
		return func(ctx httpx.Context) error {
			ec, ok := httpx.AsNativeContext[echo.Context](ctx)
			if !ok {
				return errors.New("AdaptStdMiddleware: invalid context type")
			}
			var (
				mu       sync.Mutex
				returned bool
				running  sync.WaitGroup
				nextErr  error
			)
			resp := ec.Response()
			origWriter := resp.Writer
			// Track writes that bypass echo.Response, including short circuits.
			writer := &commitRecorder{ResponseWriter: origWriter, resp: resp}
			inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				if returned {
					mu.Unlock()
					return
				}
				running.Add(1)
				mu.Unlock()
				defer running.Done()
				ec.SetRequest(r)
				if w != http.ResponseWriter(writer) {
					resp.Writer = w
					defer func() { resp.Writer = origWriter }()
				}
				err := next(ctx)
				mu.Lock()
				defer mu.Unlock()
				if !returned {
					nextErr = err
				}
			})
			// echo reuses ec once this function returns, so a chain the
			// middleware left running has to end first.
			defer func() {
				mu.Lock()
				returned = true
				mu.Unlock()
				running.Wait()
			}()
			middleware(inner).ServeHTTP(writer, ec.Request())
			mu.Lock()
			defer mu.Unlock()
			return nextErr
		}
	}
}

// commitRecorder reports writes on the bridged writer to echo's Response, so
// Committed also reflects responses produced by an adapted net/http middleware
// that never goes through echo's own write path.
type commitRecorder struct {
	http.ResponseWriter
	resp *echo.Response
}

func (c *commitRecorder) WriteHeader(code int) {
	if !c.resp.Committed && (code >= 200 || code == http.StatusSwitchingProtocols) {
		c.resp.Status = code
		c.resp.Committed = true
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *commitRecorder) pendingStatus() int {
	if c.resp.Status > 0 {
		return c.resp.Status
	}
	return http.StatusOK
}

func (c *commitRecorder) Write(p []byte) (int, error) {
	if !c.resp.Committed {
		c.WriteHeader(c.pendingStatus())
	}
	return c.ResponseWriter.Write(p)
}

func (c *commitRecorder) Unwrap() http.ResponseWriter {
	return c.ResponseWriter
}

func (c *commitRecorder) FlushError() error {
	if !c.resp.Committed {
		c.WriteHeader(c.pendingStatus())
	}
	return http.NewResponseController(c.ResponseWriter).Flush()
}

func (c *commitRecorder) Flush() {
	_ = c.FlushError()
}

func (c *commitRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(c.ResponseWriter).Hijack()
	if err == nil {
		c.resp.Committed = true
	}
	return conn, rw, err
}
