package hertzx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/middlewares/server/recovery"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/go-sphere/httpx"
)

var _ httpx.Engine = (*Engine)(nil)

// ErrorHandler is hertz's native error-handler shape, accepted by
// [WithNativeErrorHandler]. It is called with the request's context, the hertz
// request context and the error a handler, middleware or unmatched route
// produced, and owns the response.
type ErrorHandler func(ctx context.Context, rc *app.RequestContext, err error)

// Config is the resolved configuration [New] builds an [Engine] from. Its
// fields are unexported; set them with [Option] values.
type Config struct {
	engine            *server.Hertz
	addr              string
	setAddr           bool
	errHandler        ErrorHandler
	defaultMiddleware bool
	clientIP          app.ClientIP
	maxBodySize       int64
}

// Option configures an [Engine] at construction. Options are applied in
// order, so a later option overrides an earlier one touching the same setting.
type Option func(*Config)

// NewConfig applies opts in order and fills the defaults: server.New()
// (with server.WithHostPorts when [WithAddr] was given) trusting no proxy (see
// [WithTrustedProxies]), and [DefaultErrorHandler]. [New] calls it; most callers pass options to New
// directly.
func NewConfig(opts ...Option) *Config {
	conf := Config{}
	for _, opt := range opts {
		opt(&conf)
	}
	if conf.engine == nil {
		if conf.setAddr {
			conf.engine = server.New(server.WithHostPorts(conf.addr))
		} else {
			conf.engine = server.New()
		}
		// hertz trusts every peer's forwarding headers until told otherwise.
		if conf.clientIP == nil {
			conf.clientIP = trustedProxyClientIP(nil)
		}
	}
	if conf.errHandler == nil {
		conf.errHandler = DefaultErrorHandler
	}
	return &conf
}

// DefaultErrorHandler is the native error handler installed when no custom
// handler is configured. It renders the standard httpx error body.
func DefaultErrorHandler(ctx context.Context, rc *app.RequestContext, err error) {
	status, body := httpx.RenderError(err)
	rc.JSON(status, body)
	rc.Abort()
}

// WithEngine uses engine instead of a server the adapter builds; [WithAddr]
// then has no effect. [New] enables HandleMethodNotAllowed on it and replaces
// any NoRoute/NoMethod handlers so unmatched requests are rendered by the
// configured error handler; handlers set after New returns win. Middleware
// already registered on engine is kept and runs outside every httpx layer, and
// so is its client-IP setting unless [WithTrustedProxies] is given: a plain
// server.New() trusts the forwarding headers of every peer.
func WithEngine(engine *server.Hertz) Option {
	return func(conf *Config) {
		conf.engine = engine
	}
}

// WithAddr sets the listen address. It only takes effect when the engine is
// constructed by this adapter; when providing your own engine via WithEngine,
// configure the address with server.WithHostPorts instead.
func WithAddr(addr string) Option {
	return func(conf *Config) {
		conf.addr = addr
		conf.setAddr = true
	}
}

// WithNativeErrorHandler installs hertz's own error handler shape. Use it when
// the handler needs the *app.RequestContext directly; WithErrorHandler is the
// portable option that every adapter accepts. A nil errHandler is ignored.
func WithNativeErrorHandler(errHandler ErrorHandler) Option {
	return func(conf *Config) {
		if errHandler == nil {
			return
		}
		conf.errHandler = errHandler
	}
}

// WithErrorHandler installs a framework-neutral error handler. The handler
// receives a real httpx.Context backed by the hertz context, so the same
// error-rendering code can be shared across all adapters.
//
// The hertz context is aborted afterwards unless the handler already did it:
// the handler owns the response, and letting hertz continue into the
// remaining chain would let a later layer write over the error body. A nil
// errHandler is ignored.
func WithErrorHandler(errHandler httpx.ErrorHandler) Option {
	return func(conf *Config) {
		if errHandler == nil {
			return
		}
		conf.errHandler = func(ctx context.Context, rc *app.RequestContext, err error) {
			errHandler(FromHertz(ctx, rc), err)
			if !rc.IsAborted() {
				rc.Abort()
			}
		}
	}
}

// WithDefaultMiddleware enables Hertz's default Recovery middleware.
// Without this option the engine starts with no middleware, matching the other adapters.
func WithDefaultMiddleware() Option {
	return func(conf *Config) {
		conf.defaultMiddleware = true
	}
}

