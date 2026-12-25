package fiberx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/go-sphere/httpx"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/binder"
	"github.com/valyala/fasthttp"
)

var (
	_ httpx.Context              = fiberContext[*fiber.DefaultCtx]{}
	_ httpx.Context              = fiberContext[fiber.Ctx]{}
	_ httpx.ResponseHeaderEditor = fiberContext[*fiber.DefaultCtx]{}
	_ httpx.ResponseHeaderEditor = fiberContext[fiber.Ctx]{}
	_ httpx.BodyLimiter          = fiberContext[*fiber.DefaultCtx]{}
	_ httpx.BodyLimiter          = fiberContext[fiber.Ctx]{}
)

// The default context is a pointer, so this value fits directly into an
// interface without a heap-allocated wrapper. Custom Fiber contexts retain
// their concrete behavior through the interface-backed fallback.
type fiberContext[T fiber.Ctx] struct {
	ctx T
}

func newFiberContext(ctx fiber.Ctx) httpx.Context {
	if native, ok := ctx.(*fiber.DefaultCtx); ok {
		return fiberContext[*fiber.DefaultCtx]{ctx: native}
	}
	return fiberContext[fiber.Ctx]{ctx: ctx}
}

// FromFiber wraps a fiber.Ctx as httpx.Context. Use it from a fiber
// ErrorHandler or native middleware to write through httpx helpers.
//
// It takes the fiber.Ctx interface and returns httpx.Context rather than
// exposing the generic fiberContext[T]. The type parameter exists only to let
// the common *fiber.DefaultCtx case fit in an interface without a heap wrapper;
// the two instantiations that exist are the two this package checks against
// httpx.Context, and a generic FromFiber[T fiber.Ctx] would let callers
// instantiate a third, unverified one.
//
// On a request this adapter did not route it cannot resolve the adapter's
// named-wildcard normalization, since the mapping is recorded on the request by
// the route the adapter registered: for a route registered natively as /files/*,
// FullPath reports "/files/*", Param("filepath") and BindURI's uri:"filepath"
// are empty, and Params carries the value under "*". Param("*") reaches the
// value on any route. A route this adapter registered keeps resolving normally,
// from whatever layer FromFiber is called.
func FromFiber(ctx fiber.Ctx) httpx.Context {
	return newFiberContext(ctx)
}

// Request (httpx.Request)

func (c fiberContext[T]) Method() string {
	return c.ctx.Method()
}

func (c fiberContext[T]) Path() string {
	// fiber's Path() keeps percent-encoding; fasthttp's URI().Path() returns
	// the decoded path, matching the other adapters. string() copies out of
	// the pooled buffer.
	return string(c.ctx.Request().URI().Path())
}

// unmatchedRouteKey names the Locals slot marking a request whose path no
// route matched. Fiber reports the engine's fallback middleware — registered
// with Use, so it lives at "/" — as the matched route, and FullPath would
// otherwise hand a layer that "/" for a 404, which a selector keyed on the
// pattern (authorization, rate limiting) would read as a route.
type unmatchedRouteKey struct{}

func markUnmatchedRoute(native fiber.Ctx) { native.Locals(unmatchedRouteKey{}, true) }

func unmatchedRoute(native fiber.Ctx) bool {
	unmatched, _ := native.Locals(unmatchedRouteKey{}).(bool)
	return unmatched
}

// FullPath reports the route pattern as it was registered. When the pattern
// carried a named wildcard, FixWildcardPathIfNeed rewrote it to fiber's
// anonymous form ("/files/*filepath" -> "/files/*") because fiber has no named
// wildcards — that rewrite is this adapter's business and must not surface
// here, or a caller matching on FullPath (downstream auth and rate limiting do)
// would see a different pattern than it registered. The trailing-byte check
// keeps a route without a wildcard from paying the map lookup.
//
// A path no route matched reports no pattern at all, like the other adapters;
// see unmatchedRouteKey.
func (c fiberContext[T]) FullPath() string {
	if unmatchedRoute(c.ctx) {
		return ""
	}
	pattern := c.ctx.FullPath()
	if lastCharIs('*', pattern) {
		if route := wildcardRouteOf(c.ctx); route != nil {
			return route.pattern
		}
	}
	return pattern
}

