package echox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/go-sphere/httpx"
	"github.com/labstack/echo/v4"
)

var (
	_ httpx.Context              = (*echoContext)(nil)
	_ httpx.ResponseHeaderEditor = (*echoContext)(nil)
	_ httpx.BodyLimiter          = (*echoContext)(nil)
)

type echoContext struct {
	ctx echo.Context
	// wildcards is the engine's named-wildcard table, or nil for a context
	// built by FromEcho. Carrying the pointer here is what scopes the mapping
	// to one engine; the context is heap-allocated per request either way, so
	// the field costs no extra allocation.
	wildcards *wildcardTable
}

func newEchoContext(ctx echo.Context, wildcards *wildcardTable) *echoContext {
	return &echoContext{
		ctx:       ctx,
		wildcards: wildcards,
	}
}

// FromEcho wraps an echo.Context as httpx.Context. Use it from an echo
// HTTPErrorHandler or native middleware to write through httpx helpers.
//
// It has no engine behind it, so it cannot resolve this adapter's named-wildcard
// normalization: on a route registered as /files/*filepath, FullPath reports
// echo's own "/files/*", Param("filepath") and BindURI's uri:"filepath" are
// empty, and Params carries the value under "*". Param("*") reaches the value on
// any route. The name lives in the engine's table, which only a context the
// adapter built holds a pointer to.
func FromEcho(ctx echo.Context) httpx.Context {
	return newEchoContext(ctx, nil)
}

// Request (httpx.Request)

func (c *echoContext) Method() string {
	return c.ctx.Request().Method
}

func (c *echoContext) Path() string {
	return c.ctx.Request().URL.Path
}

// unmatchedRouteKey marks a request echo raised its own 404 or 405 for, so
// FullPath can report no pattern for it. Echo's 405 leaves the registered path
// of the node whose *method* did not match on the context, and a layer keyed on
// FullPath — authorization, rate limiting — would read that as a route that
// handled the request, while the other adapters report nothing.
const unmatchedRouteKey = "httpx.echox.unmatchedRoute"

// routeErrorKey marks an error a registered route returned to echo, so the
// engine's error handler never treats it as echo's own unmatched-path error.
const routeErrorKey = "httpx.echox.routeError"

// FullPath reports the route pattern as it was registered. When the pattern
// carried a named wildcard, FixWildcardPathIfNeed rewrote it to echo's
// anonymous form ("/files/*filepath" -> "/files/*") because echo has no named
// wildcards — that rewrite is this adapter's business and must not surface
// here, or a caller matching on FullPath (downstream auth and rate limiting do)
// would see a different pattern than it registered. The trailing-byte check
// keeps a route without a wildcard from paying the map lookup.
//
// A path no route accepted the request for reports no pattern at all; see
// unmatchedRouteKey.
func (c *echoContext) FullPath() string {
	if unmatched, _ := c.ctx.Get(unmatchedRouteKey).(bool); unmatched {
		return ""
	}
	pattern := c.ctx.Path()
	if lastCharIs('*', pattern) {
		if route, ok := c.wildcards.lookup(c.ctx.Request().Method, pattern); ok {
			return route.pattern
		}
	}
	return pattern
}

func (c *echoContext) ClientIP() string {
	return c.ctx.RealIP()
}

func (c *echoContext) Param(key string) string {
	v := c.ctx.Param(key)
	if v == "" && key != "*" {
		// Named wildcard rewritten to "*" at registration time.
		if c.wildcardParamName() == key {
			v = c.ctx.Param("*")
		}
	}
	return c.paramValue(v)
}

func (c *echoContext) Params() map[string]string {
	names := c.ctx.ParamNames()
	if len(names) == 0 {
		return nil
	}
	out := make(map[string]string, len(names))
	c.visitParams(func(name, value string) {
		out[name] = value
	})
	return out
}