// WithMaxBodySize limits request bodies on every route registered through the
// adapter to n bytes; n <= 0, the default, adds no limit of the adapter's own.
// A larger body is refused with a *http.MaxBytesError before the route's httpx
// middleware runs, which the configured error handler renders as 413.
//
// hertz's server reads the whole body before routing and enforces its own
// MaxRequestBodySize (4 MiB by default) first, answering with a plain-text 413
// that no handler sees. [New] raises that limit to n when n exceeds it, on an
// engine passed through [WithEngine] too. When the server streams request
// bodies (server.WithStreamBody), only a declared Content-Length is checked.
func WithMaxBodySize(n int64) Option {
	return func(conf *Config) {
		conf.maxBodySize = n
	}
}

// WithTrustedProxies sets the uniform trusted-proxy policy for ClientIP:
// X-Forwarded-For / X-Real-IP are honored only when the direct peer is
// inside the given IPs/CIDRs, and an empty list ignores forwarding headers
// entirely, which is the default for an engine the adapter creates. Blank or
// bracketed entries are not accepted. Invalid entries panic at construction
// time.
func WithTrustedProxies(proxies ...string) Option {
	return func(conf *Config) {
		cidrs, err := httpx.ParseCIDRs(proxies)
		if err != nil {
			panic(err)
		}
		conf.clientIP = trustedProxyClientIP(cidrs)
	}
}

func trustedProxyClientIP(cidrs []*net.IPNet) app.ClientIP {
	return app.ClientIPWithOption(app.ClientIPOptions{
		RemoteIPHeaders: []string{"X-Forwarded-For", "X-Real-IP"},
		TrustedCIDRs:    cidrs,
	})
}

// Engine is the hertz-backed httpx.Engine returned by [New]. It also
// implements httpx.TestRequester through [Engine.Do]. Its zero value is not
// usable. Register routes and middleware before serving. An Engine is
// single-use: once stopped, Start returns httpx.ErrEngineClosed.
type Engine struct {
	engine     *server.Hertz
	errHandler ErrorHandler
	// chain is the engine scope, referenced by every group created from this
	// engine; see Router.Use.
	chain *httpx.MiddlewareChain
	// notFound and notAllowed carry the engine chain into the unmatched-path
	// answers; see installRouteFallback.
	notFound   *httpx.MiddlewareFallback
	notAllowed *httpx.MiddlewareFallback
	clientIP   app.ClientIP
	// maxBodySize is handed to every Router; see WithMaxBodySize.
	maxBodySize int64
	running     atomic.Bool
	closed      atomic.Bool
	started     atomic.Bool
	// done is closed when Start returns after having called hertz's Run.
	done chan struct{}
	// stopMu serializes the ExitWaitTimeout a Stop sets with the Shutdown
	// that reads it.
	stopMu sync.Mutex
}

// New constructs a hertz-backed Engine configured by opts. The dynamic type is
// *[Engine]. New does not listen; call Start to serve. It panics when
// [WithTrustedProxies] was given an invalid entry.
func New(opts ...Option) httpx.Engine {
	conf := NewConfig(opts...)
	if conf.defaultMiddleware {
		conf.engine.Use(recovery.Recovery())
	}
	if conf.clientIP != nil {
		conf.engine.SetClientIPFunc(conf.clientIP)
	}
	// hertz copies its options into the protocol server when it starts, so
	// raising the limit here also reaches an engine supplied through WithEngine.
	if serverOpts := conf.engine.GetOptions(); conf.maxBodySize > int64(serverOpts.MaxRequestBodySize) {
		serverOpts.MaxRequestBodySize = int(min(conf.maxBodySize, math.MaxInt))
	}
	engine := &Engine{
		engine:      conf.engine,
		errHandler:  conf.errHandler,
		clientIP:    conf.clientIP,
		chain:       httpx.NewMiddlewareChain(),
		maxBodySize: conf.maxBodySize,
		done:        make(chan struct{}),
	}
	engine.installRouteFallback()
	return engine
}