func (c fiberContext[T]) ClientIP() string {
	// With trusted proxies fiber returns a view of the pooled request header,
	// which the next request on the connection overwrites.
	return strings.Clone(c.ctx.IP())
}

func (c fiberContext[T]) Param(key string) string {
	v := c.paramValue(c.ctx.Params(key))
	if v == "" && key != "*" {
		// Named wildcard rewritten to "*" at registration time.
		if c.wildcardParamName() == key {
			return c.paramValue(c.ctx.Params("*"))
		}
	}
	return v
}

// wildcardParamName reports the name the matched route's wildcard was
// registered with, or "" when the route has no named wildcard. fiber only knows
// the parameter as "*" (spelled "*1" in Route().Params); every reading of the
// parameter set (Param, Params, BindURI) resolves it back through here so none
// of them can disagree.
func (c fiberContext[T]) wildcardParamName() string {
	if route := wildcardRouteOf(c.ctx); route != nil {
		return route.param
	}
	return ""
}

// paramValue makes a route parameter read the same as on gin, echo and hertz.
//
// The value is cloned because fiber (with the default Immutable=false) returns
// strings aliased to pooled fasthttp buffers. It is also decoded when the app
// runs with fiber's default UnescapePath=false: fiber then matches the raw
// path, so the parameter would arrive as "a%20b" where the other adapters hand
// back "a b". An engine built by this adapter sets UnescapePath, but one passed
// through WithEngine keeps its own config and cannot be changed afterwards.
//
// A value with no '%' cannot need decoding, so an ordinary request pays
// nothing beyond the byte scan.
func (c fiberContext[T]) paramValue(v string) string {
	v = strings.Clone(v)
	if !strings.ContainsRune(v, '%') || settingsOf(c.ctx).unescapePath {
		return v
	}
	decoded, err := url.PathUnescape(v)
	if err != nil {
		// A malformed escape is not an escape; hand back what was matched.
		return v
	}
	return decoded
}

// decodesParams reports whether route parameters of *this* request still carry
// percent-escapes the other adapters would have decoded.
func (c fiberContext[T]) decodesParams() bool {
	if !bytes.ContainsRune(c.ctx.Request().URI().PathOriginal(), '%') {
		return false
	}
	return !settingsOf(c.ctx).unescapePath
}

func (c fiberContext[T]) Params() map[string]string {
	route := c.ctx.Route()
	if route == nil || len(route.Params) == 0 {
		return nil
	}
	origName := c.wildcardParamName()
	params := make(map[string]string, len(route.Params))
	for _, name := range route.Params {
		value := c.paramValue(c.ctx.Params(name))
		// Fiber aliases "*" to "*1" internally; expose the canonical "*" key.
		key := name
		switch key {
		case "*1":
			key = "*"
		case "+1":
			key = "+"
		}
		if key == "*" && origName != "" {
			// "*" is this adapter's normalization artifact: the route was
			// registered as /*name, so Params must read the same as on an
			// adapter with native named wildcards. An anonymous /* route has
			// no recorded name and keeps its "*" key.
			params[origName] = value
			continue
		}
		params[key] = value
	}
	return params
}

func (c fiberContext[T]) Query(key string) string {
	return strings.Clone(c.ctx.Query(key))
}

func (c fiberContext[T]) Queries() map[string][]string {
	args := c.ctx.Request().URI().QueryArgs()
	if args.Len() == 0 {
		return nil
	}
	out := make(map[string][]string, args.Len())
	for keyBytes, valueBytes := range args.All() {
		key := string(keyBytes)
		out[key] = append(out[key], string(valueBytes))
	}
	return out
}

func (c fiberContext[T]) RawQuery() string {
	return string(c.ctx.Request().URI().QueryString())
}

func (c fiberContext[T]) Header(key string) string {
	// Host travels outside the header map on net/http, so the other four
	// adapters report it as unset. Headers() already skips it for that reason;
	// fasthttp keeps it in the header set, so Header has to skip it too instead
	// of being the one adapter where Header("Host") answers. Path(), Method()
	// and the request URI are how the host is meant to be reached.
	if strings.EqualFold(key, fiber.HeaderHost) {
		return ""
	}
	return strings.Clone(c.ctx.Get(key))
}

