package stdx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/go-sphere/httpx"
)

var (
	_ httpx.Context              = (*stdContext)(nil)
	_ httpx.ResponseHeaderEditor = (*stdContext)(nil)
	_ httpx.BodyLimiter          = (*stdContext)(nil)
)

// defaultMultipartMemory mirrors gin's default: parse up to 32 MiB of a
// multipart form in memory, spill the rest to temporary files.
const defaultMultipartMemory = 32 << 20

// stdContext is the whole per-request state: the response writer wrapper, the
// chain position and the state store live inline, so a request needs exactly
// one allocation for the context itself.
type stdContext struct {
	rw     responseWriter
	req    *http.Request
	engine *Engine
	native Native

	route *route
	// values are the captured parameters, positionally matching route.params.
	// valueBuf backs them so routes with few parameters never allocate.
	values   []string
	valueBuf [8]string

	// keys survives across requests: it is cleared, not dropped, when the
	// context is recycled, so a request that stores state does not allocate
	// the map again.
	keys map[string]any

	// enc is bound to &c.rw for the pool's lifetime; JSON reuses it so a
	// response never copies the encoded bytes out of the encoder's buffer.
	enc *json.Encoder

	// query caches URL.Query(); queryRaw is the RawQuery it was parsed from.
	// The cache is only ever read, so it needs no reset: a later request (or
	// a request swapped through Native) with a different query string misses
	// on queryRaw, and one with an equal query string is served an equal map.
	query    url.Values
	queryRaw string

	// uriValues is the url.Values handed to the uri decoder, reused across
	// requests; uriBuf backs its single-element slices.
	uriValues url.Values
	uriBuf    [8][1]string

	// scratch is the buffer DefaultErrorHandler encodes into, reused across
	// requests.
	scratch []byte
}

// reset prepares a pooled context for one request. engine and native are set
// once when the context is created: both are constant for the pool's lifetime,
// so writing them per request would be pure overhead.
func (c *stdContext) reset(w http.ResponseWriter, req *http.Request) {
	c.rw = responseWriter{ResponseWriter: w, status: http.StatusOK}
	c.req = req
	c.route = nil
	c.values = c.valueBuf[:0]
}

// FromStd wraps a plain net/http request pair as httpx.Context. Use it to
// call httpx helpers from an ordinary http.Handler, or from an http.Server's
// own error paths, without mounting a stdx Engine.
//
// The returned context is standalone: it belongs to no Engine and no route, so
// FullPath and Param are empty, Params is nil, ClientIP falls back to the peer
// address because there is no configured trusted-proxy policy to consult, and
// Native().Engine() is nil (see Native). It is not pooled — unlike the contexts
// the Engine hands to handlers — so it costs one allocation per call.
func FromStd(w http.ResponseWriter, req *http.Request) httpx.Context {
	ctx := &stdContext{}
	ctx.native.c = ctx
	ctx.reset(w, req)
	return ctx
}

// maxRetainedKeys bounds the state map a recycled context keeps: a request
// that stored an unusual number of keys should not pin that map for every
// request that follows.
const maxRetainedKeys = 64

// recycle releases per-request state before the context returns to the pool.
func (c *stdContext) recycle() {
	c.req = nil
	c.rw = responseWriter{}
	c.route = nil
	clear(c.values)
	c.values = c.valueBuf[:0]
	if len(c.uriValues) > 0 {
		clear(c.uriBuf[:])
		if len(c.uriValues) > maxRetainedKeys {
			c.uriValues = nil
		} else {
			clear(c.uriValues)
		}
	}
	if len(c.query) > maxRetainedKeys || len(c.queryRaw) > maxRetainedScratch {
		c.query = nil
		c.queryRaw = ""
	}
	switch n := len(c.keys); {
	case n == 0:
	case n > maxRetainedKeys:
		c.keys = nil
	default:
		clear(c.keys)
	}
	if cap(c.scratch) > maxRetainedScratch {
		c.scratch = nil
	}
}