// installRouteFallback makes hertz answer a request no route handled through
// the configured error handler instead of its own plain-text bodies, so 404 and
// 405 read the same on every adapter.
//
// hertz also has to be told to look for a 405 at all: with its default
// HandleMethodNotAllowed off, a path that exists under another method is
// reported as 404. The flag lives in the options struct GetOptions hands back
// by pointer, the only way to reach it on an engine supplied through WithEngine
// (server.WithHandleMethodNotAllowed is a server.New option), and hertz reads it
// per request, so setting it here is in time.
//
// Native middleware keeps running for these requests, since hertz composes
// NoRoute and NoMethod on top of the engine's own handler chain, and engine-scope
// httpx middleware reaches them through the fallbacks built here. A group's
// layers are deliberately absent.
//
// Precedence follows ginx: both handlers are installed unconditionally, so a
// NoRoute or NoMethod set before WithEngine is replaced and one set after
// hertzx.New wins, because hertz's setters replace rather than append.
func (e *Engine) installRouteFallback() {
	e.engine.GetOptions().HandleMethodNotAllowed = true
	// Disable hertz's automatic trailing-slash redirect so a mismatched
	// trailing slash returns 404 like the other adapters.
	e.engine.GetOptions().RedirectTrailingSlash = false
	e.notFound = httpx.NewMiddlewareFallback(e.chain,
		staticLeaf(httpx.NewNotFoundError(http.StatusText(http.StatusNotFound))))
	// Unlike gin, hertz does not write the Allow header RFC 7231 requires, and it
	// does not expose which methods it matched, so there is nothing to write it
	// from here.
	e.notAllowed = httpx.NewMiddlewareFallback(e.chain,
		staticLeaf(httpx.NewError(http.StatusMethodNotAllowed, 0,
			http.StatusText(http.StatusMethodNotAllowed), nil)))
	e.engine.NoRoute(e.fallbackHandler(e.notFound))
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
// The error is deliberately not added to hertz's error list here, unlike on the
// route path: hertz has already recorded 404/405 and the fallback is the last
// handler in the chain, so the only effect would be to make a native middleware
// that inspects hertz's errors report a failure for every unmatched path.
func (e *Engine) fallbackHandler(fb *httpx.MiddlewareFallback) app.HandlerFunc {
	return func(ctx context.Context, rc *app.RequestContext) {
		// Hertz leaves partial params matched during NoMethod routing and sets
		// 404/405 beforehand; reset both so unmatched chains see a clean slate.
		rc.Params = rc.Params[:0]
		fallbackStatus := rc.Response.StatusCode()
		rc.SetStatusCode(http.StatusOK)
		hc := newHertzContext(ctx, rc)
		err := fb.Handler()(hc)
		if hertzResponseCommitted(rc) {
			return
		}
		if err == nil {
			if rc.Response.StatusCode() == http.StatusOK {
				rc.SetStatusCode(fallbackStatus)
			}
			return
		}
		e.errHandler(hc.Context(), rc, err)
		commitErrorStatus(rc, err)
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

// UseNative registers native hertz middleware on the engine. See
// Router.UseNative for why an app.HandlerFunc can only be mounted this way.
func (e *Engine) UseNative(handlers ...app.HandlerFunc) {
	e.engine.Use(handlers...)
}

// Group returns a [Router] for prefix with m registered on it as if by Use;
// "" and "/" both mean the root.
func (e *Engine) Group(prefix string, m ...httpx.Middleware) httpx.Router {
	sub := e.chain.Sub()
	sub.Use(m...)
	return &Router{
		group:       e.engine.Group(prefix),
		chain:       sub,
		errHandler:  e.errHandler,
		maxBodySize: e.maxBodySize,
	}
}

// Start runs the hertz server until [Engine.Stop]. It returns nil once Stop
// ended it (hertz's transports end their accept loop with nil on shutdown),
// httpx.ErrEngineClosed when Stop was already called, an error when Start was
// already called, and otherwise whatever hertz's Run returns, such as a bind
// failure. IsRunning is true from just before hertz binds until Start returns,
// so it may briefly report true before the listener exists.
func (e *Engine) Start() error {
	if e.closed.Load() {
		return httpx.ErrEngineClosed
	}
	if !e.started.CompareAndSwap(false, true) {
		return errAlreadyStarted
	}
	defer close(e.done)
	// Checked again after started is set: a Stop in between either is seen
	// here or sees started and waits for done.
	if e.closed.Load() {
		return httpx.ErrEngineClosed
	}
	e.running.Store(true)
	defer e.running.Store(false)
	return func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("hertzx: server panic: %v", r)
			}
		}()
		return e.engine.Run()
	}()
}

var errAlreadyStarted = errors.New("hertzx: engine already started")

// stopRetryInterval is how often Stop closes the transport again while Start
// has not returned.
const stopRetryInterval = 5 * time.Millisecond