func (c fiberContext[T]) Headers() map[string][]string {
	header := &c.ctx.Request().Header
	var out map[string][]string
	for k, v := range header.All() {
		// The bytes alias pooled fasthttp buffers; string() copies them.
		// CanonicalMIMEHeaderKey returns already canonical input as is.
		key := textproto.CanonicalMIMEHeaderKey(string(k))
		if key == "Host" {
			continue
		}
		if out == nil {
			out = make(map[string][]string, header.Len())
		}
		out[key] = append(out[key], string(v))
	}
	return out
}

func (c fiberContext[T]) Cookie(name string) (string, error) {
	value := c.ctx.Request().Header.Cookie(name)
	if value == nil {
		return "", http.ErrNoCookie
	}
	return string(value), nil
}

func (c fiberContext[T]) Cookies() map[string]string {
	var out map[string]string
	for k, v := range c.ctx.Request().Header.Cookies() {
		if out == nil {
			out = make(map[string]string)
		}
		out[string(k)] = string(v)
	}
	return out
}

func (c fiberContext[T]) FormValue(key string) string {
	return strings.Clone(c.ctx.FormValue(key))
}

func (c fiberContext[T]) MultipartForm() (*multipart.Form, error) {
	form, err := c.ctx.MultipartForm()
	return form, httpx.WrapBindError(err)
}

func (c fiberContext[T]) FormFile(name string) (*multipart.FileHeader, error) {
	header, err := c.ctx.FormFile(name)
	return header, httpx.WrapBindError(err)
}

func (c fiberContext[T]) BodyRaw() ([]byte, error) {
	// Copy out of fasthttp's pooled buffer so the bytes stay valid after the
	// request completes.
	return bytes.Clone(c.ctx.BodyRaw()), nil
}

// BodyReader, BodyRaw and BindJSON read the body as received. fiber's Body
// would decode it by Content-Encoding (no other adapter decompresses) and, for
// an encoding it does not know, write a 415 into the response.
func (c fiberContext[T]) BodyReader() io.ReadCloser {
	if stream := c.ctx.Request().BodyStream(); stream != nil {
		return httpx.NewReadCloser(stream, c.ctx.Request().CloseBodyStream)
	}
	body := c.ctx.BodyRaw()
	if len(body) == 0 {
		return http.NoBody
	}
	return httpx.NewReadCloser(bytes.NewReader(body), nil)
}

// LimitBody implements httpx.BodyLimiter.
func (c fiberContext[T]) LimitBody(n int64) error {
	return checkBodySize(c.ctx, n)
}

// Binder (httpx.Binder)

func checkBindTarget(dst any) error {
	v := reflect.ValueOf(dst)
	if !v.IsValid() || v.Kind() != reflect.Pointer || v.IsNil() {
		return errors.New("fiberx: bind target must be a non-nil pointer")
	}
	return nil
}

// cloneBoundStrings detaches map keys and values from pooled fasthttp buffers
// when Fiber's binder fills a string map directly.
func cloneBoundStrings(dst any) {
	switch m := dst.(type) {
	case *map[string]string:
		if m == nil || *m == nil {
			return
		}
		cloned := make(map[string]string, len(*m))
		for k, v := range *m {
			cloned[strings.Clone(k)] = strings.Clone(v)
		}
		*m = cloned
	case *map[string][]string:
		if m == nil || *m == nil {
			return
		}
		cloned := make(map[string][]string, len(*m))
		for k, vals := range *m {
			cp := make([]string, len(vals))
			for i, v := range vals {
				cp[i] = strings.Clone(v)
			}
			cloned[strings.Clone(k)] = cp
		}
		*m = cloned
	}
}

// BindJSON decodes the raw body (see BodyReader) with the app's JSONDecoder.
func (c fiberContext[T]) BindJSON(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	body := c.ctx.BodyRaw()
	if len(body) == 0 {
		return httpx.WrapBindError(io.EOF)
	}
	return httpx.WrapBindError(settingsOf(c.ctx).jsonDecoder(body, dst))
}

