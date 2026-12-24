package echox

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sphere/httpx"
	"github.com/labstack/echo/v4"
)

var _ httpx.Engine = (*Engine)(nil)
var _ http.Handler = (*Engine)(nil)

// Config is the resolved configuration [New] builds an [Engine] from. Its
// fields are unexported; set them with [Option] values.
type Config struct {
	engine      *echo.Echo
	server      *http.Server
	errHandler  httpx.ErrorHandler
	ipExtractor echo.IPExtractor
	maxBodySize int64
}

// Option configures an [Engine] at construction. Options are applied in
// order, so a later option overrides an earlier one touching the same setting.
type Option func(*Config)

// NewConfig applies opts in order and fills the defaults: echo.New(), an
// http.Server listening on ":8080" (see [WithAddr] for its timeouts), and
// [DefaultErrorHandler] in Echo.HTTPErrorHandler unless [WithErrorHandler] was
// given or the supplied Echo already has a non-default handler. [New] calls it;
// most callers pass options to New directly.
func NewConfig(opts ...Option) *Config {
	conf := &Config{}
	for _, opt := range opts {
		opt(conf)
	}
	if conf.engine == nil {
		conf.engine = echo.New()
	}
	// Install the adapter default error handler unless something more specific
	// owns the slot. Comparing against echo's default handler makes
	// echox.New(WithEngine(echo.New())) behave the same as echox.New().
	//
	// Precedence for echo.Echo.HTTPErrorHandler, highest first:
	//
	//  1. WithErrorHandler — New installs it, replacing whatever is here, so
	//     httpx owns every error echo renders rather than only handler errors.
	//  2. a handler the caller set on their own echo.Echo before WithEngine.
	//  3. this adapter's DefaultErrorHandler.
	//
	// Both sites read this list: New owns the top entry, and this skips the slot
	// entirely when New will fill it.
	if conf.errHandler == nil && (conf.engine.HTTPErrorHandler == nil || isEchoDefaultErrorHandler(conf.engine)) {
		conf.engine.HTTPErrorHandler = DefaultErrorHandler
	}
	if conf.server == nil {
		conf.server = newServer(":8080")
	}
	return conf
}

func isEchoDefaultErrorHandler(e *echo.Echo) bool {
	if e.HTTPErrorHandler == nil {
		return false
	}
	return reflect.ValueOf(e.HTTPErrorHandler).Pointer() == reflect.ValueOf(e.DefaultHTTPErrorHandler).Pointer()
}

// DefaultErrorHandler renders errors with the standard httpx error body.
// It understands *echo.HTTPError (framework 404/405/... errors) so their
// status codes are preserved instead of being reported as 500.
//
// Across the repository DefaultErrorHandler is always this adapter's default
// handler in its native shape, which is why the five signatures differ and why
// it is not interchangeable across adapters. WithErrorHandler, which takes
// httpx.ErrorHandler everywhere, is the portable surface.
func DefaultErrorHandler(err error, c echo.Context) {
	if c.Response().Committed {
		return
	}
	status, body := httpx.RenderError(normalizeEchoError(err))
	// Through the adapter's own context so the JSON Content-Type carries the
	// charset the other four adapters write. No wildcard table: this is a
	// package-level function with no engine behind it, and rendering an error
	// body reads no route parameters.
	ctx := newEchoContext(c, nil)
	ctx.setContentType("application/json; charset=utf-8")
	_ = ctx.JSON(status, body)
}

func normalizeEchoError(err error) error {
	var he *echo.HTTPError
	if errors.As(err, &he) {
		return httpx.NewError(int32(he.Code), 0, "", err)
	}
	return err
}