// maxRetainedScratch bounds the error-body buffer a recycled context keeps,
// for the same reason as maxRetainedKeys.
const maxRetainedScratch = 4 << 10

// Native is what AsNativeContext yields on this adapter: the plain net/http
// pair this adapter runs on. Replacing the request (or the writer) here is
// visible to the rest of the chain, which is what lets AdaptStdMiddleware
// forward request mutations and writer wrapping.
//
// On a context built by FromStd every method here works on the pair that went
// in, with one exception: Engine returns nil, because such a context belongs to
// no Engine. That is the whole of the degradation on this type —
// Request/SetRequest/ResponseWriter/SetWriter/Written/MarkWritten/Unwrap read and
// write that pair and consult nothing else.
type Native struct {
	c *stdContext
}

// Request returns the current request.
func (n *Native) Request() *http.Request { return n.c.req }

// SetRequest replaces the request the rest of the chain reads from.
func (n *Native) SetRequest(req *http.Request) { n.c.req = req }

// ResponseWriter returns the adapter's writer, which tracks whether the
// response was committed. Write through it, not around it, so Committed and
// error rendering stay accurate.
func (n *Native) ResponseWriter() http.ResponseWriter { return &n.c.rw }

// SetWriter replaces the underlying writer the adapter's writer forwards to,
// for example with a wrapping writer from a net/http middleware.
func (n *Native) SetWriter(w http.ResponseWriter) {
	n.c.rw.ResponseWriter = w
	// A wrapping writer may own a different header map.
	n.c.rw.header = nil
}

// Engine returns the Engine serving this request, or nil on a context built by
// FromStd. Callers must check it: a nil *Engine has no usable methods. Returning
// nil is deliberate — a stand-in engine would answer for a route table and a
// trusted-proxy policy that do not exist, which is a worse failure than one the
// caller can see.
func (n *Native) Engine() *Engine { return n.c.engine }

// Written reports whether the response has been committed.
func (n *Native) Written() bool { return n.c.rw.written }

// MarkWritten records that the response was committed with status through
// the underlying writer directly, so no error body is rendered over it. It
// has no effect when the response is already committed.
func (n *Native) MarkWritten(status int) { n.c.rw.markWritten(status) }

// Unwrap returns the writer and request a net/http handler should be served
// with; it is ResponseWriter and Request in one call.
func (n *Native) Unwrap() (http.ResponseWriter, *http.Request) { return &n.c.rw, n.c.req }

// Request (httpx.Request)

func (c *stdContext) Method() string { return c.req.Method }

func (c *stdContext) Path() string { return c.req.URL.Path }

func (c *stdContext) FullPath() string {
	if c.route == nil {
		return ""
	}
	return c.route.pattern
}

func (c *stdContext) ClientIP() string {
	if c.engine == nil {
		// A context built by FromStd has no Engine and therefore no
		// trusted-proxy policy. Fall back to the peer address, which is what
		// the configured-but-empty policy does too: never trust forwarding
		// headers we cannot attribute to a trusted hop.
		return remoteIP(c.req)
	}
	return c.engine.clientIP(c.req)
}

func (c *stdContext) Param(key string) string {
	if c.route == nil {
		return ""
	}
	for i, name := range c.route.params {
		if name == key && i < len(c.values) {
			return c.values[i]
		}
	}
	return ""
}

func (c *stdContext) Params() map[string]string {
	if c.route == nil || len(c.route.params) == 0 {
		return nil
	}
	out := make(map[string]string, len(c.route.params))
	for i, name := range c.route.params {
		if i < len(c.values) {
			out[name] = c.values[i]
		}
	}
	return out
}

// queryValues parses the query string once per request. A request without a
// query string yields nil, which every reader below handles.
func (c *stdContext) queryValues() url.Values {
	raw := c.req.URL.RawQuery
	if raw == "" {
		return nil
	}
	if c.query == nil || c.queryRaw != raw {
		c.query = c.req.URL.Query()
		c.queryRaw = raw
	}
	return c.query
}