// withBind runs fn with validation disabled and restores SkipValidation(false)
// afterwards so pooled DefaultCtx instances keep validation for native users.
func (c fiberContext[T]) withBind(fn func(*fiber.Bind) error) error {
	b := c.ctx.Bind().SkipValidation(true)
	defer b.SkipValidation(false)
	return fn(b)
}

func (c fiberContext[T]) BindQuery(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	plan := structBindPlan(dst, "query")
	if plan != nil && !plan.hasExplicit {
		return nil
	}
	if plan != nil && plan.hasUntagged {
		saved := plan.snapshot(dst)
		var req fasthttp.Request
		filterFasthttpQueryArgs(c.ctx.Request().URI().QueryArgs(), plan, req.URI().QueryArgs())
		if err := (&binder.QueryBinding{}).Bind(&req, dst); err != nil {
			return httpx.WrapBindError(err)
		}
		restoreUntagged(dst, saved)
		return nil
	}
	if err := c.withBind(func(b *fiber.Bind) error { return b.Query(dst) }); err != nil {
		return httpx.WrapBindError(err)
	}
	cloneBoundStrings(dst)
	return nil
}

func (c fiberContext[T]) BindForm(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	plan := structBindPlan(dst, "form")
	if plan != nil && !plan.hasExplicit {
		return nil
	}
	if plan != nil && plan.hasUntagged {
		saved := plan.snapshot(dst)
		if isMultipartContentType(c.ctx.Request().Header.ContentType()) {
			mf, err := c.ctx.MultipartForm()
			if err != nil {
				return httpx.WrapBindError(err)
			}
			origVal, origFile := mf.Value, mf.File
			mf.Value = plan.filterValues(origVal)
			mf.File = plan.filterFiles(origFile)
			bindErr := c.withBind(func(b *fiber.Bind) error { return b.Form(dst) })
			mf.Value, mf.File = origVal, origFile
			if bindErr != nil {
				return httpx.WrapBindError(bindErr)
			}
			restoreUntagged(dst, saved)
			return nil
		}
		var req fasthttp.Request
		req.Header.SetContentType("application/x-www-form-urlencoded")
		filterFasthttpQueryArgs(c.ctx.Request().PostArgs(), plan, req.PostArgs())
		if err := (&binder.FormBinding{}).Bind(&req, dst); err != nil {
			return httpx.WrapBindError(err)
		}
		restoreUntagged(dst, saved)
		return nil
	}
	if err := c.withBind(func(b *fiber.Bind) error { return b.Form(dst) }); err != nil {
		return httpx.WrapBindError(err)
	}
	cloneBoundStrings(dst)
	return nil
}

func (c fiberContext[T]) BindURI(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	return httpx.WrapBindError(c.bindURI(dst))
}

// bindURI runs fiber's own URI binder, but over this adapter's view of the
// parameter set rather than fiber's. Two things differ from fiber's own
// Bind().URI, and both would otherwise make BindURI contradict Param:
//
//   - a named wildcard reaches fiber as "*" ("*1" in Route().Params), so a field
//     tagged uri:"filepath" on a /files/*filepath route would match nothing and
//     bind "" — silently, since an absent parameter is not an error;
//   - values arrive percent-encoded when the app left UnescapePath off, so a
//     generated handler would bind "a%20b" where the other adapters bind "a b".
//
// Same binder, same tags, same conversion rules; only the names and the source
// of the strings differ. A route with neither problem keeps fiber's own path.
func (c fiberContext[T]) bindURI(dst any) error {
	route := c.ctx.Route()
	if route == nil || len(route.Params) == 0 {
		return nil
	}
	plan := structBindPlan(dst, "uri")
	if plan != nil && !plan.hasExplicit {
		return nil
	}
	wildcard := c.wildcardParamName()
	if wildcard == "" && !c.decodesParams() && (plan == nil || !plan.hasUntagged) {
		return c.withBind(func(b *fiber.Bind) error { return b.URI(dst) })
	}
	var saved []savedField
	if plan != nil && plan.hasUntagged {
		saved = plan.snapshot(dst)
	}
	names := make([]string, 0, len(route.Params))
	for _, rawName := range route.Params {
		name := rawName
		if wildcard != "" && (name == "*" || name == "*1") {
			name = wildcard
		}
		if plan != nil && plan.hasUntagged && !plan.allows(name) {
			continue
		}
		names = append(names, name)
	}
	// URIBinding is stateless, so it needs neither fiber's pool nor a reset.
	err := (&binder.URIBinding{}).Bind(names, func(key string, defaultValue ...string) string {
		if wildcard != "" && key == wildcard {
			key = "*"
		}
		if v := c.paramValue(c.ctx.Params(key)); v != "" {
			return v
		}
		if len(defaultValue) > 0 {
			return defaultValue[0]
		}
		return ""
	}, dst)
	if err == nil && len(saved) > 0 {
		restoreUntagged(dst, saved)
	}
	return err
}