// Stop follows the same semantic as httpx.Close, which the net/http-backed
// adapters share: drain gracefully, and when that fails force the transport
// closed so nothing is left accepting. A drain the caller's context cut short
// reports success — the server is down, the drain degraded — while any other
// failure is force-closed too but reported.
//
// The drain waits until ctx is done; a nil ctx or one without a deadline sets
// no limit of Stop's own. hertz's standard transport still gives up on open
// connections after 30 seconds and reports it, a cap that cannot be raised.
//
// What hertz cannot do is cut live connections: Engine.Close is Shutdown with
// an already-expired context, so it closes the listener immediately but still
// leaves a request in flight to finish on its own. Closing the listener is the
// part a caller asking for a forced stop actually needs, and claiming more than
// that would be wrong.
//
// Stop returns once Start has: a Stop that lands while Start is still on its
// way to the listener keeps closing the transport until the listener exists
// and Start returns. When ctx is done before that, Stop returns ctx's error and
// goes on closing in the background, so Start still returns.
//
// Stop on an engine that never started returns nil, as on every adapter, and
// marks the engine closed so Start returns httpx.ErrEngineClosed.
func (e *Engine) Stop(ctx context.Context) error {
	e.closed.Store(true)
	if ctx == nil {
		ctx = context.Background()
	}
	if !e.started.Load() {
		return nil
	}
	// Only a server that has bound is shut down gracefully; one still on its
	// way there has nothing to drain, and hertz would refuse the Shutdown.
	var err error
	wait := ctx
	if e.engine.IsRunning() {
		// The shutdown closes the listener, so Start is about to return and
		// waiting for it needs no deadline of the caller's.
		wait = context.Background()
		if err = e.shutdown(ctx); err != nil {
			closeErr := e.engine.Close()
			if ctx.Err() != nil {
				err = closeErr
			} else if closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}
	return errors.Join(err, e.awaitStart(wait))
}

// shutdown runs hertz's graceful Shutdown bounded by ctx alone: hertz caps it
// at its ExitWaitTimeout option, which is set from ctx's deadline first.
func (e *Engine) shutdown(ctx context.Context) error {
	e.stopMu.Lock()
	defer e.stopMu.Unlock()
	wait := time.Duration(math.MaxInt64)
	if deadline, ok := ctx.Deadline(); ok {
		wait = max(time.Until(deadline), 0)
	}
	e.engine.GetOptions().ExitWaitTimeout = wait
	return e.engine.Shutdown(ctx)
}

// awaitStart closes the transport until Start returns or ctx is done. A close
// before hertz has bound finds no listener and does nothing, which is why it
// is repeated. When ctx ends first the closing goes on in the background.
func (e *Engine) awaitStart(ctx context.Context) error {
	ticker := time.NewTicker(stopRetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-e.done:
			return nil
		case <-ctx.Done():
			select {
			case <-e.done:
				return nil
			default:
			}
			go func() { _ = e.awaitStart(context.Background()) }()
			return ctx.Err()
		case <-ticker.C:
			_ = e.engine.Close()
		}
	}
}

// IsRunning returns true if the server is currently running.
func (e *Engine) IsRunning() bool {
	return e.running.Load()
}

// Do serves req in-process through the hertz engine and returns the buffered
// response. It implements httpx.TestRequester.
func (e *Engine) Do(req *http.Request) (*http.Response, error) {
	urlStr := req.URL.String()
	if !req.URL.IsAbs() {
		urlStr = "http://" + req.Host + req.URL.RequestURI()
		if req.Host == "" {
			urlStr = "http://localhost" + req.URL.RequestURI()
		}
	}

	hctx := e.engine.NewContext()
	defer hctx.Request.RemoveMultipartFormFiles()
	if e.clientIP != nil {
		// Pooled contexts get this in allocateContext; NewContext does not.
		hctx.SetClientIPFunc(e.clientIP)
	}
	hctx.Request.Header.SetMethod(req.Method)
	hctx.Request.SetRequestURI(urlStr)
	if req.Host != "" {
		hctx.Request.Header.SetHost(req.Host)
	} else if req.URL == nil || !req.URL.IsAbs() {
		hctx.Request.Header.SetHostBytes(nil)
	}
	if req.Body != nil {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if len(body) > 0 {
			// Buffered, as hertz's server delivers a body outside streaming
			// mode, so in-process dispatch reads it the way a handler does in
			// production.
			hctx.Request.SetBody(body)
		}
	}
	for key, values := range req.Header {
		for _, value := range values {
			hctx.Request.Header.Add(key, value)
		}
	}

	e.engine.ServeHTTP(req.Context(), hctx)

	body := bytes.Clone(hctx.Response.Body())
	header := make(http.Header)
	if cl := string(hctx.Response.Header.Peek("Content-Length")); cl != "" {
		if len(body) > 0 {
			// What hertz writes on the wire, whatever the handler declared.
			cl = strconv.Itoa(len(body))
		}
		header.Set("Content-Length", cl)
	}
	// Only the headers hertz sends: its default Content-Type goes out with a
	// non-empty body only.
	visitResponseHeader(&hctx.Response, header.Add)

	contentLength := int64(len(body))
	if contentLength == 0 {
		if clStr := header.Get("Content-Length"); clStr != "" {
			if n, err := strconv.ParseInt(clStr, 10, 64); err == nil && n >= 0 {
				contentLength = n
			}
		}
	}

	return &http.Response{
		Status:        strconv.Itoa(hctx.Response.StatusCode()) + " " + http.StatusText(hctx.Response.StatusCode()),
		StatusCode:    hctx.Response.StatusCode(),
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: contentLength,
		Request:       req,
	}, nil
}
