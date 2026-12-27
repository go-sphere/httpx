# CLAUDE.md

Guidance for agents working in this repository. History lives in commits and
`CHANGELOG.md`; this file states current rules.

## Repository layout

One module, `github.com/go-sphere/httpx`, with one tag per release and **no
third-party dependency**; do not add one:

- `.`: framework-agnostic interfaces (`Context`, `Engine`, `Router`, `Binder`,
  `Responder`, `Error`) and shared helpers. This package **imports only the
  standard library**; keep it that way.
- `stdx/`: adapter over plain `net/http`, with its own router (`stdx/mux.go`).
  The complete implementation of the contract, the reference for the route
  grammar and every behaviour, and sphere's default engine.
- `internal/form/`: the decoder behind `BindQuery`, `BindForm`, `BindURI` and
  `BindHeader` of `stdx`. It covers what protobuf request fields need; nested
  structs, `a.b` and `a[0]` keys are left out on purpose.
- `httpxtest/`: the shared conformance suite every adapter runs
  (`httpxtest.Run`, from its `conformance_test.go`), with golden response
  contracts in `httpxtest/golden/`.
- `httpxmock/`: an in-memory `httpx.Context` for unit-testing handlers and
  middleware. Every method has a real body (no embedded interface); `Bind*`
  return `ErrBindUnsupported`.

The adapters over Gin, Echo, Fiber and Hertz are the modules `ginx`, `echox`,
`fiberx` and `hertzx` of `github.com/go-sphere/x`; the cross-adapter tests and the
benchmarks are in `conformance` there. They are not actively maintained and never
hold back a change here: they stay on the `httpx` release they require until
somebody moves them. They remain users of the exported API, though, and of
`httpxtest`. Adding a method to a root interface
breaks them and every third-party adapter, so prefer an optional interface.

## Commands

```bash
make build         # compile every package (CI)
make test          # run the tests (CI)
make tidy-check    # module hygiene (CI)
make lint          # fmt check, vet, golangci-lint, nilaway
make check         # tidy-check + lint + test + race tests (local gate)
make api-compat    # compare the public API with the last tag
make golden        # rewrite the goldens from stdx, then verify
go test -run TestConformance -v ./stdx   # the shared suite
```

`make tag` and `make tag-delete` push or delete remote tags; run them only when
asked.

## How to change behaviour

1. Change the root interface or helper first.
2. Implement it in `stdx`, and in `httpxmock` where a handler can see it.
3. Add a case to `httpxtest`, not only a test in `stdx`, so that every adapter
   is held to it. A property a framework may be unable to offer needs a `Caps`
   flag. What needs a real connection (delivery timing, shutdown, dropped
   connections) goes in `stdx/listener*_test.go`.

`make golden` records what `stdx` answers, and no second adapter disagrees with
a mistake: read the golden diff as a change of the contract. Goldens cover
response shape only; control flow (middleware order, allocations, lifecycle,
streaming timing) is asserted inline.

## Contracts

### Context

`httpx.Context` = `Request` (`RequestInfo` + `BodyAccess` + `FormAccess`) + `Responder` + `Binder` + `StateStore` + `ResponseInfo` +
`Context()`/`SetContext()`. It has **no `Next()`**; middleware receives `next`.
Each sub-interface's godoc defines side-effect rules (e.g. `RequestInfo` must
not consume the body); keep them in every adapter.

- `BodyRaw` returns a slice the caller owns. `BodyReader` and the native context are the zero-copy paths.
- `StateStore` values do **not** propagate through `Context()`; use
  `SetContext(context.WithValue(...))` for values that must cross into
  goroutines or a mounted net/http handler. `StateStore` is per request: never
  guard it with a package-level lock.
- `Bind*` **decode only and never validate**; a `binding` tag means nothing to
  httpx. `BindQuery`, `BindForm`, `BindURI`, and `BindHeader` bind only struct
  fields carrying an explicit matching tag (`query`, `form`, `uri`, `header`),
  recursing into embedded anonymous structs and supporting `*map[string]string`
  and `*map[string][]string`, while ignoring untagged or differently-tagged
  fields. Decode failures go through `WrapBindError` (400; 413 for a
  `*http.MaxBytesError`).

### Route grammar

Promised shapes: static segments, `:name` filling one segment, and one `*name`
wildcard as the final segment (`httpx.ValidateWildcardPath` panics otherwise).
Anything else, e.g. a custom-method suffix like `/v1/reports:generate`, has
**no restriction and no promise**: the frameworks disagree and cannot be made
to agree. Do not add a validator, a `RouterFeature`, a registration panic, or a
conformance case for such shapes.

Matching follows `stdx`: a path matches exactly as received after decoding
(case sensitive, a literal `+` stays `+`, and a trailing-slash variant returns
404),
a static segment beats a parameter and a parameter beats a wildcard regardless of
registration order, duplicate `(method, equivalent route shape)` registrations
panic at registration time (routes that only share a position may name its
parameter differently, unless the framework's router cannot;
`Caps.MixedParamNames`), a name used twice in one route panics, and neither `HEAD` nor `OPTIONS`
is auto-answered without an explicit route (`405` without advertising the
unregistered method in `Allow`).

