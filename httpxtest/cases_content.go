package httpxtest

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-sphere/httpx"
)

func init() { register("Content", casesContent) }

// closeTracker is a seekable reader that records whether it was read or closed.
type closeTracker struct {
	*strings.Reader
	read, closed *bool
}

func (c closeTracker) Read(p []byte) (int, error) { *c.read = true; return c.Reader.Read(p) }
func (c closeTracker) Close() error               { *c.closed = true; return nil }

// failingSeeker is content that cannot be positioned at the start of a range.
type failingSeeker struct{ closeTracker }

func (failingSeeker) Seek(int64, int) (int64, error) { return 0, errors.New("seek failed") }

// httpx.ServeContent answers the same on every adapter: ranges, the cases it
// serves whole, and HEAD without reading the content.
func casesContent(t *testing.T, r runner) {
	const content = "0123456789"
	var read, closed bool
	serve := func(t *testing.T, method string, header http.Header) response {
		t.Helper()
		read, closed = false, false
		req := httptest.NewRequest(method, "http://example.com/content", nil)
		for key, values := range header {
			req.Header[key] = values
		}
		return r.serve(t, func(router httpx.Router) {
			handler := func(ctx httpx.Context) error {
				body := closeTracker{strings.NewReader(content), &read, &closed}
				return httpx.ServeContent(ctx, "text/plain", int64(len(content)), body)
			}
			router.Handle(http.MethodGet, "/content", handler)
			router.Handle(http.MethodHead, "/content", handler)
			router.Handle(http.MethodPost, "/content", handler)
		}, req)
	}
	rangeHeader := func(value string) http.Header { return http.Header{"Range": {value}} }
	check := func(t *testing.T, got response, status int, body, contentRange string) {
		t.Helper()
		if got.Status != status || got.Body != body {
			t.Fatalf("status=%d body=%q, want %d %q", got.Status, got.Body, status, body)
		}
		if got.Headers.Get("Accept-Ranges") != "bytes" {
			t.Errorf("Accept-Ranges = %q, want bytes", got.Headers.Get("Accept-Ranges"))
		}
		if got.Headers.Get("Content-Range") != contentRange {
			t.Errorf("Content-Range = %q, want %q", got.Headers.Get("Content-Range"), contentRange)
		}
	}

	t.Run("WholeWithoutRange", func(t *testing.T) {
		got := serve(t, http.MethodGet, nil)
		check(t, got, http.StatusOK, content, "")
		if got.Headers.Get("Content-Length") != "10" || !strings.HasPrefix(got.Headers.Get("Content-Type"), "text/plain") {
			t.Errorf("Content-Length = %q, Content-Type = %q", got.Headers.Get("Content-Length"), got.Headers.Get("Content-Type"))
		}
	})

	for _, tc := range []struct{ name, header, body, contentRange string }{
		{"Bounded", "bytes=2-4", "234", "bytes 2-4/10"},
		{"OpenEnded", "bytes=7-", "789", "bytes 7-9/10"},
		{"Suffix", "bytes=-3", "789", "bytes 7-9/10"},
		{"EndClamped", "bytes=8-99", "89", "bytes 8-9/10"},
	} {
		t.Run("Range"+tc.name, func(t *testing.T) {
			got := serve(t, http.MethodGet, rangeHeader(tc.header))
			check(t, got, http.StatusPartialContent, tc.body, tc.contentRange)
			if want := strconv.Itoa(len(tc.body)); got.Headers.Get("Content-Length") != want {
				t.Errorf("Content-Length = %q, want %s", got.Headers.Get("Content-Length"), want)
			}
			if !closed {
				t.Error("the content was not closed after a 206")
			}
		})
	}

	t.Run("RangeBeyondContentIs416", func(t *testing.T) {
		got := serve(t, http.MethodGet, rangeHeader("bytes=10-"))
		check(t, got, http.StatusRequestedRangeNotSatisfiable, "", "bytes */10")
		if !closed {
			t.Error("the content was not closed on a 416")
		}
	})

	for name, header := range map[string]http.Header{
		"MultiRange":     rangeHeader("bytes=0-1,3-4"),
		"OtherUnit":      rangeHeader("items=0-1"),
		"Malformed":      rangeHeader("bytes=4-2"),
		"IfRangePresent": {"Range": {"bytes=2-4"}, "If-Range": {"\"v1\""}},
	} {
		t.Run("ServedWhole/"+name, func(t *testing.T) {
			check(t, serve(t, http.MethodGet, header), http.StatusOK, content, "")
		})
	}

	t.Run("RangeOnOtherMethodIsIgnored", func(t *testing.T) {
		check(t, serve(t, http.MethodPost, rangeHeader("bytes=2-4")), http.StatusOK, content, "")
	})

	t.Run("FailedSeekIsNotLabelledPartial", func(t *testing.T) {
		read, closed = false, false
		req := httptest.NewRequest(http.MethodGet, "http://example.com/content", nil)
		req.Header.Set("Range", "bytes=2-4")
		got := r.serve(t, func(router httpx.Router) {
			router.GET("/content", func(ctx httpx.Context) error {
				body := failingSeeker{closeTracker{strings.NewReader(content), &read, &closed}}
				return httpx.ServeContent(ctx, "text/plain", int64(len(content)), body)
			})
		}, req)
		if got.Status != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", got.Status)
		}
		if value := got.Headers.Get("Content-Range"); value != "" {
			t.Errorf("Content-Range = %q on the error response, want none", value)
		}
		if !closed {
			t.Error("the content was not closed after a failed seek")
		}
	})

	t.Run("HeadHasHeadersWithoutBody", func(t *testing.T) {
		got := serve(t, http.MethodHead, nil)
		check(t, got, http.StatusOK, "", "")
		if got.Headers.Get("Content-Length") != "10" {
			t.Errorf("Content-Length = %q, want 10", got.Headers.Get("Content-Length"))
		}
		if read || !closed {
			t.Errorf("read = %t, closed = %t, want the content closed without being read", read, closed)
		}
	})

	t.Run("HeadWithRange", func(t *testing.T) {
		got := serve(t, http.MethodHead, rangeHeader("bytes=2-4"))
		check(t, got, http.StatusPartialContent, "", "bytes 2-4/10")
		if got.Headers.Get("Content-Length") != "3" {
			t.Errorf("Content-Length = %q, want 3", got.Headers.Get("Content-Length"))
		}
		if read || !closed {
			t.Errorf("read = %t, closed = %t, want the content closed without being read", read, closed)
		}
	})
}