// WithEngine uses engine instead of a new echo.New(). A custom
// HTTPErrorHandler already set on it keeps rendering errors unless
// [WithErrorHandler] is also given; echo's default handler is replaced by
// [DefaultErrorHandler]. [New] wraps the
// handler and adds one native middleware; setting HTTPErrorHandler after New
// returns replaces the adapter's, and engine-scope httpx middleware then no
// longer covers unmatched paths.
func WithEngine(engine *echo.Echo) Option {
	return func(conf *Config) {
		conf.engine = engine
	}
}

// WithServer supplies the http.Server to serve with. [New] installs the echo
// instance as its Handler, replacing any handler already set; the server's
// other fields (timeouts, Addr) are kept, and none of the defaults [WithAddr]
// describes are applied. Start serves plain HTTP on a listener it binds
// itself, so the server's TLS configuration is not used.
//
// Order matters with [WithAddr]: WithAddr after WithServer sets Addr on this
// server, while WithServer after WithAddr replaces the server WithAddr made.
func WithServer(server *http.Server) Option {
	return func(conf *Config) {
		conf.server = server
	}
}

// The timeouts of a server the adapter creates; see [WithAddr].
const (
	DefaultReadHeaderTimeout = 10 * time.Second
	DefaultIdleTimeout       = 120 * time.Second
)

func newServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		ReadHeaderTimeout: DefaultReadHeaderTimeout,
		IdleTimeout:       DefaultIdleTimeout,
	}
}

// WithAddr sets the listen address, creating the http.Server when none was
// supplied. It is the framework-neutral option present on every adapter. The
// default is ":8080"; an empty address listens on ":http".
//
// A server the adapter creates limits how long a client may take to send its
// request headers ([DefaultReadHeaderTimeout]) and how long an idle keep-alive
// connection stays open ([DefaultIdleTimeout]), so slow or idle clients cannot
// hold connections forever. It sets no read or write timeout for the whole
// request, which would cut uploads and streamed responses; supply a server
// with [WithServer] to choose other limits.
func WithAddr(addr string) Option {
	return func(conf *Config) {
		if conf.server == nil {
			conf.server = newServer(addr)
		} else {
			conf.server.Addr = addr
		}
	}
}

// WithErrorHandler installs a framework-neutral error handler. Errors
// returned by httpx handlers and middleware, and the 404 and 405 echo raises
// itself, are rendered through it with a real httpx.Context instead of echo's
// HTTPErrorHandler. A nil handler is ignored and keeps the one already
// configured.
func WithErrorHandler(errHandler httpx.ErrorHandler) Option {
	return func(conf *Config) {
		if errHandler != nil {
			conf.errHandler = errHandler
		}
	}
}

// WithMaxBodySize limits request bodies on every route registered through the
// adapter to n bytes; n <= 0, the default, means no limit. A request declaring
// a larger Content-Length is refused with a *http.MaxBytesError before the
// route's httpx middleware runs, which the configured error handler renders as
// 413. A body of unknown length is cut at n bytes: the read that passes the
// limit fails with a *http.MaxBytesError, which Bind* report as 413 and a
// handler returning it is rendered as 413. Native routes and native middleware
// are not covered.
func WithMaxBodySize(n int64) Option {
	return func(conf *Config) {
		conf.maxBodySize = n
	}
}

// WithTrustedProxies sets the uniform trusted-proxy policy for ClientIP:
// X-Forwarded-For is honored only when the direct peer is inside the given
// IPs/CIDRs, and an empty list ignores forwarding headers entirely (which is
// also Echo v4.16.5+'s default when IPExtractor is nil). Echo never reads
// X-Real-IP; a bracketed IPv6 entry is normalized, and a blank entry falls back
// to the peer. Invalid entries panic at construction time.
func WithTrustedProxies(proxies ...string) Option {
	return func(conf *Config) {
		cidrs, err := httpx.ParseCIDRs(proxies)
		if err != nil {
			panic(err)
		}
		if len(cidrs) == 0 {
			conf.ipExtractor = echo.ExtractIPDirect()
			return
		}
		options := []echo.TrustOption{
			// Trust exactly the configured list, not echo's implicit
			// loopback/link-local/private defaults.
			echo.TrustLoopback(false),
			echo.TrustLinkLocal(false),
			echo.TrustPrivateNet(false),
		}
		for _, cidr := range cidrs {
			options = append(options, echo.TrustIPRange(cidr))
		}
		conf.ipExtractor = echo.ExtractIPFromXFFHeader(options...)
	}
}