Adapters without named wildcards normalize `/*name` at
registration so `Param(name)` works (`FixWildcardPathIfNeed`,
`WildcardParamName`).

### Responses

A committed response follows net/http exactly. Once a body-writing `Responder`
method sends the header, status and headers freeze: a later `Status`,
`SetHeader`, `SetCookie` or Content-Type is dropped, later body bytes append,
and none of it is an error. `Status` alone does not commit; every body-writing
method does, even with an empty body.

- stdx inherits this from its `http.ResponseWriter`; an adapter whose framework
  buffers the response has to apply the rule itself.
- `Committed()` reports whether the header has been written. There is no
  `Caps` flag for it; every adapter must agree.
- `JSON` uses the **framework's encoder** where there is one. An encode error commits nothing; 1xx/204/304 write
  no body.

Optional capabilities are separate interfaces probed by helpers:
`AsNativeContext[T]`, `MountStd`, `AsTestRequester`, `AsFlusher` (a writer that
cannot flush is a no-op, never an error), `AsStreamer`,
`AsResponseHeaderEditor` (append to and read response headers),
`AsBodyLimiter` (behind the `LimitBody` middleware; tightens `WithMaxBodySize`
on one scope, never raises it), and
`RouterFeatureProvider`. `ServerSentEvents` (`sse.go`) builds SSE on
`Streamer`. `File` serves regular files only, through `httpx.ServeFile` or after
`httpx.CheckServeFile`, so a directory, FIFO, or missing path is a 404 error
without blocking.

### Errors

- `httpx.Error` = `StatusError` + `CodeError` + `MessageError`; the concrete type
  is unexported, so constructors return the interface.
- `ParseError` returns an empty message when the error has none. It is the
  default parser in `sphere/httpz`, so it must never fall back to `err.Error()`.
  Code that renders an error calls `RenderError` or `ClassifyError`, which
  substitute `http.StatusText`.
- Every adapter takes `WithErrorHandler(httpx.ErrorHandler)`; that is the
  portable option. Its `DefaultErrorHandler` is in its native shape, so they are
  not interchangeable.
- `DefaultErrorHandler` sets the JSON Content-Type before `JSON`, which keeps a
  type already set: the abandoned response's must not label the error body.
  `JSON`, `Text` and `Bytes` drop a Content-Length set earlier, except on HEAD.
- `FormFile` and `MultipartForm` report failures through `WrapBindError`.
- A committed response is never overwritten by an error body. The error still
  returns up the chain, so outer layers see it.

### Middleware

One form: `Middleware = func(next Handler) Handler`, registered with `Use` on
`Router`/`Engine` and composed into each route at registration
(`MiddlewareChain`). A layer stops the chain by not calling `next`; an inner
error is rendered at the route, not at the failing layer.

- A `Group` references its parent chain, so a later `engine.Use` reaches routes
  the group registers afterwards. Routes already registered keep their chain.
- An engine-scope chain also covers unmatched paths (404/405), through
  `MiddlewareFallback`. A group chain never does. Unmatched paths report an
  empty `FullPath()`.
- `Static`/`StaticFS`/`HandleStd` register through `Handle`, so middleware
  covers them.
- stdx has **no `UseNative`**, the framework adapters' hook for a middleware of
  their framework: its `AdaptStdMiddleware` is the native form.
- `AdaptStdMiddleware` mounts `func(http.Handler) http.Handler` on every
  adapter. On stdx the chain below it runs on its own context, so one that
  outlives the middleware (`http.TimeoutHandler`) is safe.

### Adapter shape

Each adapter has:

- `engine.go`: Config, Option, New, Start, Stop, IsRunning.
- `router.go`: the router wrapper, composing middleware and routing errors to
  the error handler.
- `context.go`: the `Context` implementation.
- `std_middleware.go`.
- A binding file where the native binder falls short.

Shared options:

- `WithAddr`.
- `WithTrustedProxies`: an empty list ignores forwarding headers, as does an
  adapter-built engine without the option. `WithEngine` keeps the caller's policy.
- `WithErrorHandler`.
- `WithMaxBodySize(n)`: checked per route before the httpx chain runs
  (`httpx.LimitRequestBody` on net/http); an
  oversized body is a `*http.MaxBytesError`, which classifies as 413.
- `From<Framework>` builds a `Context` from a native one. `FromStd` has no
  engine, so `FullPath` and `Param` are empty.

### Engine lifecycle

- `Start` blocks, `Stop(ctx)` shuts down gracefully, and `IsRunning` is an
  atomic flag.
- Engines are single-use: `Start` after `Stop` returns `httpx.ErrEngineClosed`.
- `Stop` before `Start` returns nil, and `Start` returns nil once `Stop` has
  ended it.
- The root `Start`/`Close` helpers drive a plain `*http.Server`; servers created
  by an adapter over net/http default `ReadHeaderTimeout` (10s) and
  `IdleTimeout` (120s).
