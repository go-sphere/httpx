package ginx

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/go-sphere/httpx"
)

// queryOverrideKey marks a context whose request got another query from the
// chain below, after gin may have cached the old one.
const queryOverrideKey = "httpx.ginx.queryOverride"

// AdaptStdMiddleware wraps a plain net/http middleware
// (func(http.Handler) http.Handler) as httpx.Middleware, giving access to the
// otel/chi/gzip ecosystem. Request mutations (including context values) and
// response-writer wrapping are propagated to the downstream httpx chain.
// If the middleware responds without calling the next handler, the chain is
// short-circuited. If it stops without writing anything, the response is left
// to the layers above it, so an error one of them returns is still rendered.
//
// The middleware writes with net/http semantics: WriteHeader commits the
// response, where gin's own writer only records the status for the first body
// write.
//
// The chain below runs on a copy of the *gin.Context, as gin.Context.Copy makes
// it, so a handler that outlives the middleware (http.TimeoutHandler returns
// while it is still running) never touches a context gin has reused. When the
// handler finished first, its request, keys, errors and status are carried back;
// a native Abort or SetSameSite made on one side is not seen on the other.
func AdaptStdMiddleware(middleware func(http.Handler) http.Handler) httpx.Middleware {
	if middleware == nil {
		return func(next httpx.Handler) httpx.Handler { return next }
	}
	return func(next httpx.Handler) httpx.Handler {
		return func(ctx httpx.Context) error {
			gc, ok := httpx.AsNativeContext[*gin.Context](ctx)
			if !ok {
				return errors.New("AdaptStdMiddleware: gin context type error")
			}
			origReq, origWriter := gc.Request, gc.Writer
			child := gc.Copy()
			child.Errors, child.Accepted = slices.Clip(gc.Errors), gc.Accepted
			// Read here, not when the continuation starts: by then a timed-out
			// middleware may have returned and gin reused the writer.
			state := stdWriterBridge{status: origWriter.Status(), size: max(origWriter.Size(), 0), wroteHeader: origWriter.Written()}
			// The continuation's result, guarded because a middleware may run it
			// on another goroutine; the last run wins.
			var (
				mu        sync.Mutex
				completed bool
				timedOut  bool
				result    error
			)
			sw := http.ResponseWriter(stdResponseWriter{origWriter})
			inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				child.Request = r
				if w == sw {
					child.Writer = origWriter
				} else {
					bridge := state
					bridge.target = w
					child.Writer = &bridge
				}
				var err error
				finished := false
				defer func() {
					mu.Lock()
					merge := finished && !timedOut
					if merge {
						completed, result = true, err
					}
					mu.Unlock()
					// Nothing else reaches child after a timeout or a panic.
					if !merge {
						removeReplacedMultipartForm(origReq, child.Request)
					}
				}()
				err = next(newGinContext(child))
				finished = true
			})
			middleware(inner).ServeHTTP(sw, origReq)
			mu.Lock()
			merge, nextErr := completed, result
			if !completed {
				timedOut = true
			}
			mu.Unlock()
			if merge {
				gc.Request, gc.Keys, gc.Errors, gc.Accepted = child.Request, child.Keys, child.Errors, child.Accepted
				if queryChanged(origReq, child.Request) {
					gc.Set(queryOverrideKey, true)
				}
				if !origWriter.Written() {
					origWriter.WriteHeader(child.Writer.Status())
				}
			}
			return nextErr
		}
	}
}

func queryChanged(orig, cur *http.Request) bool {
	if orig == cur {
		return false
	}
	if orig == nil || cur == nil || orig.URL == nil || cur.URL == nil {
		return (orig == nil || orig.URL == nil) != (cur == nil || cur.URL == nil)
	}
	return orig.URL.RawQuery != cur.URL.RawQuery
}

// stdResponseWriter is gin's writer as net/http code expects it: WriteHeader
// with a final status commits the response at once, so a middleware or mounted
// handler that answers with a status alone has answered, and Committed says
// so. gin's writer would hold the status until the first body write, leaving
// the response open to an error rendered by a layer above.
type stdResponseWriter struct {
	gin.ResponseWriter
}

func (w stdResponseWriter) WriteHeader(code int) {
	w.ResponseWriter.WriteHeader(code)
	// An informational status does not end the header phase in net/http.
	if code >= http.StatusOK || code == http.StatusSwitchingProtocols {
		w.WriteHeaderNow()
	}
}

// Unwrap lets http.ResponseController reach the connection's writer.
func (w stdResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// stdWriterBridge exposes the http.ResponseWriter a middleware passed on
// through gin's ResponseWriter interface, and refers to nothing of gin's. Status
// writes are deferred like gin's own writer: the header is flushed on the first
// body write or WriteHeaderNow.
type stdWriterBridge struct {
	target      http.ResponseWriter
	status      int
	size        int
	wroteHeader bool
}

func (b *stdWriterBridge) Unwrap() http.ResponseWriter {
	return b.target
}

func (b *stdWriterBridge) Header() http.Header {
	return b.target.Header()
}

func (b *stdWriterBridge) WriteHeader(code int) {
	if b.wroteHeader || code <= 0 {
		return
	}
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		b.target.WriteHeader(code)
		return
	}
	b.status = code
}

func (b *stdWriterBridge) WriteHeaderNow() {
	if b.wroteHeader {
		return
	}
	b.wroteHeader = true
	b.target.WriteHeader(b.status)
}

func (b *stdWriterBridge) Write(p []byte) (int, error) {
	b.WriteHeaderNow()
	n, err := b.target.Write(p)
	b.size += n
	return n, err
}

func (b *stdWriterBridge) WriteString(s string) (int, error) {
	b.WriteHeaderNow()
	n, err := io.WriteString(b.target, s)
	b.size += n
	return n, err
}

func (b *stdWriterBridge) Status() int {
	return b.status
}

func (b *stdWriterBridge) Size() int {
	return b.size
}

func (b *stdWriterBridge) Written() bool {
	return b.wroteHeader || b.size > 0
}

func (b *stdWriterBridge) Flush() {
	b.WriteHeaderNow()
	_ = flushHTTPWriter(b.target)
}

func (b *stdWriterBridge) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(b.target).Hijack()
	if err == nil {
		b.wroteHeader = true
	}
	return conn, rw, err
}

func (b *stdWriterBridge) CloseNotify() <-chan bool {
	if n, ok := findWriter[interface{ CloseNotify() <-chan bool }](b.target); ok {
		return n.CloseNotify()
	}
	return neverClosedCloseNotify
}

func (b *stdWriterBridge) Pusher() http.Pusher {
	p, _ := findWriter[http.Pusher](b.target)
	return p
}

// findWriter returns the first writer in w's Unwrap chain that is a T.
func findWriter[T any](w http.ResponseWriter) (T, bool) {
	for w != nil {
		if t, ok := w.(T); ok {
			return t, true
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		w = u.Unwrap()
	}
	var zero T
	return zero, false
}

func flushHTTPWriter(w http.ResponseWriter) error {
	if w == nil {
		return nil
	}
	if f, ok := findWriter[http.Flusher](w); ok {
		f.Flush()
		return nil
	}
	if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}
