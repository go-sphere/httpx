package stdx

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"sync"

	"github.com/go-sphere/httpx"
)

// AdaptStdMiddleware wraps a plain net/http middleware
// (func(http.Handler) http.Handler) as httpx.Middleware, giving access to the
// otel/chi/gzip ecosystem. Request mutations (including context values) and
// response-writer wrapping reach the downstream httpx chain, and a middleware
// that responds without calling next short-circuits it.
//
// The middleware runs on the server's own writer and request, with no
// translation in either direction. The downstream context owns a copy of
// request-local state, so a timed-out handler cannot reach a reused context,
// and state changes propagate back only when the handler finishes before the
// middleware returns.
//
// Unlike the other four adapters there is no UseNative here: stdx has no
// framework chain and no second middleware type, so this function is not a
// bridge but the implementation. Write Use(AdaptStdMiddleware(mw)).
func AdaptStdMiddleware(middleware func(http.Handler) http.Handler) httpx.Middleware {
	if middleware == nil {
		return func(next httpx.Handler) httpx.Handler { return next }
	}
	return func(next httpx.Handler) httpx.Handler {
		return func(ctx httpx.Context) error {
			native, ok := httpx.AsNativeContext[*Native](ctx)
			if !ok {
				return errors.New("AdaptStdMiddleware: invalid context type")
			}
			parent := native.c
			// The continuation owns its mutable state. TimeoutHandler can return while
			// inner is still running; neither that goroutine nor its writer may refer
			// to the parent's pooled context after this function returns. The rest of
			// the chain therefore runs on child, not on the context handed in.
			child := &stdContext{
				engine: parent.engine, req: parent.req, route: parent.route,
				values: slices.Clone(parent.values), keys: maps.Clone(parent.keys),
			}
			child.native.c = child
			recorder := &commitRecorder{responseWriter: responseWriter{
				ResponseWriter: parent.rw.ResponseWriter, status: parent.rw.status, written: parent.rw.written,
			}}
			parentStatus, parentWritten := parent.rw.status, parent.rw.written
			// The continuation's result, guarded because a middleware such as
			// http.TimeoutHandler may run it on another goroutine. A middleware
			// may also run it more than once; the last result wins.
			var (
				mu        sync.Mutex
				completed bool
				timedOut  bool
				result    error
			)
			origReq := parent.req
			inner := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				child.req = req
				child.rw = responseWriter{ResponseWriter: w, status: parentStatus, written: parentWritten}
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
						removeReplacedMultipartForm(origReq, child.req)
					}
				}()
				err = next(child)
				finished = true
			})
			middleware(inner).ServeHTTP(recorder, origReq)
			// Only a completed continuation can be merged. A timed-out continuation
			// stays isolated and cleans up any multipart temp files when it exits.
			mu.Lock()
			merge, nextErr := completed, result
			if !completed {
				timedOut = true
			}
			mu.Unlock()
			if merge {
				parent.req, parent.keys = child.req, child.keys
				if !recorder.written {
					if child.rw.written {
						parent.rw.markWritten(child.rw.status)
					} else {
						parent.rw.status = child.rw.status
					}
				}
			}
			if recorder.written {
				parent.rw.markWritten(recorder.status)
			}
			return nextErr
		}
	}
}

// commitRecorder tracks actual output independently of either Context. It
// retains the real writer's optional capabilities through responseWriter.
type commitRecorder struct{ responseWriter }
