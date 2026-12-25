package fiberx

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/go-sphere/httpx"
	"github.com/gofiber/fiber/v3"
)

var _ httpx.Engine = (*Engine)(nil)

// Config is the resolved configuration [New] builds an [Engine] from. Its
// fields are unexported; set them with [Option] values.
type Config struct {
	engine            *fiber.App
	listen            func(*fiber.App) error
	errHandler        httpx.ErrorHandler
	trustedProxies    []string
	setTrustedProxies bool
	maxBodySize       int64
}

// Option configures an [Engine] at construction. Options are applied in
// order, so a later option overrides an earlier one touching the same setting.
type Option func(*Config)

// NewConfig applies opts in order and fills the defaults: a fiber.App built
// with [DefaultErrorHandler], UnescapePath, CaseSensitive and StrictRouting
// enabled and DisableHeadAutoRegister and DisableDefaultContentType set,
// listening on ":8080", and the adapter's httpx error renderer. It panics when [WithTrustedProxies]
// is combined with [WithEngine]. [New] calls it; most callers pass options to
// New directly.
func NewConfig(opts ...Option) *Config {
	conf := Config{}
	for _, opt := range opts {
		opt(&conf)
	}
	if conf.engine == nil {
		fiberConf := fiber.Config{
			ErrorHandler: DefaultErrorHandler,
			// Routes match the decoded path, as on the other adapters, so an
			// encoded static segment still matches; routeFallback keeps a
			// literal '+' from decoding to a space. An engine supplied
			// through WithEngine keeps its own setting — fiber.Config is
			// immutable after fiber.New — so the context decodes route
			// parameters itself when this is off (see
			// fiberContext.paramValue and BindURI).
			UnescapePath: true,
			// The httpx route grammar matches a path exactly as received:
			// no case folding, no trailing-slash leniency, and no HEAD
			// answered by a GET route.
			CaseSensitive:           true,
			StrictRouting:           true,
			DisableHeadAutoRegister: true,
			// A response nothing labelled carries no Content-Type, as on
			// net/http, rather than fasthttp's text/plain default.
			DisableDefaultContentType: true,
		}
		if conf.maxBodySize > fiber.DefaultBodyLimit {
			fiberConf.BodyLimit = int(min(conf.maxBodySize, math.MaxInt))
		}
		if conf.setTrustedProxies && len(conf.trustedProxies) > 0 {
			fiberConf.ProxyHeader = fiber.HeaderXForwardedFor
			fiberConf.TrustProxy = true
			// Without IP validation fiber returns the raw joined header value
			// instead of walking the chain right-to-left past trusted hops.
			fiberConf.EnableIPValidation = true
			fiberConf.TrustProxyConfig = fiber.TrustProxyConfig{
				Proxies: conf.trustedProxies,
			}
		}
		conf.engine = fiber.New(fiberConf)
	} else {
		if conf.setTrustedProxies {
			// fiber.Config is immutable after fiber.New; silently ignoring a
			// security option would be worse than failing loudly.
			panic("fiberx: WithTrustedProxies requires the engine to be constructed by fiberx; configure TrustProxy/TrustProxyConfig on your own fiber.Config instead")
		}
	}
	if conf.errHandler == nil {
		// Render handler and middleware errors in the adapter rather than
		// letting them unwind into fiber.Config.ErrorHandler: that field can
		// only be set when this adapter builds the app, so an engine passed
		// through WithEngine would otherwise answer with fiber's plain-text
		// default — leaking err.Error() and reporting every status as 500.
		conf.errHandler = defaultHTTPXErrorHandler
	}
	if conf.listen == nil {
		conf.listen = func(app *fiber.App) error {
			return app.Listen(":8080")
		}
	}
	return &conf
}

// defaultHTTPXErrorHandler is DefaultErrorHandler on the framework-neutral
// side: same status and body, reached with an httpx.Context.
func defaultHTTPXErrorHandler(ctx httpx.Context, err error) {
	status, body := httpx.RenderError(normalizeFiberError(err))
	ctx.SetHeader(fiber.HeaderContentType, fiber.MIMEApplicationJSONCharsetUTF8)
	_ = ctx.JSON(status, body)
}

