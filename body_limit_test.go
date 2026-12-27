package httpx

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLimitRequestBody(t *testing.T) {
	t.Parallel()
	t.Run("DeclaredOverLimit", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("0123456789"))
		var mbe *http.MaxBytesError
		if err := LimitRequestBody(httptest.NewRecorder(), req, 4); !errors.As(err, &mbe) || mbe.Limit != 4 {
			t.Fatalf("err = %v, want *http.MaxBytesError{Limit: 4}", err)
		}
	})
	t.Run("UnknownLengthCutAtLimit", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", io.NopCloser(strings.NewReader("0123456789")))
		req.ContentLength = -1
		if err := LimitRequestBody(httptest.NewRecorder(), req, 4); err != nil {
			t.Fatalf("err = %v", err)
		}
		var mbe *http.MaxBytesError
		if _, err := io.ReadAll(req.Body); !errors.As(err, &mbe) {
			t.Fatalf("read err = %v, want *http.MaxBytesError", err)
		}
	})
	t.Run("NoLimit", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("0123456789"))
		body := req.Body
		if err := LimitRequestBody(httptest.NewRecorder(), req, 0); err != nil || req.Body != body {
			t.Fatalf("err = %v, body replaced = %v; n <= 0 must leave the request alone", err, req.Body != body)
		}
	})
	t.Run("NilRequest", func(t *testing.T) {
		if err := LimitRequestBody(httptest.NewRecorder(), nil, 4); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
	})
	t.Run("HTTP2DoesNotSetConnectionClose", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("0123456789"))
		req.ProtoMajor = 2
		req.ProtoMinor = 0
		rec := httptest.NewRecorder()
		var mbe *http.MaxBytesError
		if err := LimitRequestBody(rec, req, 4); !errors.As(err, &mbe) {
			t.Fatalf("err = %v, want *http.MaxBytesError", err)
		}
		if got := rec.Header().Get("Connection"); got != "" {
			t.Fatalf("HTTP/2 Connection header = %q, want empty", got)
		}
	})
}

// contextWithoutLimiter hides the optional capabilities of the Context it wraps.
type contextWithoutLimiter struct{ embeddedContext }

type embeddedContext = Context

func TestLimitBodyWithoutBodyLimiterFails(t *testing.T) {
	t.Parallel()
	called := false
	h := LimitBody(4)(func(Context) error { called = true; return nil })
	if err := h(contextWithoutLimiter{}); err == nil || called {
		t.Fatalf("err = %v, next called = %v; want an error instead of an unlimited request", err, called)
	}
}

func TestLimitRequestBodyOverContentLengthSetsConnectionClose(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader("12345678901234567890"))
	rec := httptest.NewRecorder()
	origBody := req.Body

	err := LimitRequestBody(rec, req, 10)
	var mbe *http.MaxBytesError
	if !errors.As(err, &mbe) || mbe.Limit != 10 {
		t.Fatalf("LimitRequestBody err = %v, want *http.MaxBytesError{Limit: 10}", err)
	}
	if !req.Close {
		t.Fatal("req.Close = false, want true")
	}
	if got := rec.Header().Get("Connection"); got != "close" {
		t.Fatalf("Connection header = %q, want %q", got, "close")
	}
	// net/http picks how to close the connection from its own body type, so a
	// refused request keeps the body it arrived with.
	if req.Body != origBody {
		t.Fatal("a refused request's body was replaced; net/http could no longer tell it is unread")
	}

	reqNilW := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader("12345678901234567890"))
	if err := LimitRequestBody(nil, reqNilW, 10); !errors.As(err, &mbe) || !reqNilW.Close {
		t.Fatalf("LimitRequestBody(nil, ...) err=%v close=%v, want MaxBytesError & Close=true", err, reqNilW.Close)
	}
}