func (c fiberContext[T]) BindHeader(dst any) error {
	if err := checkBindTarget(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	plan := structBindPlan(dst, "header")
	if plan != nil && !plan.hasExplicit {
		return nil
	}
	if plan != nil && plan.hasUntagged {
		saved := plan.snapshot(dst)
		var req fasthttp.Request
		for k, v := range c.ctx.Request().Header.All() {
			key := string(k)
			if strings.EqualFold(key, fiber.HeaderHost) {
				continue
			}
			if plan.allows(key) {
				req.Header.AddBytesKV(k, v)
			}
		}
		if err := (&binder.HeaderBinding{}).Bind(&req, dst); err != nil {
			return httpx.WrapBindError(err)
		}
		restoreUntagged(dst, saved)
		return nil
	}
	if err := c.bindHeader(dst); err != nil {
		return httpx.WrapBindError(err)
	}
	cloneBoundStrings(dst)
	return nil
}

// bindHeader runs fiber's own header binder, but over this adapter's view of
// the request headers rather than fasthttp's — the same relationship bindURI
// has to fiber's URI binder, and for the same reason: the two readings of one
// header must not disagree.
//
// Host travels outside the header map on net/http, so the other four adapters
// have no Host header to bind at all, and Header/Headers here already skip it
// (see Header). fasthttp keeps it in the header set, so fiber's binder would
// fill a field tagged header:"Host", leaving BindHeader answering where Header
// on the same context does not.
//
// fasthttp yields Host from the header iteration only while it is non-empty, so
// emptying it for the duration of the bind is what takes it out of the binder's
// input. It is restored before anything else can read it, panic included, and
// only this goroutine is serving the request. Same binder, same tags, same
// conversion rules; only the header set differs. A request that carries no Host
// takes fiber's own path untouched.
func (c fiberContext[T]) bindHeader(dst any) error {
	header := &c.ctx.Request().Header
	host := header.Host()
	if len(host) == 0 {
		return c.withBind(func(b *fiber.Bind) error { return b.Header(dst) })
	}
	// The returned slice aliases the buffer that emptying the host reuses.
	saved := bytes.Clone(host)
	header.SetHostBytes(nil)
	defer header.SetHostBytes(saved)
	return c.withBind(func(b *fiber.Bind) error { return b.Header(dst) })
}

// Responder (httpx.Responder)

// writeBody runs one response-writing call under the post-commit rules
// httpx.Responder documents; see writeResponse.
func (c fiberContext[T]) writeBody(write func() error) error {
	return writeResponse(c.ctx, write)
}

// writeResponse runs one response-writing call under the post-commit rules
// httpx.Responder documents, and is the single place this adapter applies them:
// the Responder methods and a mounted net/http handler (stdLeaf) both write
// through it.
//
// gin, echo and stdx inherit those rules from the http.ResponseWriter they
// write through: once the header is out, WriteHeader is ignored, Header()
// changes are dropped and Write appends. fiber offers no writer to intercept —
// status, headers and body sit in a fasthttp.Response that is serialized only
// after the handler returns — so all three stay freely rewritable past the
// point at which a client has conceptually received them, and fiber's writers
// replace the body rather than extend it. The buffer is the only seam there
// is, which is why the rules live here rather than in each Responder method.
//
// Before the first write there is nothing to protect and the call runs
// untouched. Afterwards the header block is snapshotted and the body emptied,
// so that what the call produces can be told apart from what was already
// there; the snapshot then goes back over whatever the call set, and the two
// bodies are concatenated. Body materializes a body stream the call may have
// installed, so DataFromReader appends like any other write, and fasthttp
// recomputes Content-Length from the body as it serializes, so the restored
// one cannot go stale.
func writeResponse(native fiber.Ctx, write func() error) error {
	if !responseDecided(native) {
		err := write()
		if err == nil {
			markResponseCommitted(native)
		}
		return err
	}
	resp := native.Response()
	if resp.IsBodyStream() {
		// The body has been handed to fasthttp as a stream: there is no buffer
		// left to append to, and nothing still mutable to freeze.
		return nil
	}
	var header fasthttp.ResponseHeader
	resp.Header.CopyTo(&header)
	sent := bytes.Clone(resp.Body())
	resp.ResetBody()
	err := write()
	body := append(sent, resp.Body()...)
	header.CopyTo(&resp.Header)
	resp.SetBody(body)
	return err
}

func (c fiberContext[T]) Status(code int) {
	if !c.Committed() {
		c.ctx.Status(code)
	}
}

func bodyless(code int) bool {
	return code >= 100 && code < 200 || code == http.StatusNoContent || code == http.StatusNotModified
}

func commitsBodyless(native fiber.Ctx, code int) bool {
	if responseDecided(native) {
		return bodyless(native.Response().StatusCode())
	}
	return bodyless(code)
}

func (c fiberContext[T]) JSON(code int, v any) error {
	if commitsBodyless(c.ctx, code) {
		if _, err := settingsOf(c.ctx).jsonEncoder(v); err != nil {
			return err
		}
		return c.writeBody(func() error {
			if len(explicitContentType(c.ctx)) == 0 {
				c.ctx.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSONCharsetUTF8)
			}
			c.ctx.Status(code)
			c.ctx.Response().ResetBody()
			return nil
		})
	}
	return c.writeBody(func() error {
		// fiber's JSON replaces the Content-Type unless handed one; a preset
		// one is copied out because it aliases the buffer JSON writes into.
		var ctype []string
		if preset := explicitContentType(c.ctx); len(preset) > 0 {
			ctype = []string{string(preset)}
		}
		// An encode error must leave the response as it was, status included.
		prev := c.ctx.Response().StatusCode()
		if err := c.ctx.Status(code).JSON(v, ctype...); err != nil {
			c.ctx.Status(prev)
			return err
		}
		return nil
	})
}