// DefaultErrorHandler renders errors with the standard httpx error body. It
// understands *fiber.Error (framework 404/405/... errors) so their status
// codes are preserved instead of being reported as 500.
//
// Errors from httpx handlers and middleware do not reach it: the adapter renders
// them itself (see defaultHTTPXErrorHandler), because fiber.Config is immutable
// after fiber.New and an engine supplied through WithEngine would otherwise
// answer with fiber's plain-text default. This handler is what the adapter-built
// engine installs for the errors fiber raises on its own — unmatched routes, a
// rejected method, an oversized body. Set it as your fiber.Config's ErrorHandler
// to get the same shape for those on your own app.
func DefaultErrorHandler(ctx fiber.Ctx, err error) error {
	status, body := httpx.RenderError(normalizeFiberError(err))
	return ctx.Status(status).JSON(body)
}

func normalizeFiberError(err error) error {
	var fe *fiber.Error
	if errors.As(err, &fe) {
		return httpx.NewError(int32(fe.Code), 0, "", err)
	}
	return err
}

// WithEngine uses engine instead of an app the adapter builds. Its
// fiber.Config is kept as is: fiber's ErrorHandler still answers the errors
// that never reach the adapter, such as an oversized request body, and with
// UnescapePath off the adapter decodes route parameters itself. Routing
// follows the httpx route grammar only with CaseSensitive and StrictRouting
// enabled and DisableHeadAutoRegister set, as [NewConfig] does. [New]
// registers one fallback handler on engine with app.Use. Do not combine it
// with [WithTrustedProxies]; configure TrustProxy on your own fiber.Config
// instead. Because fiber.Config is immutable after fiber.New, when passing
// WithEngine(app) alongside [WithMaxBodySize](n) where n > app.Config().BodyLimit,
// callers must set BodyLimit on fiber.Config when creating app.
func WithEngine(engine *fiber.App) Option {
	return func(conf *Config) {
		conf.engine = engine
	}
}

// WithListen makes Start call app.Listen(addr, config...), so fiber's
// ListenConfig (TLS, startup message, and so on) can be supplied. It replaces
// any earlier WithListen, WithListener or WithAddr.
func WithListen(addr string, config ...fiber.ListenConfig) Option {
	return func(conf *Config) {
		conf.listen = func(app *fiber.App) error {
			return app.Listen(addr, config...)
		}
	}
}

// WithListener makes Start serve on ln with app.Listener(ln, config...)
// instead of binding an address. Stop closes ln through fiber's shutdown. It
// replaces any earlier WithListen, WithListener or WithAddr.
func WithListener(ln net.Listener, config ...fiber.ListenConfig) Option {
	return func(conf *Config) {
		conf.listen = func(app *fiber.App) error {
			return app.Listener(ln, config...)
		}
	}
}

// WithAddr sets the listen address. It is the framework-neutral equivalent of
// WithListen, present on every adapter. The default is ":8080".
func WithAddr(addr string) Option {
	return WithListen(addr)
}

// WithErrorHandler installs a framework-neutral error handler. Errors
// returned by httpx handlers and middleware are rendered through it with a
// real httpx.Context instead of reaching fiber's ErrorHandler. This works
// regardless of how the fiber.App was constructed, since fiber.Config cannot
// be changed after fiber.New. A nil errHandler is ignored, keeping the handler
// configured before it (the adapter's default when there is none).
func WithErrorHandler(errHandler httpx.ErrorHandler) Option {
	return func(conf *Config) {
		if errHandler != nil {
			conf.errHandler = errHandler
		}
	}
}

// WithMaxBodySize limits request bodies on every route registered through the
// adapter to n bytes; n <= 0, the default, adds no limit of the adapter's own.
// A larger body is refused with a *http.MaxBytesError before the route's httpx
// middleware runs, which the configured error handler renders as 413.
//
// fiber's server reads the whole body before routing and enforces its own
// fiber.Config.BodyLimit (4 MiB by default) first, answering through
// fiber.Config.ErrorHandler instead. An app built by the adapter has BodyLimit
// raised to n when n exceeds it; an app passed through [WithEngine] keeps its
// own because fiber.Config is immutable after fiber.New, so callers passing
// WithEngine(app) alongside WithMaxBodySize(n) with n > app.Config().BodyLimit
// must set BodyLimit on fiber.Config when creating app. When that app streams
// request bodies (StreamRequestBody), only a declared Content-Length is checked.
func WithMaxBodySize(n int64) Option {
	return func(conf *Config) {
		conf.maxBodySize = n
	}
}