// Engine is the echo-backed httpx.Engine returned by [New]. It also
// implements httpx.TestRequester through [Engine.Do]. Its zero value is not
// usable. Register routes and middleware before serving. An Engine is
// single-use: once stopped, Start returns httpx.ErrEngineClosed.
type Engine struct {
	engine     *echo.Echo
	server     *http.Server
	errHandler httpx.ErrorHandler
	// routeErrHandler renders an error a route returned, inside the route; see
	// Router.toEchoHandler. It is never nil.
	routeErrHandler httpx.ErrorHandler
	// nativeErrHandler is whatever occupied echo's HTTPErrorHandler slot after
	// NewConfig applied the precedence rules, kept so installErrorHandler can
	// wrap rather than replace it.
	nativeErrHandler echo.HTTPErrorHandler
	// chain is the engine scope, referenced by every group created from this
	// engine; see Router.Use. notFound and notAllowed carry it into the
	// unmatched-path answers, which is the one place a group's chain must not
	// reach.
	chain      *httpx.MiddlewareChain
	notFound   *httpx.MiddlewareFallback
	notAllowed *httpx.MiddlewareFallback
	// wildcards is this engine's named-wildcard table; every Router it makes
	// shares it, and no other engine can see it. See wildcardTable.
	wildcards   *wildcardTable
	maxBodySize int64
	lifecycleMu sync.Mutex
	ln          net.Listener
	started     atomic.Bool
	running     atomic.Bool
	closed      atomic.Bool
}

// New constructs an echo-backed Engine configured by opts. The dynamic type is
// *[Engine]. New does not listen; call Start to serve. It panics when
// [WithTrustedProxies] was given an invalid entry.
func New(opts ...Option) httpx.Engine {
	conf := NewConfig(opts...)
	wildcards := &wildcardTable{}
	conf.engine.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			// Echo treats an unregistered OPTIONS request on a known path as
			// an automatic 204 No Content via an internal optionsMethodHandler
			// (setting ContextKeyHeaderAllow). Intercept that router fallback so
			// httpx matches the other four adapters (engine.Use + 405) while still
			// letting UseNative middleware (such as CORS) run and answer first.
			if c.Request().Method == http.MethodOptions {
				if allow, ok := c.Get(echo.ContextKeyHeaderAllow).(string); ok && allow != "" {
					return handleUnregisteredOptions(c, next, allow)
				}
			}
			err := next(c)
			if err != nil {
				if errors.Is(err, echo.ErrMethodNotAllowed) {
					if allow, ok := c.Get(echo.ContextKeyHeaderAllow).(string); ok && allow != "" && !hasOptionsRoute(conf.engine, c.Path()) {
						if stripped := stripSyntheticOptionsAllow(allow); stripped != "" {
							c.Response().Header().Set(echo.HeaderAllow, stripped)
						} else {
							c.Response().Header().Del(echo.HeaderAllow)
						}
					}
				}
				return err
			}
			if !c.Response().Committed {
				status := c.Response().Status
				if status == 0 {
					status = http.StatusOK
				}
				c.Response().WriteHeader(status)
			}
			return nil
		}
	})
	if conf.ipExtractor != nil {
		conf.engine.IPExtractor = conf.ipExtractor
	}
	conf.server.Handler = conf.engine
	engine := &Engine{
		engine:           conf.engine,
		server:           conf.server,
		errHandler:       conf.errHandler,
		nativeErrHandler: conf.engine.HTTPErrorHandler,
		chain:            httpx.NewMiddlewareChain(),
		wildcards:        wildcards,
		maxBodySize:      conf.maxBodySize,
	}
	// The leaf reports the error echo raised, which is what the configured
	// httpx.ErrorHandler received before the engine chain covered unmatched
	// paths: one value per Engine, so the composition around it can be cached.
	engine.routeErrHandler = engine.routeErrorHandler()
	engine.notFound = httpx.NewMiddlewareFallback(engine.chain, staticLeaf(echo.ErrNotFound))
	engine.notAllowed = httpx.NewMiddlewareFallback(engine.chain, staticLeaf(echo.ErrMethodNotAllowed))
	engine.installErrorHandler()
	return engine
}

