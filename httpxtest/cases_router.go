package httpxtest

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-sphere/httpx"
)

func init() {
	register("Middleware", casesMiddleware)
	register("Router", casesRouter)
	register("Static", casesStatic)
}

func casesMiddleware(t *testing.T, r runner) {
	t.Run("PassThrough", func(t *testing.T) {
		r.assertGolden(t, func(router httpx.Router) {
			router.Use(func(next httpx.Handler) httpx.Handler {
				return func(ctx httpx.Context) error {
					ctx.Set("from-middleware", "ok")
					return next(ctx)
				}
			})
			router.GET("/mw/pass", func(ctx httpx.Context) error {
				v, _ := ctx.Get("from-middleware")
				return ctx.JSON(http.StatusOK, map[string]any{"value": v})
			})
		}, httptest.NewRequest(http.MethodGet, "http://example.com/mw/pass", nil))
	})

	t.Run("MiddlewareError", func(t *testing.T) {
		r.assertGolden(t, func(router httpx.Router) {
			router.Use(func(httpx.Handler) httpx.Handler {
				return func(httpx.Context) error {
					return errors.New("middleware boom")
				}
			})
			router.GET("/mw/error", func(ctx httpx.Context) error {
				return ctx.Text(http.StatusOK, "handler-should-not-run")
			})
		}, httptest.NewRequest(http.MethodGet, "http://example.com/mw/error", nil))
	})
}