// WithTrustedProxies sets the uniform trusted-proxy policy for ClientIP:
// X-Forwarded-For is honored only when the direct peer is inside the given
// IPs/CIDRs, and an empty list ignores forwarding headers entirely (which is
// already fiber's default). Fiber never reads X-Real-IP; blank entries are
// skipped, while an entry that is not a bare IP (brackets, a port) falls back
// to the peer. It only takes effect when the engine is constructed by this
// adapter; combined with WithEngine it panics, because fiber.Config cannot be
// changed after fiber.New. Invalid entries panic at construction time.
func WithTrustedProxies(proxies ...string) Option {
	return func(conf *Config) {
		if _, err := httpx.ParseCIDRs(proxies); err != nil {
			panic(err)
		}
		conf.trustedProxies = proxies
		conf.setTrustedProxies = true
	}
}

// Engine is the fiber-backed httpx.Engine returned by [New]. It also
// implements httpx.TestRequester through [Engine.Do]. Its zero value is not
// usable. Register routes and middleware before serving. An Engine is
// single-use: once stopped, Start returns httpx.ErrEngineClosed.
type Engine struct {
	engine     *fiber.App
	listen     func(*fiber.App) error
	errHandler httpx.ErrorHandler
	// chain is the engine scope, referenced by every group created from this
	// engine; see Router.Use. notFound and notAllowed carry it into the
	// unmatched-path answers, which is the one place a group's chain must not
	// reach.
	chain      *httpx.MiddlewareChain
	notFound   *httpx.MiddlewareFallback
	notAllowed *httpx.MiddlewareFallback
	order      *routeOrder
	// maxBodySize is handed to every Router; see WithMaxBodySize.
	maxBodySize int64
	// settings is read from the app's config once; see registerAppSettings.
	settings *appSettings
	started  atomic.Bool
	running  atomic.Bool
	// mu orders Start's closed check against Stop: a Stop either finds the
	// Start it has to end in serving, or makes that Start refuse to serve.
	mu     sync.Mutex
	closed atomic.Bool
	// serving is closed when the listen call of the live Start returns; nil
	// until Start passes its closed check.
	serving chan struct{}
}

// appSettings holds the parts of an app's fiber.Config that a request reads.
// App().Config() copies a large struct, so New reads them once and registers
// them for the app; see settingsOf.
type appSettings struct {
	// unescapePath: fiber matched the decoded path; see keepLiteralPlus and
	// fiberContext.paramValue.
	unescapePath bool
	// defaultContentType: fasthttp reports text/plain for a response nothing
	// labelled; see explicitContentType.
	defaultContentType bool
	// jsonDecoder is the app's configured JSON decoder, used by BindJSON.
	jsonDecoder func(data []byte, v any) error
	// jsonEncoder is the app's configured JSON encoder, used by JSON.
	jsonEncoder func(v any) ([]byte, error)
}

func newAppSettings(app *fiber.App) *appSettings {
	conf := app.Config()
	return &appSettings{
		unescapePath:       conf.UnescapePath,
		defaultContentType: !conf.DisableDefaultContentType,
		jsonDecoder:        conf.JSONDecoder,
		jsonEncoder:        conf.JSONEncoder,
	}
}

// appSettingsByApp maps a weak pointer to each app an Engine wraps to its
// appSettings. Looking it up costs no allocation, unlike storing the settings
// in every request's Locals, and the weak key lets an app that is no longer
// used be collected; its entry is removed then.
var appSettingsByApp sync.Map // weak.Pointer[fiber.App] -> *appSettings