// routeErrorHandler returns the handler a route renders its error with, before
// the error leaves the composed chain, so every UseNative layer sees the
// rendered response whatever the configuration. It receives the error as the
// route returned it.
//
// WithErrorHandler's handler gets the error normalized, as it does for an
// unmatched path. Without one, the error goes through echo's HTTPErrorHandler
// slot as it stands at request time, which keeps the precedence installErrorHandler
// serves (a native handler set before New, then DefaultErrorHandler) and lets a
// handler assigned after New win for route errors too. routeErrorKey keeps the
// slot from mistaking a route's echo.ErrNotFound for an unmatched path.
func (e *Engine) routeErrorHandler() httpx.ErrorHandler {
	if h := e.errHandler; h != nil {
		return func(ctx httpx.Context, err error) {
			h(ctx, normalizeEchoError(err))
		}
	}
	return func(ctx httpx.Context, err error) {
		ec, ok := httpx.AsNativeContext[echo.Context](ctx)
		if !ok || e.engine.HTTPErrorHandler == nil {
			return
		}
		ec.Set(routeErrorKey, true)
		e.engine.HTTPErrorHandler(err, ec)
	}
}

// staticLeaf is the innermost handler of an unmatched-path chain: it reports the
// error the adapter would have rendered had no middleware been registered.
func staticLeaf(err error) httpx.Handler {
	return func(httpx.Context) error { return err }
}

// installErrorHandler owns echo's HTTPErrorHandler slot, for two reasons that
// have to be served by the same function.
//
// The first: errors echo raises for itself — an unmatched path, a rejected
// method — never pass through the router wrapper, so without this a configured
// httpx.ErrorHandler would own every response except the ones the application
// did not route.
//
// The second: this is the only place engine-scope middleware can reach an
// unmatched path on echo. Only the two errors echo raises for itself get the
// chain; anything else reaching this slot came from a route, whose own chain has
// already run, and running the engine's a second time would double it.
//
// It wraps rather than replaces whatever NewConfig left in the slot, which
// preserves the configured precedence and extends the unmatched-path coverage to
// the default configuration too. Setting Echo.HTTPErrorHandler after echox.New
// has returned still wins outright, at the cost of that coverage.
func (e *Engine) installErrorHandler() {
	e.engine.HTTPErrorHandler = func(err error, c echo.Context) {
		if c.Response().Committed {
			return
		}
		ec := newEchoContext(c, e.wildcards)
		if fb := e.unmatchedFallback(c, err); fb != nil {
			// Marked before the chain runs, because the layers inside it read
			// FullPath and must not be told a route accepted the request; see
			// unmatchedRouteKey.
			c.Set(unmatchedRouteKey, true)
			chained := fb.Handler()(ec)
			if chained == nil {
				// A layer answered the unmatched path itself. It still owes a
				// status if all it did was set one.
				commitErrorStatus(c.Response(), err)
				return
			}
			if c.Response().Committed {
				return
			}
			// What the engine's layers returned is what gets rendered: a layer
			// may have replaced the 404 with an error of its own.
			err = chained
		}
		if e.errHandler != nil {
			e.errHandler(ec, normalizeEchoError(err))
			// The handler may have rendered nothing; commit here, since nothing
			// runs below and echo does not commit on its own. This is the path
			// an unmatched route takes, where Response.Status is still 200 —
			// see commitErrorStatus.
			commitErrorStatus(c.Response(), err)
			return
		}
		if e.nativeErrHandler != nil {
			e.nativeErrHandler(err, c)
		}
	}
}

