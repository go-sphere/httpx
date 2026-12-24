package ginx

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/go-sphere/httpx"
)

var _ httpx.Router = (*Router)(nil)

// Router is the gin route scope returned by [Engine.Group] and
// [Router.Group], wrapping a *gin.RouterGroup. Its zero value is not usable.
// Register routes before the engine starts serving.
type Router struct {
	group      *gin.RouterGroup
	errHandler ErrorHandler
	// noRoute is the engine's answer for an unmatched path.
	noRoute gin.HandlerFunc
	// chain is composed into each route at registration instead of occupying a
	// gin handler slot, so httpx middleware runs inside everything registered
	// through UseNative. It references the engine's chain rather than copying
	// it; see httpx.MiddlewareChain.
	chain       *httpx.MiddlewareChain
	maxBodySize int64
}

// commitErrorStatus records the error's own status when the configured
// ErrorHandler rendered nothing for it.
//
// Rendering nothing is a legitimate shape — a handler that only logs, and
// leaves the body to a layer above — but the chain is aborted right after, and
// the status gin has recorded is still the 200 every response starts at, so the
// request answered 200 with an empty body. The error's own status is the floor;
// a status the error handler set for itself still wins, and a response it wrote
// is never touched (the caller checks Written first). On gin's own
// NoRoute/NoMethod path nothing changes, because gin records 404/405 before
// running the fallback and the guard below already holds.
func commitErrorStatus(gc *gin.Context, err error) {
	if gc.Writer.Written() || gc.Writer.Status() != http.StatusOK {
		return
	}
	_, status, _ := httpx.ClassifyError(err)
	gc.Status(int(status))
}

// Use registers httpx middleware on this scope, implementing
// httpx.MiddlewareScope. The chain is composed into every route registered
// afterwards, so it needs no gin handler slot and no per-request object; see
// httpx.Middleware and httpx.MiddlewareChain for the ordering rules.
func (r *Router) Use(m ...httpx.Middleware) {
	r.chain.Use(m...)
}

// UseNative registers native gin middleware on this group, the only way to
// mount a gin.HandlerFunc: it gets its own gin handler slot, which an
// httpx.Middleware wrapper could not reproduce — all httpx layers share the
// route's single slot, so the wrapped handler's c.Next() would advance gin past
// that slot rather than into the httpx chain.
func (r *Router) UseNative(handlers ...gin.HandlerFunc) {
	r.group.Use(handlers...)
}

// BasePath returns this scope's absolute prefix as gin reports it.
func (r *Router) BasePath() string {
	return r.group.BasePath()
}

// SupportsRouterFeature reports httpx.RouterFeatureNamedWildcard as
// supported: gin matches /files/*filepath natively.
func (r *Router) SupportsRouterFeature(feature httpx.RouterFeature) bool {
	switch feature {
	case httpx.RouterFeatureNamedWildcard:
		return true
	default:
		return false
	}
}

// Group returns a nested scope under prefix with m registered on it as if by
// Use.
func (r *Router) Group(prefix string, m ...httpx.Middleware) httpx.Router {
	sub := r.chain.Sub()
	sub.Use(m...)
	return &Router{
		group:       r.group.Group(prefix),
		errHandler:  r.errHandler,
		noRoute:     r.noRoute,
		chain:       sub,
		maxBodySize: r.maxBodySize,
	}
}

// Handle registers h for method (upper-cased) and path on the gin group,
// wrapped in the httpx middleware registered so far on this scope and its
// parents. It panics on an invalid wildcard (httpx.ValidateWildcardPath) and
// on any registration gin itself rejects, such as a conflicting route.
func (r *Router) Handle(method, path string, h httpx.Handler) {
	r.mustValidWildcard(path)
	r.group.Handle(strings.ToUpper(method), path, r.toGinHandler(h))
}

// HandleStd mounts a plain net/http handler, implementing httpx.StdHandlerMounter.
// It goes through Handle so middleware registered on this scope also wraps it.
func (r *Router) HandleStd(method, path string, h http.Handler) {
	r.Handle(method, path, stdLeaf(h))
}

// mustValidWildcard fails registration loudly and uniformly across adapters
// for wildcard shapes the shared contract does not support. Both path and the
// joined group+route pattern are validated.
func (r *Router) mustValidWildcard(relPath string) {
	if err := httpx.ValidateWildcardPath(relPath); err != nil {
		panic(err)
	}
	if err := httpx.ValidateWildcardPath(joinPaths(r.group.BasePath(), relPath)); err != nil {
		panic(err)
	}
}

// Any registers h for path with gin's Any, which covers the nine standard
// HTTP methods.
func (r *Router) Any(path string, h httpx.Handler) {
	r.mustValidWildcard(path)
	r.group.Any(path, r.toGinHandler(h))
}

