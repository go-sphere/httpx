package ginx

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/go-sphere/httpx"
)

// The chain below AdaptStdMiddleware runs on a copy of gin's context. What gin
// keeps outside the request still reaches the layers above: the errors native
// middleware reads, and the query, which gin caches on first use.
func TestAdaptStdMiddlewareCarriesGinStateBack(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)
	engine := New()
	var recorded []*gin.Error
	engine.(*Engine).UseNative(func(gc *gin.Context) {
		_ = gc.Error(errors.New("above"))
		gc.Next()
		recorded = gc.Errors
	})
	var before, after string
	engine.Use(func(next httpx.Handler) httpx.Handler {
		return func(ctx httpx.Context) error {
			before = ctx.Query("q")
			err := next(ctx)
			after = ctx.Query("q")
			return err
		}
	}, AdaptStdMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			req = req.Clone(req.Context())
			req.URL.RawQuery = "q=rewritten"
			next.ServeHTTP(w, req)
		})
	}))
	engine.Group("").GET("/x", func(ctx httpx.Context) error {
		gc, _ := httpx.AsNativeContext[*gin.Context](ctx)
		_ = gc.Error(errors.New("below"))
		return ctx.NoContent(http.StatusNoContent)
	})
	engine.(http.Handler).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x?q=original", nil))
	if len(recorded) != 2 || recorded[0].Error() != "above" || recorded[1].Error() != "below" {
		t.Errorf("gin recorded %v, want the errors of both sides", recorded)
	}
	if before != "original" || after != "rewritten" {
		t.Errorf("Query = %q before next and %q after, want original and rewritten", before, after)
	}
}

// A path only gin matches is answered like any unmatched one, down to the
// status left when an engine layer swallows the error.
func TestEmptyParamKeepsTheNotFoundStatus(t *testing.T) {
	gin.SetMode(gin.ReleaseMode)
	engine := New()
	engine.Use(func(next httpx.Handler) httpx.Handler {
		return func(ctx httpx.Context) error {
			_ = next(ctx)
			return nil
		}
	})
	engine.Group("").GET("/users/:id/posts", func(ctx httpx.Context) error { return ctx.Text(http.StatusOK, "posts") })
	for _, target := range []string{"/nope", "/users//posts"} {
		rec := httptest.NewRecorder()
		engine.(http.Handler).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: status=%d body=%q, want 404", target, rec.Code, rec.Body.String())
		}
	}
}