// unmatchedFallback returns the engine chain for the unmatched-path answer err
// belongs to, or nil when err is not one echo raised for an unmatched path.
//
// Identity, not status: echo's NotFoundHandler and MethodNotAllowedHandler
// return these exact package values, while a route that chose to return
// echo.NewHTTPError(404) built its own and is not an unmatched path. A route
// that returned the package value itself is told apart by routeErrorKey.
func (e *Engine) unmatchedFallback(c echo.Context, err error) *httpx.MiddlewareFallback {
	if fromRoute, _ := c.Get(routeErrorKey).(bool); fromRoute {
		return nil
	}
	switch {
	case errors.Is(err, echo.ErrNotFound):
		return e.notFound
	case errors.Is(err, echo.ErrMethodNotAllowed):
		return e.notAllowed
	default:
		return nil
	}
}

// Use registers httpx middleware on the engine, implementing
// httpx.MiddlewareScope. See Router.Use for the ordering rules.
//
// Engine scope is the one scope whose middleware also covers the paths no route
// matched; see installErrorHandler.
func (e *Engine) Use(m ...httpx.Middleware) {
	e.chain.Use(m...)
}

// UseNative registers native echo middleware on the engine. See Router.UseNative
// for why an echo.MiddlewareFunc can only be mounted this way.
func (e *Engine) UseNative(middleware ...echo.MiddlewareFunc) {
	e.engine.Use(middleware...)
}

// Group returns a [Router] for prefix with m registered on it as if by Use;
// "" and "/" both mean the root.
func (e *Engine) Group(prefix string, m ...httpx.Middleware) httpx.Router {
	base := joinPaths("/", prefix)
	sub := e.chain.Sub()
	sub.Use(m...)
	return &Router{
		group:       e.engine.Group(echoGroupPrefix("/", base)),
		basePath:    base,
		errHandler:  e.routeErrHandler,
		chain:       sub,
		wildcards:   e.wildcards,
		maxBodySize: e.maxBodySize,
	}
}

var errAlreadyStarted = errors.New("echox: engine already started")

// Start binds the server's address (":http" when empty), then serves until
// [Engine.Stop]. IsRunning becomes true only after the listener is bound. It
// returns nil after Stop, httpx.ErrEngineClosed when Stop was already called,
// an error when Start was already called, and the listen or serve error
// otherwise.
func (e *Engine) Start() error {
	e.lifecycleMu.Lock()
	if e.closed.Load() {
		e.lifecycleMu.Unlock()
		return httpx.ErrEngineClosed
	}
	if !e.started.CompareAndSwap(false, true) {
		e.lifecycleMu.Unlock()
		return errAlreadyStarted
	}
	addr := e.server.Addr
	if addr == "" {
		addr = ":http"
	}
	// Bind under lifecycleMu so a concurrent Stop sets closed/inShutdown either
	// strictly before Start checks closed or after ln exists for Serve.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		e.lifecycleMu.Unlock()
		return err
	}
	e.ln = ln
	e.running.Store(true)
	e.lifecycleMu.Unlock()
	defer func() {
		e.lifecycleMu.Lock()
		e.ln = nil
		e.lifecycleMu.Unlock()
		e.running.Store(false)
	}()
	if err := e.server.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Stop marks the engine closed and shuts the server down with httpx.Close:
