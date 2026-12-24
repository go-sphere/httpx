package ginx

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-sphere/httpx"
)

var _ httpx.Engine = (*Engine)(nil)
var _ http.Handler = (*Engine)(nil)

// ErrorHandler is gin's native error-handler shape, accepted by
// [WithNativeErrorHandler]. It is called with the gin context and the error a
// handler, middleware or unmatched route produced, and owns the response.
type ErrorHandler func(ctx *gin.Context, err error)

// Config is the resolved configuration [New] builds an [Engine] from. Its
// fields are unexported; set them with [Option] values.
type Config struct {
	engine            *gin.Engine
	server            *http.Server
	errHandler        ErrorHandler
	defaultMiddleware bool
	trustedProxies    []string
	setTrustedProxies bool
	maxBodySize       int64
}

// Option configures an [Engine] at construction. Options are applied in
// order, so a later option overrides an earlier one touching the same setting.
type Option func(*Config)

// NewConfig applies opts in order and fills the defaults: gin.New() trusting no
// proxy (see [WithTrustedProxies]), an http.Server listening on ":8080" (see [WithAddr] for its timeouts) and
// [DefaultErrorHandler]. [New] calls it; most callers pass options to New
// directly.
func NewConfig(opts ...Option) *Config {
	conf := Config{}
	for _, opt := range opts {
		opt(&conf)
	}
	if conf.engine == nil {
		conf.engine = gin.New()
		// gin trusts every peer's forwarding headers until told otherwise.
		conf.setTrustedProxies = true
	}
	if conf.server == nil {
		conf.server = newServer(":8080")
	}
	if conf.errHandler == nil {
		conf.errHandler = DefaultErrorHandler
	}
	return &conf
}

// DefaultErrorHandler is the native error handler installed when no custom
// handler is configured. It renders the standard httpx error body.
func DefaultErrorHandler(ctx *gin.Context, err error) {
	if ctx.Writer.Written() {
		ctx.Abort()
		return
	}
	status, body := httpx.RenderError(err)
	c := newGinContext(ctx)
	c.setContentType(jsonContentType, false)
	_ = c.JSON(status, body)
	ctx.Abort()
}

// WithEngine uses engine instead of a new gin.New(). [New] enables gin's
// HandleMethodNotAllowed on it and replaces any NoRoute/NoMethod handlers so
// unmatched requests are rendered by the configured error handler; handlers
// set on engine after New returns win. Middleware already registered on engine
// is kept and runs outside every httpx layer, and so is its trusted-proxy
// setting unless [WithTrustedProxies] is given: a plain gin.New() trusts the
// forwarding headers of every peer.
func WithEngine(engine *gin.Engine) Option {
	return func(conf *Config) {
		conf.engine = engine
	}
}

// WithServer supplies the http.Server to serve with. [New] installs the gin
// engine as its Handler, replacing any handler already set; the server's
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

// WithErrorHandler installs a framework-neutral error handler. The handler
// receives a real httpx.Context backed by the gin context, so the same
// error-rendering code can be shared across all adapters.
//
// The gin context is aborted afterwards unless the handler already did it:
// the handler owns the response, and letting gin continue into the remaining
// chain would let a later layer write over the error body.
//
// A nil errHandler is ignored: the handler configured before it, or
// [DefaultErrorHandler], stays in place.
func WithErrorHandler(errHandler httpx.ErrorHandler) Option {
	return func(conf *Config) {
		if errHandler == nil {
			return
		}
		conf.errHandler = func(ctx *gin.Context, err error) {
			errHandler(FromGin(ctx), err)
			if !ctx.IsAborted() {
				ctx.Abort()
			}
		}
	}
}