func casesRouter(t *testing.T, r runner) {
	t.Run("BasePath", func(t *testing.T) {
		r.assertGolden(t, func(router httpx.Router) {
			g1 := router.Group("/api")
			g2 := g1.Group("/v1")
			g2.GET("/base", func(ctx httpx.Context) error {
				return ctx.JSON(http.StatusOK, map[string]any{
					"base1": g1.BasePath(),
					"base2": g2.BasePath(),
				})
			})
		}, httptest.NewRequest(http.MethodGet, "http://example.com/api/v1/base", nil))
	})

	// The whole promised path grammar, in one route table: a static segment, a
	// ":name" parameter filling exactly one segment, and one "*name" wildcard
	// taking the rest. Each shape is pinned on its own elsewhere; what this adds
	// is that they coexist, and that a static segment beats a parameter for the
	// path both could match. Nothing outside these three shapes belongs in this
	// suite — see the Registrar doc comment for why they have no agreed answer.
	t.Run("SupportedGrammar", func(t *testing.T) {
		register := func(router httpx.Router) {
			router.GET("/grammar/exact", func(ctx httpx.Context) error {
				return ctx.Text(http.StatusOK, "static")
			})
			router.GET("/grammar/:id", func(ctx httpx.Context) error {
				return ctx.Text(http.StatusOK, "param:"+ctx.Param("id"))
			})
			router.GET("/grammar/files/*path", func(ctx httpx.Context) error {
				return ctx.Text(http.StatusOK, "wildcard:"+ctx.Param("path"))
			})
		}

		for _, tc := range []struct{ name, path, want string }{
			{"Static", "/grammar/exact", "static"},
			{"Param", "/grammar/42", "param:42"},
			{"Wildcard", "/grammar/files/a/b.txt", "wildcard:a/b.txt"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := r.serve(t, register, httptest.NewRequest(http.MethodGet, "http://example.com"+tc.path, nil))
				if got.Status != http.StatusOK {
					t.Fatalf("status = %d, want 200; body=%q", got.Status, got.Body)
				}
				if got.Body != tc.want {
					t.Fatalf("body = %q, want %q", got.Body, tc.want)
				}
			})
		}
	})

	// Precedence is a property of the route table, not of the order it was
	// written in: generated code registers routes in declaration order, so the
	// broader pattern is often first.
	t.Run("StaticBeatsParamRegardlessOfOrder", func(t *testing.T) {
		register := func(router httpx.Router) {
			router.GET("/order/files/*path", func(ctx httpx.Context) error {
				return ctx.Text(http.StatusOK, "wildcard:"+ctx.Param("path"))
			})
			router.GET("/order/:id", func(ctx httpx.Context) error {
				return ctx.Text(http.StatusOK, "param:"+ctx.Param("id"))
			})
			router.GET("/order/new", func(ctx httpx.Context) error {
				return ctx.Text(http.StatusOK, "static")
			})
		}

		for _, tc := range []struct{ name, path, want string }{
			{"Static", "/order/new", "static"},
			{"Param", "/order/42", "param:42"},
			{"Wildcard", "/order/files/a/b.txt", "wildcard:a/b.txt"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := r.serve(t, register, httptest.NewRequest(http.MethodGet, "http://example.com"+tc.path, nil))
				if got.Status != http.StatusOK || got.Body != tc.want {
					t.Fatalf("status=%d body=%q, want 200 %q", got.Status, got.Body, tc.want)
				}
			})
		}
	})

	// A path matches exactly as received: no case folding and no
	// trailing-slash leniency, as on the stdx reference router. A layer that
	// filters on Path() relies on the route it guards not being reachable
	// under another spelling. The trailing-slash form is only checked not to
	// reach the handler: gin and hertz answer it with a redirect.
	t.Run("ExactPathMatch", func(t *testing.T) {
		register := func(router httpx.Router) {
			router.GET("/exact/admin", func(ctx httpx.Context) error {
				return ctx.Text(http.StatusOK, "admin")
			})
		}
		for _, target := range []string{"/exact/ADMIN", "/Exact/admin"} {
			got := r.serve(t, register, httptest.NewRequest(http.MethodGet, "http://example.com"+target, nil))
			if got.Status != http.StatusNotFound {
				t.Errorf("GET %s: status=%d body=%q, want 404", target, got.Status, got.Body)
			}
		}
		req := httptest.NewRequest(http.MethodGet, "http://example.com/exact/admin/", nil)
		req.Header.Set("X-Forwarded-Prefix", "/evil")
		got := r.serve(t, register, req)
		if got.Status != http.StatusNotFound {
			t.Errorf("GET /exact/admin/: status=%d location=%q body=%q, want 404",
				got.Status, got.Headers.Get("Location"), got.Body)
		}
		if loc := got.Headers.Get("Location"); loc != "" {
			t.Errorf("GET /exact/admin/: Location=%q, want empty", loc)
		}
	})

	// ":name" fills exactly one segment, last in the pattern or not: neither an
	// empty segment nor several match. The engine's layers see such a request
	// as the unmatched path it is. (hertz collapses "//" before routing, so
	// "/seg/leaf//2" is left out.)
	t.Run("ParamFillsExactlyOneSegment", func(t *testing.T) {
		for _, target := range []string{
			"/seg/leaf", "/seg/leaf/", "/seg/leaf/1/", "/seg/leaf/1/2",
			"/seg/mid//x/1", "/seg/mid/1/x/", "/seg/mid/1/2/x/3",
		} {
			var fullPath string
			var params map[string]string
			got := r.serveEngine(t, Options{}, func(engine httpx.Engine) {
				engine.Use(func(next httpx.Handler) httpx.Handler {
					return func(ctx httpx.Context) error {
						fullPath, params = ctx.FullPath(), ctx.Params()
						return next(ctx)
					}
				})
				router := engine.Group("/seg")
				handler := func(ctx httpx.Context) error { return ctx.JSON(http.StatusOK, ctx.Params()) }
				router.GET("/leaf/:id", handler)
				router.GET("/mid/:a/x/:b", handler)
			}, httptest.NewRequest(http.MethodGet, "http://example.com"+target, nil))
			if got.Status != http.StatusNotFound {
				t.Errorf("GET %s: status=%d body=%q, want 404", target, got.Status, got.Body)
			}
			if fullPath != "" || len(params) != 0 {
				t.Errorf("GET %s: the engine layer saw FullPath %q and params %v, want none", target, fullPath, params)
			}
		}
	})

	// Routes sharing a position may name its parameter differently, and each
	// handler reads the names its own pattern uses.
	t.Run("MixedParamNames", func(t *testing.T) {
		register := func(router httpx.Router) {
			show := func(name string) httpx.Handler {
				return func(ctx httpx.Context) error {
					return ctx.Text(http.StatusOK, ctx.FullPath()+" "+name+"="+ctx.Param(name)+" "+strconv.Itoa(len(ctx.Params())))
				}
			}
			router.GET("/names/:id", show("id"))
			router.GET("/names/:org_id/members", show("org_id"))
			router.GET("/names/:org/files/*path", show("path"))
			router.POST("/names/:other/files/*rest", show("rest"))
		}
		if !r.suite.Caps.MixedParamNames {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: Caps.MixedParamNames is not declared, but the routes registered", r.suite.Name)
				}
			}()
			register(r.suite.NewEngine(t, Options{}).Group(""))
			return
		}
		for _, tc := range []struct{ method, target, want string }{
			{http.MethodGet, "/names/7", "/names/:id id=7 1"},
			{http.MethodGet, "/names/7/members", "/names/:org_id/members org_id=7 1"},
			{http.MethodGet, "/names/7/files/a/b", "/names/:org/files/*path path=a/b 2"},
			{http.MethodPost, "/names/7/files/a/b", "/names/:other/files/*rest rest=a/b 2"},
		} {
			got := r.serve(t, register, httptest.NewRequest(tc.method, "http://example.com"+tc.target, nil))
			if got.Status != http.StatusOK || got.Body != tc.want {
				t.Errorf("%s %s: status=%d body=%q, want 200 %q", tc.method, tc.target, got.Status, got.Body, tc.want)
			}
		}
	})

	// A level with many static segments still finds each of them, and still
	// falls back to its parameter.
	t.Run("ManyStaticSiblings", func(t *testing.T) {
		engine := r.suite.NewEngine(t, Options{})
		router := engine.Group("/wide")
		for i := range 20 {
			name := "s" + strconv.Itoa(i)
			router.GET("/"+name, func(ctx httpx.Context) error { return ctx.Text(http.StatusOK, name) })
		}
		router.GET("/:id", func(ctx httpx.Context) error { return ctx.Text(http.StatusOK, "param:"+ctx.Param("id")) })
		for _, tc := range []struct{ seg, want string }{{"s0", "s0"}, {"s7", "s7"}, {"s19", "s19"}, {"s20", "param:s20"}} {
			got := r.serveOn(t, engine, httptest.NewRequest(http.MethodGet, "http://example.com/wide/"+tc.seg, nil))
			if got.Status != http.StatusOK || got.Body != tc.want {
				t.Errorf("GET /wide/%s: status=%d body=%q, want 200 %q", tc.seg, got.Status, got.Body, tc.want)
			}
		}
	})

	t.Run("Handle", func(t *testing.T) {
		r.assertGolden(t, func(router httpx.Router) {
			router.Handle(http.MethodPut, "/api/handle", func(ctx httpx.Context) error {
				return ctx.Text(http.StatusOK, "handle-put")
			})
		}, httptest.NewRequest(http.MethodPut, "http://example.com/api/handle", nil))
	})

	t.Run("HTTPShortcuts", func(t *testing.T) {
		shortcuts := []struct {
			name     string
			method   string
			register func(httpx.Router)
		}{
			{"PUT", http.MethodPut, func(router httpx.Router) {
				router.PUT("/api/put", func(ctx httpx.Context) error { return ctx.Text(http.StatusOK, "put") })
			}},
			{"DELETE", http.MethodDelete, func(router httpx.Router) {
				router.DELETE("/api/delete", func(ctx httpx.Context) error { return ctx.Text(http.StatusOK, "delete") })
			}},
			{"PATCH", http.MethodPatch, func(router httpx.Router) {
				router.PATCH("/api/patch", func(ctx httpx.Context) error { return ctx.Text(http.StatusOK, "patch") })
			}},
			{"HEAD", http.MethodHead, func(router httpx.Router) {
				router.HEAD("/api/head", func(ctx httpx.Context) error { return ctx.NoContent(http.StatusNoContent) })
			}},
			{"OPTIONS", http.MethodOptions, func(router httpx.Router) {
				router.OPTIONS("/api/options", func(ctx httpx.Context) error { return ctx.Text(http.StatusOK, "options") })
			}},
		}
		for _, tc := range shortcuts {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(tc.method, "http://example.com/api/"+strings.ToLower(tc.name), nil)
				r.assertGolden(t, tc.register, req)
			})
		}
	})

	// Any answers every standard method on one path, and the route it
	// registers is an ordinary one: the group's layers wrap it for each method.
	t.Run("AnyAnswersEveryMethod", func(t *testing.T) {
		var order []string
		engine := r.suite.NewEngine(t, Options{})
		g := engine.Group("/api")
		g.Use(mark(&order, "group"))
		g.Any("/any", func(ctx httpx.Context) error {
			order = append(order, "handler:"+ctx.Method())
			return ctx.Text(http.StatusOK, "any:"+ctx.Method())
		})

		for _, method := range []string{
			http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch,
			http.MethodDelete, http.MethodOptions, http.MethodHead,
		} {
			t.Run(method, func(t *testing.T) {
				order = nil
				got := r.serveOn(t, engine, httptest.NewRequest(method, "http://example.com/api/any", nil))
				if got.Status != http.StatusOK {
					t.Fatalf("%s /api/any: status=%d body=%q, want 200", method, got.Status, got.Body)
				}
				// A HEAD body is dropped on the wire, and the in-process
				// requesters disagree on whether they drop it too.
				if want := "any:" + method; method != http.MethodHead && got.Body != want {
					t.Fatalf("%s /api/any: body=%q, want %q", method, got.Body, want)
				}
				if joined, want := strings.Join(order, ","), "group,handler:"+method; joined != want {
					t.Fatalf("order = %q, want %q", joined, want)
				}
			})
		}
	})

	t.Run("DuplicateRoutePanics", func(t *testing.T) {
		okHandler := func(ctx httpx.Context) error { return ctx.NoContent(http.StatusNoContent) }
		mustPanic := func(name string, fn func()) {
			t.Helper()
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: expected panic at registration, got none", name)
				}
			}()
			fn()
		}

		mustPanic("exact static", func() {
			router := r.suite.NewEngine(t, Options{}).Group("")
			router.GET("/dup", okHandler)
			router.GET("/dup", okHandler)
		})
		mustPanic("group and root equivalent path", func() {
			root := r.suite.NewEngine(t, Options{}).Group("")
			root.Group("/v1").GET("/items", okHandler)
			root.GET("/v1/items", okHandler)
		})
		mustPanic("conflicting param names", func() {
			router := r.suite.NewEngine(t, Options{}).Group("")
			router.GET("/users/:id", okHandler)
			router.GET("/users/:uid", okHandler)
		})
		mustPanic("conflicting wildcard names", func() {
			router := r.suite.NewEngine(t, Options{}).Group("")
			router.GET("/files/*a", okHandler)
			router.GET("/files/*b", okHandler)
		})
		mustPanic("one param name twice in a route", func() {
			router := r.suite.NewEngine(t, Options{}).Group("/orgs/:id")
			router.GET("/users/:id", okHandler)
		})
		mustPanic("param and wildcard of one name", func() {
			router := r.suite.NewEngine(t, Options{}).Group("")
			router.GET("/repos/:path/*path", okHandler)
		})

		router := r.suite.NewEngine(t, Options{}).Group("")
		router.GET("/multi", okHandler)
		router.POST("/multi", okHandler)
		router.GET("/wild/*path", okHandler)
		router.POST("/wild/*path", okHandler)
	})
}