// in-flight requests drain until ctx is done, after which the server is
// force-closed, cutting the connections still being served, and nil is
// returned. A nil ctx waits indefinitely. After Stop, Start returns
// httpx.ErrEngineClosed.
func (e *Engine) Stop(ctx context.Context) error {
	e.lifecycleMu.Lock()
	e.closed.Store(true)
	ln := e.ln
	e.lifecycleMu.Unlock()
	// httpx.Close force-closes when the graceful drain fails, so the server is
	// down whatever it returns — the running flag has to fall with it. Storing
	// it only on a nil error left IsRunning reporting true for the rest of the
	// process after a stop the caller's deadline cut short.
	defer e.running.Store(false)
	err := httpx.Close(ctx, e.server)
	if ln != nil {
		if closeErr := ln.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			err = errors.Join(err, closeErr)
		}
	}
	return err
}

// IsRunning returns true if the server is currently running.
func (e *Engine) IsRunning() bool {
	return e.running.Load()
}

// ServeHTTP implements [http.Handler] by delegating to the underlying Echo instance.
func (e *Engine) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	e.engine.ServeHTTP(w, req)
}

// Do serves req in-process through the echo engine and returns the buffered
// response. It implements httpx.TestRequester.
func (e *Engine) Do(req *http.Request) (*http.Response, error) {
	rr := httptest.NewRecorder()
	e.engine.ServeHTTP(rr, req)
	return rr.Result(), nil
}

type optionsInterceptWriter struct {
	header      http.Header
	code        int
	wroteHeader bool
	body        bytes.Buffer
}

func (w *optionsInterceptWriter) Header() http.Header {
	return w.header
}

func (w *optionsInterceptWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.code = code
	w.wroteHeader = true
}

func (w *optionsInterceptWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.body.Write(p)
}

func handleUnregisteredOptions(c echo.Context, next echo.HandlerFunc, allow string) error {
	resp := c.Response()
	origWriter := resp.Writer
	prevAllows := append([]string(nil), origWriter.Header().Values(echo.HeaderAllow)...)
	probe := &optionsInterceptWriter{header: origWriter.Header()}
	resp.Writer = probe

	err := next(c)
	resp.Writer = origWriter

	if isEchoOptionsFallback(err, probe, origWriter.Header(), len(prevAllows), allow) {
		resp.Committed = false
		resp.Status = http.StatusOK
		resp.Size = 0
		restoreOrStripAllow(origWriter.Header(), prevAllows, allow)
		return echo.ErrMethodNotAllowed
	}
	if err == nil && !probe.wroteHeader {
		status := resp.Status
		if status == 0 {
			status = http.StatusOK
		}
		resp.Committed = false
		resp.WriteHeader(status)
		return nil
	}
	if probe.wroteHeader {
		origWriter.WriteHeader(probe.code)
	}
	if probe.body.Len() > 0 {
		_, _ = origWriter.Write(probe.body.Bytes())
	}
	return err
}

func isEchoOptionsFallback(err error, probe *optionsInterceptWriter, h http.Header, prevLen int, allow string) bool {
	if err != nil || !probe.wroteHeader || probe.code != http.StatusNoContent || probe.body.Len() != 0 {
		return false
	}
	vals := h.Values(echo.HeaderAllow)
	return len(vals) == prevLen+1 && vals[prevLen] == allow
}

func restoreOrStripAllow(h http.Header, prevAllows []string, allow string) {
	if len(prevAllows) > 0 {
		h[echo.HeaderAllow] = prevAllows
		return
	}
	if stripped := stripSyntheticOptionsAllow(allow); stripped != "" {
		h.Set(echo.HeaderAllow, stripped)
	} else {
		h.Del(echo.HeaderAllow)
	}
}

func stripSyntheticOptionsAllow(allow string) string {
	if allow == http.MethodOptions {
		return ""
	}
	return strings.TrimPrefix(allow, http.MethodOptions+", ")
}

func hasOptionsRoute(e *echo.Echo, pattern string) bool {
	for _, r := range e.Routes() {
		if r.Method == http.MethodOptions && r.Path == pattern {
			return true
		}
	}
	return false
}