func (c *echoContext) visitParams(fn func(name, value string)) {
	names := c.ctx.ParamNames()
	if len(names) == 0 {
		return
	}
	values := c.ctx.ParamValues()
	decode := c.decodesParams()
	wildcard := c.wildcardParamName()
	for i, name := range names {
		value := ""
		if i < len(values) {
			value = values[i]
			if decode {
				value = decodeParamValue(value)
			}
		}
		if name == "*" && wildcard != "" {
			name = wildcard
		}
		fn(name, value)
	}
}

// paramsFillOneSegment reports whether every ":name" parameter holds exactly
// one path segment. echo lets the last one swallow the rest of the path, so
// /users/:id also matches /users/1/posts, and accepts an empty one.
func (c *echoContext) paramsFillOneSegment() bool {
	names, values := c.ctx.ParamNames(), c.ctx.ParamValues()
	for i, name := range names {
		if name == "*" {
			continue
		}
		if v := c.paramValue(values[i]); v == "" || strings.Contains(v, "/") {
			return false
		}
	}
	return true
}

// wildcardParamName reports the name the matched route's wildcard was
// registered with, or "" when the route has no named wildcard. echo only knows
// the parameter as "*"; every reading of the parameter set (Param, Params,
// BindURI) resolves it back through here so none of them can disagree.
func (c *echoContext) wildcardParamName() string {
	pattern := c.ctx.Path()
	if !lastCharIs('*', pattern) {
		return ""
	}
	route, ok := c.wildcards.lookup(c.ctx.Request().Method, pattern)
	if !ok {
		return ""
	}
	return route.param
}

// paramValue makes a route parameter read the same as on gin, hertz and stdx.
//
// echo matches on URL.RawPath when the standard library set it, which happens
// exactly when a segment carries an escape whose decoded form re-encodes
// differently — "%2F" above all, since "/" is not escaped on the way back. The
// parameter then arrives percent-encoded where the other adapters hand back the
// decoded value. An ordinary request leaves RawPath empty and echo already
// matched the decoded path, so the checks are ordered to cost a pointer
// comparison and, only past that, a byte scan.
//
// Gating on RawPath rather than on the '%' alone is what keeps this from
// decoding twice: "/decode/a%252Fb" arrives with RawPath empty and echo's
// parameter already reads "a%2Fb", which is the value the caller sent.
func (c *echoContext) paramValue(v string) string {
	if !c.decodesParams() {
		return v
	}
	return decodeParamValue(v)
}

// decodesParams reports whether route parameters of *this* request still carry
// percent-escapes the other adapters would have decoded.
func (c *echoContext) decodesParams() bool {
	return c.ctx.Request().URL.RawPath != ""
}

func decodeParamValue(v string) string {
	if !strings.ContainsRune(v, '%') {
		return v
	}
	decoded, err := url.PathUnescape(v)
	if err != nil {
		// A malformed escape is not an escape; hand back what was matched.
		return v
	}
	return decoded
}

func (c *echoContext) Query(key string) string {
	return c.ctx.QueryParam(key)
}

func (c *echoContext) Queries() map[string][]string {
	values := c.ctx.QueryParams()
	if len(values) == 0 {
		return nil
	}
	out := make(map[string][]string, len(values))
	for k, v := range values {
		out[k] = append([]string(nil), v...)
	}
	return out
}

func (c *echoContext) RawQuery() string {
	return c.ctx.QueryString()
}

func (c *echoContext) Header(key string) string {
	return c.ctx.Request().Header.Get(key)
}