func casesStatic(t *testing.T, r runner) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "hello.txt"), []byte("static-content"), 0o600); err != nil {
		t.Fatalf("write static file: %v", err)
	}

	t.Run("Static", func(t *testing.T) {
		r.assertGolden(t, func(router httpx.Router) {
			router.Static("/assets", tmp)
		}, httptest.NewRequest(http.MethodGet, "http://example.com/assets/hello.txt", nil))
	})

	t.Run("StaticFS", func(t *testing.T) {
		r.assertGolden(t, func(router httpx.Router) {
			router.StaticFS("/files", os.DirFS(tmp))
		}, httptest.NewRequest(http.MethodGet, "http://example.com/files/hello.txt", nil))
	})

	// A directory is served by its index.html, which is how a single-page app
	// mounted on a prefix is served.
	t.Run("StaticDirectoryServesIndex", func(t *testing.T) {
		withIndex := t.TempDir()
		if err := os.WriteFile(filepath.Join(withIndex, "index.html"), []byte("<h1>index</h1>"), 0o600); err != nil {
			t.Fatalf("write index: %v", err)
		}
		r.assertGolden(t, func(router httpx.Router) {
			router.Static("/app", withIndex)
		}, httptest.NewRequest(http.MethodGet, "http://example.com/app/", nil))
	})

	// Without an index.html a directory is 404, never a listing.
	t.Run("StaticDirectoryWithoutIndexIs404", func(t *testing.T) {
		got := r.serve(t, func(router httpx.Router) {
			router.Static("/assets", tmp)
		}, httptest.NewRequest(http.MethodGet, "http://example.com/assets/", nil))

		if got.Status != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (no listing); body=%q", got.Status, got.Body)
		}
		if strings.Contains(got.Body, "hello.txt") {
			t.Fatalf("the response listed the directory: %q", got.Body)
		}
	})
}