// registerAppSettings reads app's settings once and makes settingsOf find
// them.
func registerAppSettings(app *fiber.App) *appSettings {
	s := newAppSettings(app)
	key := weak.Make(app)
	appSettingsByApp.Store(key, s)
	runtime.AddCleanup(app, func(k weak.Pointer[fiber.App]) { appSettingsByApp.Delete(k) }, key)
	return s
}

// settingsOf returns the settings of the app serving native. An app no Engine
// wraps (FromFiber on a plain fiber app) has them read from its config.
func settingsOf(native fiber.Ctx) *appSettings {
	app := native.App()
	if s, ok := appSettingsByApp.Load(weak.Make(app)); ok {
		if settings, ok := s.(*appSettings); ok {
			return settings
		}
	}
	return newAppSettings(app)
}

// routeFallback renders the errors fiber raises for itself — an unmatched path,
// a rejected method — through the engine's httpx.ErrorHandler with a real
// httpx.Context, the same way a route that returns an error is rendered.
//
// Without it those answers come from fiber.Config.ErrorHandler, which this
// adapter can only set when it builds the app: fiber.Config is immutable after
// fiber.New, so an app supplied through WithEngine would answer an unmatched
// path with fiber's plain-text default instead of the shared error body. It is
// registered before any route, so it is the outermost layer, and errors a route
// already dealt with never reach it (handleFiberError returns nil for those).
//
// It is also where engine-scope middleware reaches a path no route matched; a
// group's chain must not. The composition is resolved here rather than captured,
// because this handler is installed by New, before any Use call.
//
// Only fiber's own 404 and 405 are treated as unmatched, matched by identity
// against the package values fiber raises for itself. An error that comes back
// over a committed response is dropped, never rendered over it.
func (e *Engine) routeFallback() fiber.Handler {
	return func(ctx fiber.Ctx) error {
		defer dropOnAbort(ctx)
		if e.settings.unescapePath {
			keepLiteralPlus(ctx)
		}
		err := ctx.Next()
		if err == nil {
			return nil
		}
		if fb := e.unmatchedFallback(err); fb != nil {
			// Marked before the chain runs, because the layers inside it read
			// FullPath and must not be told a route matched; see
			// unmatchedRouteKey.
			markUnmatchedRoute(ctx)
			raw := err
			if err = fb.Handler()(newFiberContext(ctx)); err == nil {
				// A layer answered the unmatched path itself — or returned without
				// answering, in which case the fallback's own status is still
				// owed; see commitErrorStatus.
				commitErrorStatus(ctx, raw)
				return nil
			}
		}
		if responseDecided(ctx) {
			// Returned to fiber, the error would reach its ErrorHandler, which
			// renders over the committed response.
			return nil
		}
		if e.errHandler == nil {
			return err
		}
		e.errHandler(newFiberContext(ctx), normalizeFiberError(err))
		// An error handler that rendered nothing still owes the error's status:
		// fiber would otherwise send the 200 it starts every response with, so
		// a path no route matched would answer 200. See commitErrorStatus.
		commitErrorStatus(ctx, err)
		return nil
	}
}

// dropOnAbort is deferred around every request to give a panic with
// http.ErrAbortHandler the meaning it has under net/http: the connection is
// closed without an answer. fasthttp recovers nothing, and recovery middleware
// passes this value on by convention, so it would end the process. Any other
// panic is not the adapter's to handle.
func dropOnAbort(ctx fiber.Ctx) {
	rec := recover()
	if rec == nil {
		return
	}
	if rec != http.ErrAbortHandler {
		panic(rec)
	}
	// A hijacked connection is closed once its handler returns, and with
	// HijackSetNoResponse nothing is written to it first.
	native := ctx.RequestCtx()
	native.HijackSetNoResponse(true)
	native.Hijack(func(net.Conn) {})
}

// keepLiteralPlus re-routes a request whose path holds a '+' with it escaped,
// before any route is matched. With UnescapePath fiber decodes the path with
// query semantics, turning '+' into a space, where a path decodes it as
// itself (url.PathUnescape); "%2B" decodes to '+' either way.
func keepLiteralPlus(ctx fiber.Ctx) {
	raw := ctx.Request().URI().PathOriginal()
	if bytes.IndexByte(raw, '+') < 0 {
		return
	}
	ctx.Path(strings.ReplaceAll(string(raw), "+", "%2B"))
}