func (c *stdContext) Query(key string) string {
	return c.queryValues().Get(key)
}

func (c *stdContext) Queries() map[string][]string {
	queries := c.queryValues()
	if len(queries) == 0 {
		return nil
	}
	out := make(map[string][]string, len(queries))
	for k, v := range queries {
		out[k] = append([]string(nil), v...)
	}
	return out
}

func (c *stdContext) RawQuery() string { return c.req.URL.RawQuery }

func (c *stdContext) Header(key string) string { return c.req.Header.Get(key) }

func (c *stdContext) Headers() map[string][]string {
	src := c.req.Header
	if len(src) == 0 {
		return nil
	}
	out := make(map[string][]string, len(src))
	for k, v := range src {
		ck := textproto.CanonicalMIMEHeaderKey(k)
		out[ck] = append(out[ck], v...)
	}
	return out
}

func (c *stdContext) Cookie(name string) (string, error) {
	cookie, err := c.req.Cookie(name)
	if err != nil {
		return "", http.ErrNoCookie
	}
	return cookie.Value, nil
}

func (c *stdContext) Cookies() map[string]string {
	raw := c.req.Cookies()
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for _, cookie := range raw {
		out[cookie.Name] = cookie.Value
	}
	return out
}

func (c *stdContext) FormValue(key string) string { return c.req.FormValue(key) }

func withoutRawQuery(req *http.Request) *http.Request {
	if req.URL == nil || req.URL.RawQuery == "" {
		return req
	}
	copyReq := *req
	u := *copyReq.URL
	u.RawQuery = ""
	copyReq.URL = &u
	return &copyReq
}

func (c *stdContext) MultipartForm() (*multipart.Form, error) {
	form, err := c.parseMultipartForm()
	return form, httpx.WrapBindError(err)
}

func (c *stdContext) parseMultipartForm() (*multipart.Form, error) {
	if c.req.MultipartForm == nil {
		iso := withoutRawQuery(c.req)
		err := iso.ParseMultipartForm(defaultMultipartMemory)
		if iso != c.req {
			c.req.PostForm = iso.PostForm
			c.req.MultipartForm = iso.MultipartForm
		}
		if err != nil {
			return nil, err
		}
	}
	return c.req.MultipartForm, nil
}

func (c *stdContext) FormFile(name string) (*multipart.FileHeader, error) {
	if _, err := c.MultipartForm(); err != nil {
		return nil, err
	}
	file, header, err := c.req.FormFile(name)
	if err != nil {
		return nil, httpx.WrapBindError(err)
	}
	_ = file.Close()
	return header, nil
}

func (c *stdContext) BodyRaw() ([]byte, error) {
	if c.req.Body == nil {
		return nil, nil
	}
	body, err := readBody(c.req.Body, c.req.ContentLength)
	if err != nil {
		return nil, err
	}
	_ = c.req.Body.Close()
	// Restore the body so a binder running after this still sees it. The
	// returned slice is a fresh copy the caller owns (BodyAccess contract).
	c.req.Body = io.NopCloser(bytes.NewReader(body))
	return body, nil
}

// maxBodyPrealloc caps what readBody allocates on the strength of
// Content-Length alone: a client may declare far more than it sends.
const maxBodyPrealloc = 4 << 20