func init() {
	register("StaticMiddleware", casesStaticMiddleware)
}

// Static mounts and mounted net/http handlers are ordinary routes, so middleware
// on their scope wraps them like any other handler — which is what lets an
// authorization layer cover a static asset mount.
func casesStaticMiddleware(t *testing.T, r runner) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("static-content"), 0o600); err != nil {
		t.Fatalf("write static file: %v", err)
	}

	for _, tc := range []struct {
		name     string
		register func(*testing.T, httpx.Router, httpx.Middleware)
		path     string
		want     string
	}{
		{
			name: "Static",
			register: func(_ *testing.T, router httpx.Router, m httpx.Middleware) {
				router.Use(m)
				router.Static("/assets", dir)
			},
			path: "/assets/hello.txt",
			want: "static-content",
		},
		{
			name: "StaticFS",
			register: func(_ *testing.T, router httpx.Router, m httpx.Middleware) {
				router.Use(m)
				router.StaticFS("/files", os.DirFS(dir))
			},
			path: "/files/hello.txt",
			want: "static-content",
		},
		{
			name: "HandleStd",
			register: func(t *testing.T, router httpx.Router, m httpx.Middleware) {
				router.Use(m)
				if !httpx.MountStd(router, http.MethodGet, "/mounted", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte("from-std"))
				})) {
					r.skipf(t, "%s: router does not implement httpx.StdHandlerMounter", r.suite.Name)
				}
			},
			path: "/mounted",
			want: "from-std",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ran bool
			got := r.serve(t, func(router httpx.Router) {
				tc.register(t, router, func(next httpx.Handler) httpx.Handler {
					return func(ctx httpx.Context) error {
						ran = true
						ctx.SetHeader("X-Middleware", "1")
						return next(ctx)
					}
				})
			}, httptest.NewRequest(http.MethodGet, "http://example.com"+tc.path, nil))

			if got.Status != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%q", got.Status, got.Body)
			}
			if got.Body != tc.want {
				t.Fatalf("body = %q, want %q", got.Body, tc.want)
			}
			if !ran {
				t.Fatal("the middleware did not run for this mount")
			}
			if got.Headers.Get("X-Middleware") != "1" {
				t.Fatal("the middleware's header did not reach the response")
			}
		})
	}

	// A layer that stops the chain must also stop a static mount: an
	// authorization layer in front of private assets is the point of covering it.
	t.Run("MiddlewareCanBlockStatic", func(t *testing.T) {
		got := r.serve(t, func(router httpx.Router) {
			router.Use(func(next httpx.Handler) httpx.Handler {
				return func(ctx httpx.Context) error {
					return ctx.Text(http.StatusForbidden, "denied")
				}
			})
			router.Static("/private", dir)
		}, httptest.NewRequest(http.MethodGet, "http://example.com/private/hello.txt", nil))

		if got.Status != http.StatusForbidden || strings.TrimSpace(got.Body) != "denied" {
			t.Fatalf("response = %d %q, want 403 %q", got.Status, got.Body, "denied")
		}
	})
}