// unmatchedFallback returns the engine chain for the unmatched-path answer err
// belongs to, or nil when err is not one fiber raised for an unmatched path.
//
// Identity, not status: fiber raises these exact package values for a path no
// route matched, while a route that chose to return fiber.NewError(404) built its
// own and is not an unmatched path.
func (e *Engine) unmatchedFallback(err error) *httpx.MiddlewareFallback {
	switch {
	case errors.Is(err, fiber.ErrNotFound):
		return e.notFound
	case errors.Is(err, fiber.ErrMethodNotAllowed):
		return e.notAllowed
	default:
		return nil
	}
}

// New constructs a fiber-backed Engine configured by opts. The dynamic type is
// *[Engine]. New does not listen; call Start to serve. It panics when
// [WithTrustedProxies] was given an invalid entry or combined with
// [WithEngine].
func New(opts ...Option) httpx.Engine {
	conf := NewConfig(opts...)
	engine := &Engine{
		engine:      conf.engine,
		listen:      conf.listen,
		errHandler:  conf.errHandler,
		chain:       httpx.NewMiddlewareChain(),
		order:       newRouteOrder(conf.engine),
		maxBodySize: conf.maxBodySize,
		settings:    registerAppSettings(conf.engine),
	}
	// The leaf reports the error fiber raised for the unmatched path: one value
	// per Engine, so the composition around it can be cached.
	engine.notFound = httpx.NewMiddlewareFallback(engine.chain, staticLeaf(fiber.ErrNotFound))
	engine.notAllowed = httpx.NewMiddlewareFallback(engine.chain, staticLeaf(fiber.ErrMethodNotAllowed))
	conf.engine.Use(engine.routeFallback())
	return engine
}

// staticLeaf is the innermost handler of an unmatched-path chain: it reports the
// error the adapter would have rendered had no middleware been registered.
func staticLeaf(err error) httpx.Handler {
	return func(httpx.Context) error { return err }
}

// Use registers httpx middleware on the engine, implementing
// httpx.MiddlewareScope. See Router.Use for the ordering rules.
//
// Engine scope is the one scope whose middleware also covers the paths no route
// matched; see routeFallback.
func (e *Engine) Use(m ...httpx.Middleware) {
	e.chain.Use(m...)
}

// UseNative registers native fiber middleware on the engine. See
// Router.UseNative for why a fiber.Handler can only be mounted this way.
func (e *Engine) UseNative(handlers ...fiber.Handler) {
	for _, h := range handlers {
		e.engine.Use(h)
	}
}

// Group returns a [Router] for prefix with m registered on it as if by Use;
// "" and "/" both mean the root.
func (e *Engine) Group(prefix string, m ...httpx.Middleware) httpx.Router {
	sub := e.chain.Sub()
	sub.Use(m...)
	return &Router{
		basePath:    joinPaths("/", prefix),
		group:       e.engine.Group(prefix),
		chain:       sub,
		errHandler:  e.errHandler,
		order:       e.order,
		maxBodySize: e.maxBodySize,
	}
}

var errAlreadyStarted = errors.New("fiberx: engine already started")

// Start serves with the configured listen function until [Engine.Stop]. It
// returns nil once Stop ended it, httpx.ErrEngineClosed when Stop was already
// called, an error when Start was already called, and otherwise whatever
// fiber's Listen or Listener returns, such as a bind failure. IsRunning becomes
// true just before fiber binds, so it may briefly report true before the
// listener exists, and false once Start has returned.
func (e *Engine) Start() error {
	e.mu.Lock()
	if e.closed.Load() {
		e.mu.Unlock()
		// fiber would happily restart after Shutdown; refuse for the uniform
		// single-use Engine contract.
		return httpx.ErrEngineClosed
	}
	if !e.started.CompareAndSwap(false, true) {
		e.mu.Unlock()
		return errAlreadyStarted
	}
	serving := make(chan struct{})
	e.serving = serving
	e.running.Store(true)
	e.mu.Unlock()
	defer func() {
		e.running.Store(false)
		close(serving)
	}()
	err := e.listen(e.engine)
	if err != nil && e.closed.Load() {
		// Stop closed the listener under fasthttp, which returns nil only for
		// an accept error it recognizes as a closed listener; a WithListener
		// listener reporting its own error came back out of Serve. net/http's
		// Serve answers ErrServerClosed for any accept error after Shutdown,
		// so this is the same rule: once Stop was called, Start ending is the
		// requested outcome, not a failure.
		return nil
	}
	return err
}