// readBody reads r to EOF. With a trustworthy size it allocates once, where
// io.ReadAll would grow through a dozen buffers and copy the body twice.
func readBody(r io.Reader, size int64) ([]byte, error) {
	if size < 0 || size > maxBodyPrealloc {
		return io.ReadAll(r)
	}
	// One byte of slack lets the final Read report EOF without regrowing.
	buf := make([]byte, 0, size+1)
	for {
		if len(buf) == cap(buf) {
			// More than declared: net/http truncates at Content-Length, but a
			// Body installed by middleware need not.
			rest, err := io.ReadAll(r)
			return append(buf, rest...), err
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err == io.EOF {
			return buf, nil
		}
		if err != nil {
			return buf, err
		}
	}
}

func (c *stdContext) BodyReader() io.ReadCloser {
	if c.req.Body != nil {
		return c.req.Body
	}
	return http.NoBody
}

// LimitBody implements httpx.BodyLimiter.
func (c *stdContext) LimitBody(n int64) error {
	return httpx.LimitRequestBody(c.rw.ResponseWriter, c.req, n)
}

// Binder (httpx.Binder)

func (c *stdContext) BindJSON(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	if c.req.Body == nil {
		return httpx.WrapBindError(io.EOF)
	}
	// The body is read whole and unmarshaled in place: a json.Decoder costs
	// three allocations before it has read a byte.
	body, err := readBody(c.req.Body, c.req.ContentLength)
	if err != nil {
		return httpx.WrapBindError(err)
	}
	if len(body) == 0 {
		// What a Decoder reports for an empty body.
		return httpx.WrapBindError(io.EOF)
	}
	return httpx.WrapBindError(json.Unmarshal(body, dst))
}

func (c *stdContext) BindQuery(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	values := c.queryValues()
	if len(values) == 0 {
		// Nothing to decode. The decoder would still walk every field of dst
		// by reflection to find that out — about 60 ns, which a generated
		// handler pays on every request because it binds the query
		// unconditionally. Decoding an empty map sets nothing and the decoder
		// has no default-value tags, so leaving dst alone is the same result.
		// The same shortcut BindURI takes when the route has no parameters.
		return nil
	}
	return httpx.WrapBindError(decodeFormValues(queryDecoder, dst, values))
}

func (c *stdContext) BindForm(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	if isMultipart(c.req) {
		if _, err := c.MultipartForm(); err != nil {
			return httpx.WrapBindError(err)
		}
	} else if c.req.PostForm == nil {
		iso := withoutRawQuery(c.req)
		err := iso.ParseForm()
		if iso != c.req {
			c.req.PostForm = iso.PostForm
		}
		if err != nil {
			return httpx.WrapBindError(err)
		}
	}
	values := c.req.PostForm
	if c.req.MultipartForm != nil && len(c.req.MultipartForm.Value) > 0 {
		values = url.Values(c.req.MultipartForm.Value)
	}
	return httpx.WrapBindError(decodeFormValues(formDecoder, dst, values))
}

func (c *stdContext) BindURI(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	if c.route != nil && len(c.route.params) > 0 {
		values := c.uriValues
		if values == nil {
			values = make(url.Values, len(c.uriBuf))
			c.uriValues = values
		}
		for i, name := range c.route.params {
			if i >= len(c.values) {
				break
			}
			if i < len(c.uriBuf) {
				c.uriBuf[i][0] = c.values[i]
				values[name] = c.uriBuf[i][:]
			} else {
				values[name] = []string{c.values[i]}
			}
		}
		err := decodeFormValues(uriDecoder, dst, values)
		clear(values)
		return httpx.WrapBindError(err)
	}
	return nil
}

func (c *stdContext) BindHeader(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	// The live header map goes straight to the decoder, which only reads it,
	// so binding allocates no copy of the headers. Both agree on canonical
	// keys: net/http canonicalizes on parse and in Header.Set, which is the
	// same assumption Header() already makes when it looks one up.
	return httpx.WrapBindError(decodeFormValues(headerDecoder, dst, url.Values(c.req.Header)))
}

// Responder (httpx.Responder)

func (c *stdContext) Status(code int) {
	// Records the status without producing a response: a later Write or the
	// engine's final commit uses it. A bare Status must not count as a
	// committed response, or an error after it would be swallowed.
	if !c.rw.written {
		c.rw.status = code
	}
}

// Content-Type values are stored as ready-made slices: assigning one into the
// header map is what gin does too, and it is the difference between zero and
// one allocation per response. append on a full slice always reallocates, so
// a later Header.Add cannot write into the shared value.
var (
	jsonContentType = []string{"application/json; charset=utf-8"}
	textContentType = []string{"text/plain; charset=utf-8"}
)

// setContentType labels the response with v unless it is already committed,
// so ResponseHeaderValues never reports a type the client did not receive.
// With keep, a Content-Type the handler set itself wins.
func (c *stdContext) setContentType(v []string, keep bool) {
	if c.rw.written {
		return
	}
	h := c.rw.Header()
	if keep {
		if _, ok := h["Content-Type"]; ok {
			return
		}
	}
	h["Content-Type"] = v
}

// dropContentLength removes a length declared for a body the handler then
// replaced with another one, typically an error's: net/http would cut the
// response at it. A HEAD response keeps it, having no body to disagree with.
func (c *stdContext) dropContentLength() {
	if c.rw.written {
		return
	}
	h := c.rw.Header()
	if _, ok := h["Content-Length"]; ok && c.req.Method != http.MethodHead {
		delete(h, "Content-Length")
	}
}

func (c *stdContext) JSON(code int, v any) error {
	if c.commitsBodyless(code) {
		if _, err := json.Marshal(v); err != nil {
			return err
		}
		c.setContentType(jsonContentType, true)
		c.rw.WriteHeader(code)
		return nil
	}
	prevStatus := c.rw.status
	if !c.rw.written {
		c.rw.status = code
	}
	if c.enc == nil {
		c.enc = json.NewEncoder((*jsonBodyWriter)(&c.rw))
	}
	// Encode marshals fully before its single Write, so a value that cannot
	// be encoded leaves the body untouched; restoring the status leaves the
	// whole response as it was.
	if err := c.enc.Encode(v); err != nil {
		if !c.rw.written {
			c.rw.status = prevStatus
		}
		// A failed Write is sticky on the encoder; drop it so the recycled
		// context is not poisoned for the next request.
		c.enc = nil
		return err
	}
	return nil
}

// writeJSONBytes writes b, already-encoded JSON, as JSON writes an encoded
// value: same status handling, same Content-Type rule.
func (c *stdContext) writeJSONBytes(code int, b []byte) error {
	if c.commitsBodyless(code) {
		c.setContentType(jsonContentType, true)
		c.rw.WriteHeader(code)
		return nil
	}
	if !c.rw.written {
		c.rw.status = code
	}
	_, err := (*jsonBodyWriter)(&c.rw).Write(b)
	return err
}

// jsonBodyWriter is the sink the pooled encoder writes to. It sets the
// content type on the way through, unless the handler set one or the response
// is already committed, and drops the '\n' json.Encoder appends after every
// value: compact JSON never contains a raw newline, so the last byte of a
// chunk being one means it is the terminator.
type jsonBodyWriter responseWriter

func (w *jsonBodyWriter) Write(p []byte) (int, error) {
	n := len(p)
	if n > 0 && p[n-1] == '\n' {
		p = p[:n-1]
	}
	rw := (*responseWriter)(w)
	if !rw.written {
		h := rw.Header()
		if !hasHeaderKey(h, "Content-Type") {
			h["Content-Type"] = jsonContentType
		}
		// Whatever length was declared, it was for a body this one replaces.
		delete(h, "Content-Length")
	}
	if _, err := rw.Write(p); err != nil {
		return 0, err
	}
	return n, nil
}

func hasHeaderKey(h http.Header, key string) bool {
	_, ok := h[key]
	return ok
}

func (c *stdContext) commitsBodyless(code int) bool {
	if c.rw.written {
		return bodyless(c.rw.status)
	}
	return bodyless(code)
}

func (c *stdContext) Text(code int, s string) error {
	c.setContentType(textContentType, false)
	c.dropContentLength()
	bl := c.commitsBodyless(code)
	c.rw.WriteHeader(code)
	if bl {
		return nil
	}
	_, err := io.WriteString(&c.rw, s)
	return err
}

func (c *stdContext) NoContent(code int) error {
	c.rw.WriteHeader(code)
	return nil
}

func (c *stdContext) Bytes(code int, b []byte, contentType string) error {
	bl := c.commitsBodyless(code)
	if !c.rw.written {
		if contentType == "" {
			contentType = http.DetectContentType(b)
		}
		c.setContentType([]string{contentType}, false)
		c.dropContentLength()
	}
	c.rw.WriteHeader(code)
	if bl {
		return nil
	}
	_, err := c.rw.Write(b)
	return err
}

func (c *stdContext) DataFromReader(code int, contentType string, r io.Reader, size int64) error {
	if rc, ok := r.(io.Closer); ok {
		defer func() { _ = rc.Close() }()
	}
	if contentType != "" {
		c.setContentType([]string{contentType}, false)
	}
	if c.commitsBodyless(code) {
		c.rw.WriteHeader(code)
		return nil
	}
	if r != nil && size >= 0 && !c.rw.written {
		c.rw.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	c.rw.WriteHeader(code)
	if r == nil {
		return nil
	}
	_, err := io.Copy(&c.rw, r)
	return err
}

func (c *stdContext) File(path string) error {
	return httpx.ServeFile(&c.rw, c.req, path)
}

func (c *stdContext) Redirect(code int, location string) error {
	if !httpx.ValidRedirectCode(code) {
		return httpx.NewInternalServerError(fmt.Sprintf("cannot redirect with status code %d", code))
	}
	if c.rw.written {
		return nil
	}
	http.Redirect(&c.rw, c.req, location, code)
	return nil
}

func (c *stdContext) SetHeader(key, value string) {
	if c.rw.written {
		return
	}
	c.rw.Header().Set(key, value)
}

func (c *stdContext) AddHeader(key, value string) {
	if c.rw.written {
		return
	}
	c.rw.Header().Add(key, value)
}

func (c *stdContext) ResponseHeaderValues(key string) []string {
	return slices.Clone(c.rw.Header().Values(key))
}

func (c *stdContext) SetCookie(cookie *http.Cookie) {
	if cookie != nil && !c.rw.written {
		http.SetCookie(&c.rw, cookie)
	}
}

// StateStore (httpx.StateStore)

func (c *stdContext) Set(key string, val any) {
	if c.keys == nil {
		c.keys = make(map[string]any, 8)
	}
	c.keys[key] = val
}

func (c *stdContext) Get(key string) (any, bool) {
	// A stored nil reports as absent so every adapter agrees (echo and fiber
	// cannot tell nil from missing).
	val, ok := c.keys[key]
	if !ok || val == nil {
		return nil, false
	}
	return val, true
}

// Context (context.Context accessor)

func (c *stdContext) Context() context.Context { return c.req.Context() }

func (c *stdContext) SetContext(ctx context.Context) {
	if ctx != nil {
		c.req = c.req.WithContext(ctx)
	}
}

func (c *stdContext) StatusCode() int { return c.rw.status }

// Committed reports whether the response header has been written. The wrapper
// in responseWriter already records it — it is what keeps an error from being
// rendered over a response — so this reads net/http's own predicate.
func (c *stdContext) Committed() bool { return c.rw.written }

func (c *stdContext) NativeContext() any { return &c.native }

// Flush implements httpx.Flusher: the first flush commits status and headers.
// A writer that cannot flush is not an error; see flush.
func (c *stdContext) Flush() error {
	if !c.rw.written {
		c.rw.WriteHeader(c.rw.status)
	}
	return flush(c.rw.ResponseWriter)
}

// flush sends w's buffered data to the client, and reports nothing when w has
// no way to: the httpx.Flusher contract makes an unsupported flush a no-op, and
// gin and httputil.ReverseProxy do the same. A writer with no Flush is not
// exotic — http.TimeoutHandler's is one, as is any wrapper written before
// Unwrap existed — and Stream must still run its callback on one.
//
// The direct assertion comes first because it is the common case and costs
// nothing; the controller is what follows an Unwrap chain, at the price of
// allocating the ErrNotSupported it returns when the chain ends nowhere.
func flush(w http.ResponseWriter) error {
	if w == nil {
		return nil
	}
	for cur := w; cur != nil; {
		if f, ok := cur.(http.Flusher); ok {
			f.Flush()
			return nil
		}
		u, ok := cur.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		cur = u.Unwrap()
	}
	if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

// Stream implements httpx.Streamer: the response is committed before fn runs
// and every write inside fn reaches the client immediately.
func (c *stdContext) Stream(code int, contentType string, fn func(w io.Writer) error) error {
	bl := c.commitsBodyless(code)
	if contentType != "" {
		c.setContentType([]string{contentType}, false)
	}
	c.rw.WriteHeader(code)
	if err := c.Flush(); err != nil {
		return err
	}
	if fn == nil {
		return nil
	}
	if bl {
		return fn(discardFlushWriter{c: c})
	}
	return fn(flushWriter{c: c})
}

type flushWriter struct{ c *stdContext }

func (w flushWriter) Write(p []byte) (int, error) {
	n, err := w.c.rw.Write(p)
	if err != nil {
		return n, err
	}
	return n, w.c.Flush()
}

type discardFlushWriter struct{ c *stdContext }

func (w discardFlushWriter) Write(p []byte) (int, error) {
	if err := w.c.Flush(); err != nil {
		return 0, err
	}
	return len(p), nil
}

// responseWriter records whether a response was produced, which is what keeps
// an error from being rendered over it, and what StatusCode reports.
type responseWriter struct {
	http.ResponseWriter
	// header caches the underlying writer's map until the response is
	// committed. Before that point the real Header() has no side effect, so
	// the cache is exact; after it, net/http snapshots the map on access so
	// later changes are not sent, and the call goes through again to keep
	// that. http.ServeContent alone reads or writes the header a dozen times.
	header  http.Header
	status  int
	written bool
}

func (w *responseWriter) Header() http.Header {
	if w.written {
		return w.ResponseWriter.Header()
	}
	if w.header == nil {
		w.header = w.ResponseWriter.Header()
	}
	return w.header
}

func (w *responseWriter) WriteHeader(code int) {
	if w.written {
		return
	}
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.status = code
	w.written = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(p []byte) (int, error) {
	if !w.written {
		w.WriteHeader(w.status)
	}
	return w.ResponseWriter.Write(p)
}

// markWritten records a response produced through the underlying writer
// directly, which is how an adapted net/http middleware short-circuits.
func (w *responseWriter) markWritten(status int) {
	if !w.written {
		w.status = status
		w.written = true
	}
}

// Unwrap lets http.ResponseController reach the real writer, so Flush, Hijack
// and deadlines keep working through this wrapper.
func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responseWriter) Flush() {
	if !w.written {
		w.WriteHeader(w.status)
	}
	_ = flush(w.ResponseWriter)
}

func (w *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		// A hijacked connection is a produced response: nothing may render an
		// error body over it afterwards.
		w.written = true
	}
	return conn, rw, err
}

func (w *responseWriter) ReadFrom(r io.Reader) (int64, error) {
	if !w.written {
		w.WriteHeader(w.status)
	}
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(w.ResponseWriter, r)
}

func bodyless(code int) bool {
	return code >= 100 && code < 200 || code == http.StatusNoContent || code == http.StatusNotModified
}

func isMultipart(req *http.Request) bool {
	ct := req.Header.Get("Content-Type")
	mediaType, _, _ := strings.Cut(strings.TrimSpace(ct), ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "multipart/form-data")
}