func (c *echoContext) Headers() map[string][]string {
	src := c.ctx.Request().Header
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

func (c *echoContext) Cookie(name string) (string, error) {
	cookie, err := c.ctx.Cookie(name)
	if err != nil {
		return "", http.ErrNoCookie
	}
	return cookie.Value, nil
}

func (c *echoContext) Cookies() map[string]string {
	raw := c.ctx.Cookies()
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for _, cookie := range raw {
		out[cookie.Name] = cookie.Value
	}
	return out
}

func (c *echoContext) FormValue(key string) string {
	return c.ctx.FormValue(key)
}

func (c *echoContext) MultipartForm() (*multipart.Form, error) {
	form, err := c.parseMultipartForm()
	return form, httpx.WrapBindError(err)
}

func (c *echoContext) parseMultipartForm() (*multipart.Form, error) {
	req := c.ctx.Request()
	if req.MultipartForm == nil {
		iso := withoutRawQuery(req)
		err := iso.ParseMultipartForm(32 << 20)
		if iso != req {
			req.PostForm = iso.PostForm
			req.MultipartForm = iso.MultipartForm
		}
		if err != nil {
			return nil, err
		}
	}
	return req.MultipartForm, nil
}

func (c *echoContext) FormFile(name string) (*multipart.FileHeader, error) {
	if _, err := c.MultipartForm(); err != nil {
		return nil, err
	}
	header, err := c.ctx.FormFile(name)
	return header, httpx.WrapBindError(err)
}

const maxBodyPrealloc = 4 << 20

func readBody(r io.Reader, size int64) ([]byte, error) {
	if size < 0 || size > maxBodyPrealloc {
		return io.ReadAll(r)
	}
	buf := make([]byte, 0, size+1)
	for {
		if len(buf) == cap(buf) {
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

func (c *echoContext) BodyRaw() ([]byte, error) {
	req := c.ctx.Request()
	if req.Body == nil {
		return nil, nil
	}
	body, err := readBody(req.Body, req.ContentLength)
	if err != nil {
		return nil, err
	}
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(body))
	return body, nil
}

func (c *echoContext) BodyReader() io.ReadCloser {
	if body := c.ctx.Request().Body; body != nil {
		return body
	}
	return http.NoBody
}

// LimitBody implements httpx.BodyLimiter.
func (c *echoContext) LimitBody(n int64) error {
	return httpx.LimitRequestBody(c.ctx.Response(), c.ctx.Request(), n)
}

// Binder (httpx.Binder)

func (c *echoContext) BindJSON(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	body := c.ctx.Request().Body
	if body == nil {
		return httpx.WrapBindError(io.EOF)
	}
	return httpx.WrapBindError(json.NewDecoder(body).Decode(dst))
}

func (c *echoContext) BindQuery(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	req := c.ctx.Request()
	if req == nil || req.URL == nil || req.URL.RawQuery == "" {
		return nil
	}
	return httpx.WrapBindError(decodeFormValues(queryDecoder, dst, c.ctx.QueryParams()))
}

func (c *echoContext) BindForm(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	return httpx.WrapBindError(bindForm(dst, c.ctx))
}

func (c *echoContext) BindURI(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	return httpx.WrapBindError(c.bindURIWithForm(dst))
}

func (c *echoContext) BindHeader(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	req := c.ctx.Request()
	if req == nil || len(req.Header) == 0 {
		return nil
	}
	return httpx.WrapBindError(decodeFormValues(headerDecoder, dst, url.Values(req.Header)))
}

// Responder (httpx.Responder)

func (c *echoContext) Status(code int) {
	if !c.ctx.Response().Committed {
		c.ctx.Response().Status = code
	}
}

func (c *echoContext) commitsBodyless(code int) bool {
	if resp := c.ctx.Response(); resp.Committed {
		return bodyless(resp.Status)
	}
	return bodyless(code)
}

// dropContentLength removes a length declared for a body the handler then
// replaced with another one, typically an error's: net/http would cut the
// response at it. A HEAD response keeps it, having no body to disagree with.
func (c *echoContext) dropContentLength() {
	resp := c.ctx.Response()
	if resp.Committed {
		return
	}
	h := resp.Header()
	if _, ok := h[echo.HeaderContentLength]; ok && c.ctx.Request().Method != http.MethodHead {
		delete(h, echo.HeaderContentLength)
	}
}

func (c *echoContext) JSON(code int, v any) error {
	resp := c.ctx.Response()
	committed := resp.Committed
	_, hadType := resp.Header()[echo.HeaderContentType]
	if c.commitsBodyless(code) {
		if _, err := json.Marshal(v); err != nil {
			return err
		}
		if !committed && !hadType {
			c.setContentType("application/json; charset=utf-8")
		}
		c.commit(code)
		return nil
	}
	// echo labels JSON "application/json" where the other four adapters add
	// "; charset=utf-8". Write it first when unset so a preset header (including
	// an explicit empty value) or "+json" media type is preserved.
	if !committed && !hadType {
		c.setContentType("application/json; charset=utf-8")
	}
	prev, length := resp.Status, resp.Header()[echo.HeaderContentLength]
	c.dropContentLength()
	err := c.ctx.JSONPretty(code, v, "")
	if committed || !resp.Committed {
		resp.Status = prev
	}
	if !resp.Committed && length != nil {
		resp.Header()[echo.HeaderContentLength] = length
	}
	if (committed || !resp.Committed) && !hadType {
		resp.Header().Del(echo.HeaderContentType)
	}
	return err
}

func (c *echoContext) Text(code int, s string) error {
	// The lowercase charset used by the other adapters; echo's String writes
	// "charset=UTF-8".
	bl := c.commitsBodyless(code)
	c.setContentType("text/plain; charset=utf-8")
	c.dropContentLength()
	c.commit(code)
	if bl {
		return nil
	}
	_, err := io.WriteString(c.ctx.Response(), s)
	return err
}

func (c *echoContext) NoContent(code int) error {
	c.commit(code)
	return nil
}

func (c *echoContext) Bytes(code int, b []byte, contentType string) error {
	if !c.ctx.Response().Committed {
		if contentType == "" {
			contentType = http.DetectContentType(b)
		}
		// Not echo's Blob, which only labels a response nothing labelled yet.
		c.setContentType(contentType)
		c.dropContentLength()
	}
	return c.writeBody(code, b)
}

func (c *echoContext) DataFromReader(code int, contentType string, r io.Reader, size int64) error {
	if rc, ok := r.(io.Closer); ok {
		defer func() {
			_ = rc.Close()
		}()
	}
	bl := c.commitsBodyless(code)
	if contentType != "" {
		c.setContentType(contentType)
	}
	if bl {
		c.commit(code)
		return nil
	}
	if r != nil && size >= 0 {
		c.SetHeader(echo.HeaderContentLength, strconv.FormatInt(size, 10))
	}
	// Not echo's Stream, which labels an unlabelled response with whatever
	// type it is given; an empty contentType leaves the header as it stands.
	c.commit(code)
	if r == nil {
		return nil
	}
	_, err := io.Copy(c.ctx.Response(), r)
	return err
}

func (c *echoContext) File(path string) error {
	return httpx.ServeFile(c.ctx.Response(), c.ctx.Request(), path)
}

// setContentType labels the response, unless it is already committed: its
// headers went out with the commit, and ResponseHeaderValues must not report a
// type the client never received.
func (c *echoContext) setContentType(v string) {
	c.SetHeader(echo.HeaderContentType, v)
}

// commit sends the header with code unless the response is already committed,
// where echo's WriteHeader would log a warning for a write net/http ignores.
// Informational 1xx statuses (other than 101 Switching Protocols) are forwarded
// straight to the underlying writer so Committed and Status stay untouched.
func (c *echoContext) commit(code int) {
	resp := c.ctx.Response()
	if resp.Committed {
		return
	}
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		if resp.Writer != nil {
			resp.Writer.WriteHeader(code)
		}
		return
	}
	resp.WriteHeader(code)
}

// writeBody commits the response with code and appends b; a status that
// carries no body drops b.
func (c *echoContext) writeBody(code int, b []byte) error {
	bl := c.commitsBodyless(code)
	c.commit(code)
	if bl {
		return nil
	}
	_, err := c.ctx.Response().Write(b)
	return err
}

// bodyless reports a status net/http sends without a body; writing one
// returns http.ErrBodyNotAllowed.
func bodyless(code int) bool {
	return code >= 100 && code < 200 || code == http.StatusNoContent || code == http.StatusNotModified
}

func (c *echoContext) Redirect(code int, location string) error {
	if !httpx.ValidRedirectCode(code) {
		return httpx.NewInternalServerError(fmt.Sprintf("cannot redirect with status code %d", code))
	}
	if c.ctx.Response().Committed {
		// echo's Redirect would set Location on a header that already went out.
		return nil
	}
	return c.ctx.Redirect(code, location)
}

func (c *echoContext) SetHeader(key, value string) {
	if c.ctx.Response().Committed {
		return
	}
	c.ctx.Response().Header().Set(key, value)
}

func (c *echoContext) AddHeader(key, value string) {
	if c.ctx.Response().Committed {
		return
	}
	c.ctx.Response().Header().Add(key, value)
}

func (c *echoContext) ResponseHeaderValues(key string) []string {
	return slices.Clone(c.ctx.Response().Header().Values(key))
}

func (c *echoContext) SetCookie(cookie *http.Cookie) {
	if cookie != nil && !c.ctx.Response().Committed {
		c.ctx.SetCookie(cookie)
	}
}

// StateStore (httpx.StateStore)

func (c *echoContext) Set(key string, val any) {
	c.ctx.Set(key, val)
}

func (c *echoContext) Get(key string) (any, bool) {
	val := c.ctx.Get(key)
	if val == nil {
		return nil, false
	}
	return val, true
}

// Context (context.Context accessor)

func (c *echoContext) Context() context.Context {
	return c.ctx.Request().Context()
}

func (c *echoContext) SetContext(ctx context.Context) {
	if ctx != nil {
		c.ctx.SetRequest(c.ctx.Request().WithContext(ctx))
	}
}

func (c *echoContext) StatusCode() int {
	resp := c.ctx.Response()
	if resp.Status == 0 && !resp.Committed {
		return http.StatusOK
	}
	return resp.Status
}

// Committed reports whether the response header has been written. echo sets
// Response.Committed in WriteHeader and consults it exactly where net/http
// does, so this is the same bit echo itself uses.
func (c *echoContext) Committed() bool {
	return c.ctx.Response().Committed
}

func (c *echoContext) NativeContext() any {
	return c.ctx
}

// Flush implements httpx.Flusher: the first flush commits status and headers.
func (c *echoContext) Flush() error {
	resp := c.ctx.Response()
	if !resp.Committed {
		status := resp.Status
		if status == 0 {
			status = http.StatusOK
		}
		resp.WriteHeader(status)
	}
	// Go under echo.Response.Flush(), which panics when unsupported. The
	// httpx.Flusher contract makes an unsupported flush a no-op, so the
	// controller's ErrNotSupported is dropped here as it is in echoFlushWriter;
	// any other error is a real failure and is returned.
	if err := http.NewResponseController(resp.Writer).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

// Stream implements httpx.Streamer: status and headers are flushed to the
// client before fn runs, and each write inside fn is flushed immediately.
func (c *echoContext) Stream(code int, contentType string, fn func(w io.Writer) error) error {
	bl := c.commitsBodyless(code)
	if contentType != "" {
		c.setContentType(contentType)
	}
	c.commit(code)
	if err := c.Flush(); err != nil {
		return err
	}
	if fn == nil {
		return nil
	}
	resp := c.ctx.Response()
	rc := http.NewResponseController(resp.Writer)
	if bl {
		return fn(echoDiscardFlushWriter{rc: rc})
	}
	return fn(echoFlushWriter{resp: resp, rc: rc})
}

type echoFlushWriter struct {
	resp *echo.Response
	rc   *http.ResponseController
}

func (fw echoFlushWriter) Write(p []byte) (int, error) {
	n, err := fw.resp.Write(p)
	if err != nil {
		return n, err
	}
	if err := fw.rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return n, err
	}
	return n, nil
}

type echoDiscardFlushWriter struct {
	rc *http.ResponseController
}

func (fw echoDiscardFlushWriter) Write(p []byte) (int, error) {
	if err := fw.rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err
	}
	return len(p), nil
}