// Static serves the directory root at prefix; it is StaticFS with
// os.DirFS(root).
func (r *Router) Static(prefix, root string) {
	r.StaticFS(prefix, os.DirFS(root))
}

// StaticFS serves fsys through httpx.StaticFileHandler and registers it as an
// ordinary route, so middleware on this scope wraps static requests too.
func (r *Router) StaticFS(prefix string, fsys fs.FS) {
	pattern := httpx.StaticRoutePattern(prefix)
	leaf := stdLeaf(httpx.StaticFileHandler(joinPaths(r.group.BasePath(), prefix), fsys))
	r.Handle(http.MethodGet, pattern, leaf)
	r.Handle(http.MethodHead, pattern, leaf)
}

// stdLeaf serves a plain net/http handler through gin's writer and request, so
// a std handler can sit at the end of a composed middleware chain. The writer
// commits on WriteHeader, as net/http's does; see stdResponseWriter.
func stdLeaf(h http.Handler) httpx.Handler {
	return func(ctx httpx.Context) error {
		gc, ok := httpx.AsNativeContext[*gin.Context](ctx)
		if !ok {
			return errors.New("ginx: gin context type error")
		}
		h.ServeHTTP(stdResponseWriter{gc.Writer}, gc.Request)
		return nil
	}
}

// GET registers a new GET route for a path with matching handler.
func (r *Router) GET(path string, h httpx.Handler) {
	r.Handle("GET", path, h)
}

// POST registers a new POST route for a path with matching handler.
func (r *Router) POST(path string, h httpx.Handler) {
	r.Handle("POST", path, h)
}

// PUT registers a new PUT route for a path with matching handler.
func (r *Router) PUT(path string, h httpx.Handler) {
	r.Handle("PUT", path, h)
}

// DELETE registers a new DELETE route for a path with matching handler.
func (r *Router) DELETE(path string, h httpx.Handler) {
	r.Handle("DELETE", path, h)
}

// PATCH registers a new PATCH route for a path with matching handler.
func (r *Router) PATCH(path string, h httpx.Handler) {
	r.Handle("PATCH", path, h)
}

// HEAD registers a new HEAD route for a path with matching handler.
func (r *Router) HEAD(path string, h httpx.Handler) {
	r.Handle("HEAD", path, h)
}

// OPTIONS registers a new OPTIONS route for a path with matching handler.
func (r *Router) OPTIONS(path string, h httpx.Handler) {
	r.Handle("OPTIONS", path, h)
}

func (r *Router) toGinHandler(h httpx.Handler) gin.HandlerFunc {
	// Composed once per route, never per request.
	h = r.chain.Compose(h)
	return func(gc *gin.Context) {
		if hasEmptyParam(gc.Params) {
			// Answered as if gin had matched nothing.
			gc.Set(unmatchedRouteKey, true)
			gc.Status(http.StatusNotFound)
			r.noRoute(gc)
			return
		}
		ctx := newGinContext(gc)
		orig := gc.Request
		defer func() { removeReplacedMultipartForm(orig, gc.Request) }()
		err := httpx.LimitRequestBody(gc.Writer, gc.Request, r.maxBodySize)
		if err == nil {
			err = h(ctx)
		}
		if err != nil {
			_ = gc.Error(err)
			// A committed response is never overwritten by an error body.
			// Whether the chain was aborted does not matter: a layer that
			// aborted without writing left the response to the error.
			if !gc.Writer.Written() {
				r.errHandler(gc, err)
				commitErrorStatus(gc, err)
			}
			gc.Abort()
		}
	}
}

// hasEmptyParam reports a ":name" parameter gin filled with an empty segment,
// as it does for /users//posts on /users/:id/posts. A parameter fills exactly
// one segment, so no httpx route matches such a path. A wildcard value is never
// empty here: gin keeps its leading slash.
func hasEmptyParam(params gin.Params) bool {
	for _, p := range params {
		if p.Value == "" {
			return true
		}
	}
	return false
}

// removeReplacedMultipartForm deletes the temporary files of a multipart form
// parsed on cur, a request that replaced orig during the chain (SetContext, a
// net/http middleware). net/http removes them only for the request it served,
// so without this an upload spilled to disk would stay there.
func removeReplacedMultipartForm(orig, cur *http.Request) {
	if orig != nil && cur != nil && cur != orig && cur.MultipartForm != nil && cur.MultipartForm != orig.MultipartForm {
		_ = cur.MultipartForm.RemoveAll()
	}
}

func joinPaths(absolutePath, relativePath string) string {
	if relativePath == "" {
		return absolutePath
	}
	finalPath := path.Join(absolutePath, relativePath)
	if len(relativePath) > 0 && relativePath[len(relativePath)-1] == '/' && (len(finalPath) == 0 || finalPath[len(finalPath)-1] != '/') {
		return finalPath + "/"
	}
	return finalPath
}
