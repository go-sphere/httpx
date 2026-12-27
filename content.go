package httpx

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// ServeContent answers a GET or HEAD request with size bytes read from r,
// honoring a single byte range. It is the portable counterpart of
// http.ServeContent for content that is not a named file ([Responder.File]
// covers those), built from the Context methods every adapter implements.
//
// Every response carries Accept-Ranges: bytes. A request with
// "Range: bytes=a-b", "bytes=a-" or "bytes=-n" for a satisfiable range gets
// 206 with Content-Range and a Content-Length of the slice; one that starts at
// or beyond size gets 416 with "Content-Range: bytes */size". Every other
// request is answered with the whole content and 200: no Range header, a unit
// other than bytes, a malformed or multi-range value, or an If-Range header
// (ServeContent has no validator to compare it with, so it never resumes
// against one). HEAD gets the status and headers its GET would, without a
// body and without reading r. A Range header on any other method is ignored.
//
// contentType is sent as the Content-Type unless empty. size must be the exact
// length of r, from its start, and r must be positioned at its start. Like
// [Responder.DataFromReader], ServeContent closes r when it implements
// io.Closer, on every path.
func ServeContent(ctx Context, contentType string, size int64, r io.ReadSeeker) error {
	closeReader := func() {
		if c, ok := r.(io.Closer); ok {
			_ = c.Close()
		}
	}
	method := ctx.Method()
	ctx.SetHeader("Accept-Ranges", "bytes")

	length, status := size, http.StatusOK
	if value := ctx.Header("Range"); value != "" && ctx.Header("If-Range") == "" &&
		(method == http.MethodGet || method == http.MethodHead) {
		switch first, last, ok := parseRange(value, size); {
		case !ok: // not a single satisfiable-looking range: serve it all
		case first < 0: // starts beyond the content
			ctx.SetHeader("Content-Range", fmt.Sprintf("bytes */%d", size))
			closeReader()
			return ctx.NoContent(http.StatusRequestedRangeNotSatisfiable)
		default:
			if method == http.MethodGet {
				if _, err := r.Seek(first, io.SeekStart); err != nil {
					closeReader()
					return InternalServerError(err)
				}
			}
			length, status = last-first+1, http.StatusPartialContent
			ctx.SetHeader("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, size))
		}
	}

	if method == http.MethodHead {
		closeReader()
		return ctx.DataFromReader(status, contentType, http.NoBody, length)
	}
	if status == http.StatusOK {
		return ctx.DataFromReader(status, contentType, r, length)
	}
	body := NewReadCloser(io.LimitReader(r, length), func() error {
		closeReader()
		return nil
	})
	return ctx.DataFromReader(status, contentType, body, length)
}

// parseRange reads a Range header value against content of the given size. ok
// is false when the value is not a single bytes range, and the content should
// be served whole. Otherwise it returns the first and last byte to send, or a
// negative first when the range lies beyond the content.
func parseRange(value string, size int64) (first, last int64, ok bool) {
	spec, found := strings.CutPrefix(value, "bytes=")
	if !found || spec == "" || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	from, to, found := strings.Cut(spec, "-")
	if !found {
		return 0, 0, false
	}
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	if from == "" { // bytes=-n: the last n bytes
		n, err := strconv.ParseUint(to, 10, 63)
		if err != nil {
			return 0, 0, false
		}
		if n == 0 || size == 0 {
			return -1, 0, true
		}
		return max(size-int64(n), 0), size - 1, true
	}
	a, err := strconv.ParseUint(from, 10, 63)
	if err != nil {
		return 0, 0, false
	}
	b := uint64(1)<<63 - 1
	if to != "" {
		if b, err = strconv.ParseUint(to, 10, 63); err != nil || b < a {
			return 0, 0, false
		}
	}
	if int64(a) >= size {
		return -1, 0, true
	}
	return int64(a), min(int64(b), size-1), true
}