// stopRetryInterval paces Stop's repeated shutdowns while Start has not yet
// handed fasthttp its listener.
const stopRetryInterval = 5 * time.Millisecond

// Stop aims at the same semantic as httpx.Close, which the net/http-backed
// adapters share: a drain the caller's context cut short still leaves the
// server down and reports success.
//
// fasthttp does most of that already — ShutdownWithContext closes every
// listener before it starts waiting, so the server stops accepting whatever the
// context does. What it does not offer is a forced close for the connections
// still in flight: fasthttp.Server has no Close, and fiber hands out no listener
// to close behind its back. So a context that expired is reported as success —
// the listener is down, which is the part a forced stop is asked for — rather
// than pretending the connections were cut, which httpxtest.Caps declares with
// ForcedStopCutsConnections = false.
//
// fasthttp keeps no shut-down state either: a shutdown that lands before Start
// has registered its listener is a no-op, and the Serve that follows runs
// normally. So while Start is live, Stop repeats the shutdown on a short
// interval until Start has returned or ctx is done; fiber's shutdown hooks run
// once, on the first attempt. When Stop returns nil with ctx not done, Start
// has returned and IsRunning reports false.
//
// A shutdown that genuinely failed is a different answer and keeps its error;
// see classifyShutdownError. Stop on an engine that never started returns nil
// and marks it closed, so Start returns httpx.ErrEngineClosed.
func (e *Engine) Stop(ctx context.Context) error {
	e.mu.Lock()
	e.closed.Store(true)
	serving := e.serving
	e.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	err := e.engine.ShutdownWithContext(ctx)
	if serving == nil {
		return classifyShutdownError(ctx, err)
	}
	ticker := time.NewTicker(stopRetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-serving:
			return classifyShutdownError(ctx, err)
		case <-ctx.Done():
			return classifyShutdownError(ctx, err)
		case <-ticker.C:
			// The fasthttp server directly, so fiber's hooks do not run again.
			// The first failure is the one reported.
			if retryErr := e.engine.Server().ShutdownWithContext(ctx); err == nil {
				err = retryErr
			}
		}
	}
}

// classifyShutdownError decides which of fasthttp's two failure modes the caller
// is told about.
//
// ShutdownWithContext returns one of exactly two things when it fails: the
// caller's own context error, because the connections in flight outlived the
// deadline, or whatever closing the listeners produced. The first is the
// degraded stop above — the listeners are already closed, so the server is down
// and success is the honest report, as it is for httpx.Close. The second means a
// listener did not close and the socket may still be bound, which Stop must
// never report as a successful stop, so it is returned unchanged.
//
// ctx.Err() alone cannot separate them: fasthttp closes the listeners and
// collects their errors before it consults the context, so a listener that
// failed to close while the caller's deadline happened to be spent comes back
// as nil. One case stays out of reach — on the timed-out path fasthttp returns
// ctx.Err() and drops the collected listener error, so a close failure
// coinciding with an expired deadline cannot be surfaced; reporting success
// there is the degraded answer the deadline alone earns.
func classifyShutdownError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
		return nil
	}
	return err
}

// IsRunning returns true if the server is currently running.
func (e *Engine) IsRunning() bool {
	return e.running.Load()
}

// Do serves req in-process through the fiber engine and returns the buffered
// response. It implements httpx.TestRequester.
func (e *Engine) Do(req *http.Request) (*http.Response, error) {
	// fiber's default is a 1s timeout; the net/http adapters have none.
	return e.engine.Test(req, fiber.TestConfig{Timeout: 0})
}