// WithNativeErrorHandler installs gin's own error handler shape. Use it when
// the handler needs the *gin.Context directly; WithErrorHandler is the
// portable option that every adapter accepts. A nil errHandler is ignored, as
// with WithErrorHandler.
func WithNativeErrorHandler(errHandler ErrorHandler) Option {
	return func(conf *Config) {
		if errHandler == nil {
			return
		}
		conf.errHandler = errHandler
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

// WithDefaultMiddleware enables Gin's default Logger and Recovery middleware.
// Without this option the engine starts with no middleware, matching the other adapters.
func WithDefaultMiddleware() Option {
	return func(conf *Config) {
		conf.defaultMiddleware = true
	}
}

// WithTrustedProxies sets the uniform trusted-proxy policy for ClientIP:
// X-Forwarded-For is honored only when the direct peer is inside the given
// IPs/CIDRs, and an empty list ignores forwarding headers entirely, which is
// the default for an engine the adapter creates. gin also consults X-Real-IP when X-Forwarded-For
// yields nothing, and does not accept blank or bracketed entries. Invalid
// entries panic at construction time.
func WithTrustedProxies(proxies ...string) Option {
	return func(conf *Config) {
		cidrs, err := httpx.ParseCIDRs(proxies)
		if err != nil {
			panic(err)
		}
		normalized := make([]string, len(cidrs))
		for i, cidr := range cidrs {
			normalized[i] = cidr.String()
		}
		conf.trustedProxies = normalized
		conf.setTrustedProxies = true
	}
}

// Engine is the gin-backed httpx.Engine returned by [New]. It also implements
// httpx.TestRequester through [Engine.Do]. Its zero value is not usable.
// Register routes and middleware before serving. An Engine is single-use: once
// stopped, Start returns httpx.ErrEngineClosed.
type Engine struct {
	engine     *gin.Engine
	server     *http.Server
	errHandler ErrorHandler
	// chain is the engine scope, referenced by every group created from this
	// engine; see Router.Use.
	chain       *httpx.MiddlewareChain
	maxBodySize int64
	// notFound and notAllowed carry the engine chain into the unmatched-path
	// answers; see installRouteFallback.
	notFound    *httpx.MiddlewareFallback
	notAllowed  *httpx.MiddlewareFallback
	noRoute     gin.HandlerFunc
	lifecycleMu sync.Mutex
	ln          net.Listener
	started     atomic.Bool
	running     atomic.Bool
	closed      atomic.Bool
}

// New constructs a gin-backed Engine configured by opts. The dynamic type is
// *[Engine]. New does not listen; call Start to serve. It panics when
// [WithTrustedProxies] was given an invalid entry.
func New(opts ...Option) httpx.Engine {
	conf := NewConfig(opts...)
	if conf.defaultMiddleware {
		conf.engine.Use(gin.Logger(), gin.Recovery())
	}
	if conf.setTrustedProxies {
		var proxies []string
		if len(conf.trustedProxies) > 0 {
			proxies = conf.trustedProxies
		}
		if err := conf.engine.SetTrustedProxies(proxies); err != nil {
			panic(err)
		}
	}
	conf.server.Handler = conf.engine.Handler()
	engine := &Engine{
		engine:      conf.engine,
		server:      conf.server,
		errHandler:  conf.errHandler,
		chain:       httpx.NewMiddlewareChain(),
		maxBodySize: conf.maxBodySize,
	}
	engine.installRouteFallback()
	return engine
}

// installRouteFallback makes gin answer a request no route handled through the
// configured error handler instead of its own plain-text bodies, so 404 and 405
// read the same on every adapter. gin also has to be told to look for a 405 at
// all: with HandleMethodNotAllowed off (its default) a path that exists under
// another method is reported as 404.
//
// Native middleware keeps running for these requests — gin composes NoRoute and
// NoMethod on top of engine.Handlers — and engine-scope httpx middleware reaches
// them through the fallbacks built here, since an unmatched request never
// reaches a route's chain. A group's layers are deliberately absent.
//
// Both handlers are installed unconditionally, so a NoRoute or NoMethod set on
// an engine before it is passed to WithEngine is replaced. Installing your own
// after ginx.New has returned wins outright, because gin's setters replace
// rather than append; that is the supported way to keep a custom fallback.
func (e *Engine) installRouteFallback() {
	e.engine.HandleMethodNotAllowed = true
	// Disable gin's automatic trailing-slash redirect so a mismatched
	// trailing slash returns 404 like the other adapters and never reflects
	// an untrusted X-Forwarded-Prefix header in Location.
	e.engine.RedirectTrailingSlash = false
	e.notFound = httpx.NewMiddlewareFallback(e.chain,
		staticLeaf(httpx.NewNotFoundError(http.StatusText(http.StatusNotFound))))
	// gin has already written the Allow header required by RFC 7231.
	e.notAllowed = httpx.NewMiddlewareFallback(e.chain,
		staticLeaf(httpx.NewError(http.StatusMethodNotAllowed, 0,
			http.StatusText(http.StatusMethodNotAllowed), nil)))
	e.noRoute = e.fallbackHandler(e.notFound)
	e.engine.NoRoute(e.noRoute)
	e.engine.NoMethod(e.fallbackHandler(e.notAllowed))
}

// staticLeaf is the innermost handler of an unmatched-path chain: it reports the
// error the adapter would have rendered had no middleware been registered. One
// value per Engine, built in New, which is what lets the composition around it be
// cached.
func staticLeaf(err error) httpx.Handler {
	return func(httpx.Context) error { return err }
}

// fallbackHandler runs the engine chain and renders whatever comes back out of
// it. A layer that answers the request itself — a CORS preflight for a path no
// route matched, a single-page-app rewrite — returns nil and no error is
// rendered, which is the same rule a route's chain follows. Nor is an error
// rendered over a response a layer already committed.
//
// The error is deliberately not added to gin's error list here, unlike on the
// route path: gin has already recorded 404/405 and the fallback is the last
// handler in the chain, so the only effect would be to make a native middleware
// that inspects gin's errors report a failure for every unmatched path.
func (e *Engine) fallbackHandler(fb *httpx.MiddlewareFallback) gin.HandlerFunc {
	return func(gc *gin.Context) {
		fallbackStatus := gc.Writer.Status()
		// Reset gin's pre-set 404/405 status so middleware sees 200 and a silent
		// ErrorHandler falls back to err's status rather than fallbackStatus.
		gc.Status(http.StatusOK)
		// gin leaves the parameters of the branches it tried and gave up on.
		gc.Params = nil
		err := fb.Handler()(newGinContext(gc))
		if gc.Writer.Written() {
			return
		}
		if err == nil {
			if gc.Writer.Status() == http.StatusOK {
				gc.Status(fallbackStatus)
			}
			return
		}
		e.errHandler(gc, err)
		commitErrorStatus(gc, err)
		gc.Abort()
	}
}

// Use registers httpx middleware on the engine, implementing
// httpx.MiddlewareScope. See Router.Use for the ordering rules.
//
// Engine scope is the one scope whose middleware also covers the paths no route
// matched; see installRouteFallback.
func (e *Engine) Use(m ...httpx.Middleware) {
	e.chain.Use(m...)
}

// UseNative registers native gin middleware on the engine. See Router.UseNative
// for why a gin.HandlerFunc can only be mounted this way.
func (e *Engine) UseNative(handlers ...gin.HandlerFunc) {
	e.engine.Use(handlers...)
}

// Group returns a [Router] for prefix with m registered on it as if by Use;
// "" and "/" both mean the root.
func (e *Engine) Group(prefix string, m ...httpx.Middleware) httpx.Router {
	sub := e.chain.Sub()
	sub.Use(m...)
	return &Router{
		group:       e.engine.Group(prefix),
		errHandler:  e.errHandler,
		noRoute:     e.noRoute,
		chain:       sub,
		maxBodySize: e.maxBodySize,
	}
}

var errAlreadyStarted = errors.New("ginx: engine already started")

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

// neverClosedCloseNotify satisfies gin's CloseNotifier forwarding for every
// in-process Do call without allocating a channel per request.
var neverClosedCloseNotify = make(chan bool)

// closeNotifyRecorder augments httptest.ResponseRecorder with the legacy
// http.CloseNotifier interface. gin's responseWriter forwards CloseNotify to
// the underlying writer unconditionally, so handlers that probe it (e.g.
// httputil.ReverseProxy when the request context has no Done channel) would
// panic on a bare recorder. The channel never fires: in-process dispatch has
// no connection that could drop.
type closeNotifyRecorder struct {
	*httptest.ResponseRecorder
}

func (r *closeNotifyRecorder) CloseNotify() <-chan bool { return neverClosedCloseNotify }

// ServeHTTP implements [http.Handler] by delegating to the underlying Gin engine.
func (e *Engine) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	e.engine.ServeHTTP(w, req)
}

// Do serves req in-process through the gin engine and returns the buffered
// response. It implements httpx.TestRequester.
func (e *Engine) Do(req *http.Request) (*http.Response, error) {
	rr := httptest.NewRecorder()
	e.engine.ServeHTTP(&closeNotifyRecorder{ResponseRecorder: rr}, req)
	return rr.Result(), nil
}