func (c fiberContext[T]) Text(code int, s string) error {
	bl := commitsBodyless(c.ctx, code)
	return c.writeBody(func() error {
		c.ctx.Set(fiber.HeaderContentType, fiber.MIMETextPlainCharsetUTF8)
		c.ctx.Status(code)
		if bl {
			c.ctx.Response().ResetBody()
			return nil
		}
		return c.ctx.SendString(s)
	})
}

func (c fiberContext[T]) NoContent(code int) error {
	return c.writeBody(func() error {
		c.ctx.Status(code)
		c.ctx.Response().ResetBody()
		return nil
	})
}

func (c fiberContext[T]) Bytes(code int, b []byte, contentType string) error {
	if contentType == "" && !c.Committed() {
		contentType = http.DetectContentType(b)
	}
	bl := commitsBodyless(c.ctx, code)
	return c.writeBody(func() error {
		if !c.Committed() {
			c.ctx.Set(fiber.HeaderContentType, contentType)
			c.ctx.Status(code)
		}
		if bl {
			c.ctx.Response().ResetBody()
			return nil
		}
		// SetBody copies: fiber's Send keeps b and serializes it after the
		// handler returns, by which time the caller may have reused it.
		c.ctx.Response().SetBody(b)
		return nil
	})
}

func (c fiberContext[T]) DataFromReader(code int, contentType string, r io.Reader, size int64) error {
	bl := commitsBodyless(c.ctx, code)
	if bl {
		if rc, ok := r.(io.Closer); ok {
			defer func() { _ = rc.Close() }()
		}
		return c.writeBody(func() error {
			if contentType != "" {
				c.ctx.Set(fiber.HeaderContentType, contentType)
			}
			c.ctx.Status(code)
			c.ctx.Response().ResetBody()
			return nil
		})
	}
	return c.writeBody(func() error {
		if contentType != "" {
			c.ctx.Set(fiber.HeaderContentType, contentType)
		}
		if r == nil {
			c.ctx.Status(code)
			c.ctx.Response().ResetBody()
			return nil
		}
		return c.ctx.Status(code).SendStream(r, streamSize(size))
	})
}

