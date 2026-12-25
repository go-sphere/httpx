package httpx

import (
	"errors"
	"io"
	"net/http"
	"strings"
)

// BodyLimiter is an optional Context capability that limits the request body
// from inside the chain, which the portable Context interface cannot express.
// Every official adapter and httpxmock implement it; use [LimitBody] rather
// than calling it directly.
type BodyLimiter interface {
	// LimitBody limits the request body to n bytes, as the adapter's
	// WithMaxBodySize does: a body already known to be larger is refused with
	// a *http.MaxBytesError, and otherwise the read that passes n bytes fails
	// with one. n <= 0 changes nothing. A limit set earlier stays in force, so
	// a larger n does not raise it. After an error the body must not be read.
	//
	// The fasthttp-based adapters buffer the body before the chain runs, so
	// there the limit spares the handler, not the memory; and a body they
	// stream is judged by its declared Content-Length alone.
	LimitBody(n int64) error
}

// AsBodyLimiter returns the request-body limiting capability when supported.
func AsBodyLimiter(ctx Context) (BodyLimiter, bool) {
	l, ok := ctx.(BodyLimiter)
	return l, ok
}

// LimitBody returns a middleware that limits request bodies to n bytes on the
// scope it is registered on; n <= 0 adds no limit. An oversized body is a
// *http.MaxBytesError, which classifies as 413: a declared Content-Length over
// n is refused before next runs, and any other body fails at the read that
// passes n.
//
// It tightens the adapter's WithMaxBodySize and cannot raise it. When one route
// takes large uploads, set WithMaxBodySize to what that route needs and put
// LimitBody on the others:
//
//	engine := stdx.New(stdx.WithMaxBodySize(100 << 20))
//	api := engine.Group("/api", httpx.LimitBody(1<<20))
//	engine.Group("/uploads").POST("/", upload)
//
// A Context without [BodyLimiter] fails every request with an error instead of
// serving it unlimited.
func LimitBody(n int64) Middleware {
	return func(next Handler) Handler {
		if n <= 0 {
			return next
		}
		return func(ctx Context) error {
			limiter, ok := AsBodyLimiter(ctx)
			if !ok {
				return errors.New("httpx: context does not support limiting the request body")
			}
			if err := limiter.LimitBody(n); err != nil {
				return err
			}
			return next(ctx)
		}
	}
}

// LimitRequestBody applies a request body limit of n bytes to r, which is how
// the net/http based adapters implement their WithMaxBodySize option before a
// route's middleware runs. n <= 0 or a nil request is a no-op and leaves r
// untouched.
//
// A request declaring Content-Length > n is refused: LimitRequestBody returns
// a *http.MaxBytesError without reading anything and leaves r.Body as
// received, so the caller must answer the error and not read the body. On
// HTTP/1 it also sets Connection: close on w, so net/http sends the answer
// before it looks at the unread body (a client that stalls mid-body cannot
// hold the answer back) and then closes the connection. When more than
// net/http is willing to discard (256 KiB) is unread, it half-closes the
// connection and waits before closing it, so a client still streaming the body
// reads the 413 instead of failing with a connection reset.
//
// Any other body is wrapped with http.MaxBytesReader(w, r.Body, n), so a read
// that passes n bytes (a body of unknown length) fails with a
// *http.MaxBytesError. Either way the error classifies as 413 (see
// WrapBindError and ParseError).
func LimitRequestBody(w http.ResponseWriter, r *http.Request, n int64) error {
	if n <= 0 || r == nil {
		return nil
	}
	if r.ContentLength > n {
		r.Close = true
		if w != nil && r.ProtoMajor < 2 {
			w.Header().Set("Connection", "close")
			lingerOnClose(w)
		}
		// Not wrapped: net/http chooses between closing at once and lingering by
		// inspecting the request's own body type, which a wrapper hides.
		return &http.MaxBytesError{Limit: n}
	}
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = http.MaxBytesReader(w, r.Body, n)
	}
	return nil
}

// lingerOnClose has net/http half-close the connection and wait before closing
// it once the response is sent, which Go 1.26 does not do by itself when an
// outer limit has already wrapped the request's body. http.MaxBytesReader is
// the only way to ask: it tells the server's own ResponseWriter when a read
// passes its limit. The body it reads is a stand-in, because reading the
// request's could block.
func lingerOnClose(w http.ResponseWriter) {
	for {
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		w = u.Unwrap()
	}
	_, _ = http.MaxBytesReader(w, io.NopCloser(strings.NewReader("x")), 0).Read(make([]byte, 1))
}
