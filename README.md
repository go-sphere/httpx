# httpx

A framework-agnostic HTTP layer for Go: handlers, middleware and routes written
once against small interfaces, and `stdx`, a complete implementation over plain
`net/http`.

```sh
go get github.com/go-sphere/httpx
```

```go
engine := stdx.New(stdx.WithAddr(":8080"))
api := engine.Group("/api")
api.GET("/users/:id", func(ctx httpx.Context) error {
    if ctx.Param("id") == "0" {
        return httpx.NewNotFoundError("user not found")
    }
    return ctx.JSON(http.StatusOK, map[string]string{"id": ctx.Param("id")})
})
err := engine.Start() // blocks until engine.Stop(ctx)
```

| Package | What it is |
| --- | --- |
| `httpx` | The interfaces and the helpers every adapter shares. Imports only the standard library. |
| `httpx/stdx` | The adapter over `net/http`: the reference for the contract and the default engine of [sphere](https://github.com/go-sphere/sphere). |
| `httpx/httpxmock` | An in-memory `httpx.Context` for unit tests of handlers and middleware. |
| `httpx/httpxtest` | The conformance suite an adapter runs to certify itself. |

## Adapters

**`stdx`** is the adapter to use. What its route tree accepts is the route
grammar, and what it does is the contract. It is the standard library plus a
small route tree written for this contract, pulls in no framework, and serves
`Static`/`HandleStd`/std middleware with nothing to bridge; a 10-layer chain
costs ~35 ns with zero allocations.

Adapters over Gin, Echo, Fiber and Hertz (`ginx`, `echox`, `fiberx`, `hertzx`)
are modules of [`github.com/go-sphere/x`](https://github.com/go-sphere/x/blob/master/docs/httpx-adapters.md).
They run the same suite but are **not actively maintained** and have no releases.

### Moving from v0.1.0-rc.1 or earlier

`stdx` used to be a module of its own, and so did the framework adapters.

- `stdx`: the import path is unchanged. Remove the line
  `github.com/go-sphere/httpx/stdx` from `go.mod` when you update `httpx`;
  with both, the build fails with `ambiguous import`:

  ```sh
  go mod edit -droprequire=github.com/go-sphere/httpx/stdx
  go get github.com/go-sphere/httpx@<version>
  go mod tidy
  ```

- `ginx`, `echox`, `fiberx`, `hertzx`: replace `github.com/go-sphere/httpx/ginx`
  with `github.com/go-sphere/x/ginx` in imports, and so on. The versions published
  under the old path stay available but get no updates.

## Options

An adapter's `New` takes these options under the same names, so setup code is
portable:

| Option | Type | Notes |
| --- | --- | --- |
| `WithAddr(addr)` | `string` | The listen address. |
| `WithErrorHandler(h)` | `httpx.ErrorHandler` | Renders the errors handlers return. |
| `WithTrustedProxies(...)` | `...string` | The peers whose `X-Forwarded-For` `ClientIP` believes. Without it, or with an empty list, forwarding headers are ignored. |
| `WithMaxBodySize(n)` | `int64` | Request body limit; over it is a 413 through the error handler. `n <= 0` (default) adds none. `httpx.LimitBody(n)` is a middleware that sets a tighter limit on one group. |

`stdx` also takes `WithServer(*http.Server)` to bring your own server (one with
a `TLSConfig` is served over TLS), and
`stdx.FromStd` builds an `httpx.Context` from an ordinary handler's
request and response writer.

## Testing

Use `httpxmock` for a handler or middleware on its own. For a request through
routing and binding, serve it in process with a `stdx` engine and
`httpx.AsTestRequester`.

An adapter certifies itself with `httpxtest`, against a recorded contract rather
than against another adapter, by declaring its capabilities and an engine
factory:

```go
func TestConformance(t *testing.T) {
    httpxtest.Run(t, httpxtest.Suite{
        Name: "myadapter",
        Caps: httpxtest.Caps{NamedWildcard: true, Flusher: true},
        NewEngine: func(tb testing.TB, opts httpxtest.Options) httpx.Engine {
            return myadapter.New(
                myadapter.WithErrorHandler(opts.ErrorHandler),
                myadapter.WithMaxBodySize(opts.MaxBodySize),
            )
        },
        StdMiddleware: myadapter.AdaptStdMiddleware,
    })
}
```

The suite covers registration and routing, chain control flow, request bodies and
binders, forms and uploads, and the edges: repeated query and header keys,
unknown-length bodies, encoded paths, large bodies. Every capability declared in
`Caps` is also checked against what the adapter does. Response shape is pinned by
the golden contracts in `httpxtest/golden/`; see that directory's README for the
format.

## Streaming and Server-Sent Events

Every adapter implements the optional `Streamer` context capability.
Use `AsStreamer` when you need raw incremental output such as NDJSON:

```go
router.GET("/chunks", func(ctx httpx.Context) error {
    streamer, ok := httpx.AsStreamer(ctx)
    if !ok {
        return httpx.ErrStreamerNotSupported
    }
    return streamer.Stream(http.StatusOK, "application/x-ndjson", func(w io.Writer) error {
        for _, chunk := range chunks {
            if _, err := fmt.Fprintf(w, "%s\n", chunk); err != nil {
                return err // client gone; stop producing
            }
        }
        return nil
    })
})
```

Each write made by the stream callback is flushed to the client. The status line
and headers are sent before the callback runs, so a client such as an
`EventSource` sees the connection open while the handler still waits for its
first event. Once streaming starts, the response is committed, so callback
errors are for termination and cleanup; they cannot become a different HTTP
response.

`ServerSentEvents` is the framework-neutral SSE layer over `Streamer`:

```go
router.GET("/events", func(ctx httpx.Context) error {
    return httpx.ServerSentEvents(ctx, func(w *httpx.SSEWriter) error {
        if err := w.SendJSON("update", payload); err != nil {
            return err // client gone; stop producing
        }
        return w.Send(&httpx.SSEEvent{ID: "42", Event: "done", Data: "bye"})
    })
})
```

`SSEWriter` supports `Send`, `SendEvent`, `SendData`, `SendJSON`, and `Comment`. Each event
is encoded and flushed as one unit. `ServerSentEvents` sets
`Content-Type: text/event-stream`, `Cache-Control: no-cache`, and
`X-Accel-Buffering: no`; stop producing as soon as a send fails or the request
context is canceled.

`Flusher` (`AsFlusher`) is the optional interface for a handler that flushes on
its own. An in-process request through `httpx.TestRequester` returns the final
body; use a real connection to test incremental delivery or disconnects.

## Middleware

There is one middleware form. A `httpx.Middleware` receives the rest of the
chain and returns the handler that runs in its place:

```go
type Middleware func(next httpx.Handler) httpx.Handler

func RequestID(next httpx.Handler) httpx.Handler {
    return func(ctx httpx.Context) error {
        ctx.SetContext(withRequestID(ctx.Context()))
        return next(ctx)
    }
}

engine.Use(RequestID)              // engine scope
needAuth := api.Group("/", auth)   // group scope, in one call
```

`Use` is on both `httpx.Engine` and `httpx.Router` (through
`httpx.MiddlewareScope`), and `Group`'s variadic takes the same type.

Five things to know about:

- **Stopping the chain** is returning without calling `next` — after writing a
  response, or by returning an error for the adapter's error handler to render.
  There is no Abort to reason about and no layer index.
- **No per-request state.** The chain is composed into each route at
  registration: one call per layer, zero allocations, and no depth at which cost
  stops growing linearly.
- **What a chain covers.** Every registered route, `Static`, `StaticFS` and
  `HandleStd` included — a layer wraps a static mount and can block it. Plus,
  for an **engine-scope** chain only, the paths no route matched: the adapter's
  404/405 fallback composes the engine's own layers in front of the handler that
  renders the error, so an access log, a panic recovery layer or a CORS layer
  sees a request for `/nope` and may answer it instead. A **group's** layers
  never cover an unmatched path — a 404 belongs to no group.
- **A route's chain is resolved when the route is registered**, not when its
  scope was created, so `engine.Use` after a group exists still reaches the
  routes that group registers afterwards. Routes already registered keep the
  chain they were registered with — the rule every framework applies to its own
  `Use`, and what makes a registered route immutable.
- **An error from an inner layer is rendered at the route**, not at the layer
  that produced it, so a layer that logs the outcome should use the error
  returned by `next`, not only `Context.StatusCode`.

### Native middleware

`stdx` has no framework chain to hand a middleware to, and net/http has no
middleware type but the one `AdaptStdMiddleware` takes. The framework adapters
have `UseNative` for the middleware of their framework; see
[their README](https://github.com/go-sphere/x/blob/master/docs/httpx-adapters.md).

### Plain net/http middleware

`AdaptStdMiddleware(func(http.Handler) http.Handler) httpx.Middleware` mounts any
net/http middleware: context values (`ctx.Context()`), changes to the
`*http.Request`, response-writer wrapping and short-circuiting all propagate.

```go
router.Use(stdx.AdaptStdMiddleware(otelhttp.NewMiddleware("api")))
```

The route is matched before any middleware runs, on every adapter, so two kinds of
net/http middleware do not work this way:

- One that rewrites the path or method to change the route, such as chi's
  `StripSlashes`: the request keeps the route, or the 404, it already has. A `stdx`
  engine is an `http.Handler`, so wrap the engine itself and serve the result with
  your own `http.Server`: `middleware.StripSlashes(engine)`.
- One that needs the context of another router, such as chi's `CleanPath` and
  `GetHead`, which panic without chi's.

Two more things to know before you mount one that looks at the response:

- An error returned by the chain is rendered after the middleware has returned. An
  access log written for net/http records no status and no bytes for it, and
  compression leaves its body alone. A handler that renders its own errors is not
  affected.
- Compression has to leave partial responses alone. chi's `Compress` does not: a
  `Range` request for a file gets a `206` whose `Content-Range` does not describe
  the compressed body. Mount it on routes that do not serve files.

## Router Feature Detection

`httpx` exposes optional router capability detection through the
`RouterFeatureProvider` interface implemented by every `Router`.

```go
supports := router.SupportsRouterFeature(httpx.RouterFeatureNamedWildcard)
```

Currently supported router feature keys:

- `httpx.RouterFeatureNamedWildcard` - named wildcard params in route path patterns, e.g. `/*filepath`

Feature values are adapter declarations and can be extended in future versions.

## License

**httpx** is released under the MIT license. [See LICENSE](LICENSE) for details.