// streamSize narrows the contract's int64 size to the int that fiber's
// SendStream takes. A length that does not fit in int (only reachable on a
// 32-bit build) degrades to -1 — unknown size, chunked transfer — because the
// alternative, a truncating conversion, would advertise a Content-Length that
// does not match the body and corrupt the response. The body itself is still
// streamed in full either way.
func streamSize(size int64) int {
	if size < 0 || int64(int(size)) != size {
		return -1
	}
	return int(size)
}

func (c fiberContext[T]) File(path string) error {
	if err := httpx.CheckServeFile(path); err != nil {
		return err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return httpx.InternalServerError(err)
	}
	return c.writeBody(func() error {
		header := &c.ctx.Request().Header
		if enc := header.Peek(fiber.HeaderAcceptEncoding); len(enc) > 0 {
			saved := string(enc)
			defer header.Set(fiber.HeaderAcceptEncoding, saved)
		}
		var prevStatus int
		if !c.Committed() {
			prevStatus = c.ctx.Response().StatusCode()
			c.ctx.Status(fiber.StatusOK)
		}
		// fiber serves the file through a request URI set to its path, so the
		// path is escaped for a name holding '#', '?' or '%' to survive.
		err := c.ctx.SendFile(escapeFilePath(abs), fiber.SendFile{
			ByteRange:     true,
			CacheDuration: -1,
		})
		if err != nil && !c.Committed() && prevStatus != 0 {
			c.ctx.Status(prevStatus)
		}
		return err
	})
}

// escapeFilePath percent-escapes each segment of an absolute file path for use
// as a request URI.
func escapeFilePath(path string) string {
	slash := filepath.ToSlash(path)
	if isUnescapedPathASCII(slash) {
		return slash
	}
	segments := strings.Split(slash, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return strings.Join(segments, "/")
}

func isUnescapedPathASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		isAlphaNum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !isAlphaNum && b != '/' && b != '-' && b != '.' && b != '_' && b != '~' {
			return false
		}
	}
	return true
}

func (c fiberContext[T]) Redirect(code int, location string) error {
	if !httpx.ValidRedirectCode(code) {
		return httpx.NewInternalServerError(fmt.Sprintf("cannot redirect with status code %d", code))
	}
	return c.writeBody(func() error {
		return c.ctx.Redirect().Status(code).To(location)
	})
}

func (c fiberContext[T]) SetHeader(key, value string) {
	if c.Committed() {
		return
	}
	if strings.EqualFold(key, fiber.HeaderSetCookie) {
		c.ctx.Response().Header.DelAllCookies()
	}
	c.ctx.Set(key, value)
}

func (c fiberContext[T]) AddHeader(key, value string) {
	if c.Committed() {
		return
	}
	c.ctx.Response().Header.Add(key, value)
}

func (c fiberContext[T]) ResponseHeaderValues(key string) []string {
	if strings.EqualFold(key, fiber.HeaderSetCookie) {
		var cookies []string
		for _, v := range c.ctx.Response().Header.Cookies() {
			cookies = append(cookies, string(v))
		}
		return cookies
	}
	if strings.EqualFold(key, fiber.HeaderContentType) {
		if ct := explicitContentType(c.ctx); len(ct) > 0 {
			return []string{string(ct)}
		}
		return nil
	}
	var values []string
	for k, v := range c.ctx.Response().Header.All() {
		if strings.EqualFold(string(k), key) {
			values = append(values, string(v))
		}
	}
	return values
}

// explicitContentType returns the response's Content-Type, or nil when nothing
// set one. fasthttp reports text/plain for an unlabelled response unless the
// server disables that default (NewConfig does), and only an app passed
// through WithEngine keeps it; the server resets the response's flag from its
// config on every request, so it is known to be off and is restored as such.
// The slice aliases the response header.
func explicitContentType(native fiber.Ctx) []byte {
	header := &native.Response().Header
	if !settingsOf(native).defaultContentType {
		return header.ContentType()
	}
	header.SetNoDefaultContentType(true)
	ct := header.ContentType()
	header.SetNoDefaultContentType(false)
	return ct
}

func (c fiberContext[T]) SetCookie(cookie *http.Cookie) {
	if cookie == nil || c.Committed() {
		return
	}
	if s := cookie.String(); s != "" {
		c.ctx.Response().Header.Add(fiber.HeaderSetCookie, s)
	}
}

// StateStore (httpx.StateStore)

// Set and Get follow StateStore's request-local, externally synchronized
// contract. A package-level lock would serialize unrelated requests without
// protecting native Locals calls made outside this adapter.
func (c fiberContext[T]) Set(key string, val any) {
	c.ctx.Locals(key, val)
}

func (c fiberContext[T]) Get(key string) (any, bool) {
	val := c.ctx.Locals(key)
	if val == nil {
		return nil, false
	}
	return val, true
}

// Context (context.Context accessor)

func (c fiberContext[T]) Context() context.Context {
	return c.ctx.Context()
}

func (c fiberContext[T]) SetContext(ctx context.Context) {
	if ctx != nil {
		c.ctx.SetContext(ctx)
	}
}

func (c fiberContext[T]) StatusCode() int {
	return c.ctx.Response().StatusCode()
}

// Committed reports whether the response header has been written. fiber
// buffers the whole response, so there is no framework flag to read: the
// predicate is responseDecided, the same one the router consults before
// letting the error handler render over a response.
func (c fiberContext[T]) Committed() bool {
	return responseDecided(c.ctx)
}

func (c fiberContext[T]) NativeContext() any {
	return c.ctx
}

// Stream implements httpx.Streamer. Fiber's response model is buffered, so
// fn runs after the handler returns: Stream returns nil immediately and fn's
// error only terminates the stream. The status line and headers are flushed
// to the client before fn runs, and each write inside fn is flushed
// immediately.
//
// fn runs on a fasthttp goroutine outside the handler's recovery layers, so
// a panic in fn is recovered here and ends the stream instead of the process.
// fn must not use the httpx.Context: fiber may already have recycled it.
//
// On a committed response code and contentType are ignored and fn's bytes
// follow the body already written. A response that is already a stream cannot
// be appended to, so Stream on it is a no-op.
//
// fiberContext intentionally does not implement httpx.Flusher: fiber cannot
// flush mid-handler; probe with httpx.AsFlusher and fall back, or use Stream.
func (c fiberContext[T]) Stream(code int, contentType string, fn func(w io.Writer) error) error {
	if commitsBodyless(c.ctx, code) {
		if err := c.writeBody(func() error {
			if !c.Committed() {
				if contentType != "" {
					c.ctx.Set(fiber.HeaderContentType, contentType)
				}
				c.ctx.Status(code)
			}
			c.ctx.Response().ResetBody()
			return nil
		}); err != nil {
			return err
		}
		if fn != nil {
			return fn(io.Discard)
		}
		return nil
	}
	var sent []byte
	if c.Committed() {
		resp := c.ctx.Response()
		if resp.IsBodyStream() {
			return nil
		}
		// SendStreamWriter replaces the buffered body, so it is carried into
		// the stream ahead of fn's bytes.
		sent = bytes.Clone(resp.Body())
	} else {
		if contentType != "" {
			c.ctx.Set(fiber.HeaderContentType, contentType)
		}
		c.ctx.Status(code)
	}
	// Without it fasthttp holds the header back until the first chunk.
	c.ctx.Response().ImmediateHeaderFlush = true
	return c.ctx.SendStreamWriter(func(w *bufio.Writer) {
		defer func() { _ = recover() }()
		fw := bufioFlushWriter{w: w}
		if len(sent) > 0 {
			if _, err := fw.Write(sent); err != nil {
				return
			}
		}
		if fn != nil {
			_ = fn(fw)
		}
	})
}

type bufioFlushWriter struct {
	w *bufio.Writer
}

func (fw bufioFlushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if err != nil {
		return n, err
	}
	if err := fw.w.Flush(); err != nil {
		return n, err
	}
	return n, nil
}
