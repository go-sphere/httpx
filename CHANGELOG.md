# Changelog

## Unreleased

### One module

- `stdx` is now a package of `github.com/go-sphere/httpx` instead of a module of
  its own. Its import path is unchanged; for the API see `stdx` under Changed.
  **Remove
  `github.com/go-sphere/httpx/stdx` from `go.mod` when updating `httpx`**; a
  `go.mod` with both fails to build with `ambiguous import`. The module has no
  third-party dependency.

  Before:

  ```
  require (
      github.com/go-sphere/httpx v0.1.0-rc.1
      github.com/go-sphere/httpx/stdx v0.1.0-rc.1
  )
  ```

  After:

  ```
  require github.com/go-sphere/httpx <this version>
  ```

- `ginx`, `echox`, `fiberx` and `hertzx` moved to `github.com/go-sphere/x`, each
  still a module of its own, with the cross-adapter tests and the benchmarks.
  They are no longer actively maintained and get no tags; change the import
  `github.com/go-sphere/httpx/ginx` to `github.com/go-sphere/x/ginx`. The
  versions published under the old paths stay available.

### Added

- `httpx.ServeContent(ctx, contentType, size, r)`: answers GET and HEAD for
  content read from an `io.ReadSeeker` with single-range support (206 with
  `Content-Range`, 416 beyond the content), the portable counterpart of
  `http.ServeContent` for content that is not a named file. It is built from
  `Context` methods only, so no interface changed and every adapter gets it.
  A multi-range, malformed or `If-Range` request is served whole, and HEAD
  answers the headers without reading the content. `httpxtest` pins it on all
  five adapters (`Content`).
- `httpx.LimitBody(n)`: a middleware that limits request bodies on one scope, so
  that JSON routes can be held to 1 MiB on an engine whose `WithMaxBodySize` has
  to admit large uploads. It tightens the engine limit and cannot raise it. It
  works through the new optional interface `httpx.BodyLimiter`, which all five
  adapters and `httpxmock` implement; a third-party `Context` without it fails
  the request instead of serving it unlimited. `httpxtest` pins it (`LimitBody`).
- `httpxtest.Caps.MixedParamNames`: whether routes sharing a position may name
  its parameter differently; see below. A third-party adapter whose router
  allows it has to declare it.

### Changed

- `stdx` decodes query, form, URI and header values itself instead of with
  `github.com/go-playground/form`. Strings, numbers, bools, `time.Time`,
  pointers, slices filled by a repeated key, and embedded structs bind as
  before. What differs:

  | Before | After |
  |---|---|
  | A nested struct field was filled from `a.b=1` | Such a field fails the bind; send JSON, or flatten the fields |
  | `tags[0]=a` filled a slice, and `m[k]=v` a map field | Brackets are part of the name, so the key is unknown and ignored. Repeat the key: `tags=a&tags=b`. A map field fails the bind |
  | An array, `any` or pointer-to-slice field was bound | Such a field fails the bind; use a slice, or the concrete type |
  | Other field types, such as `*multipart.FileHeader`, were skipped | Such a field fails the bind; remove its tag and read the file with `FormFile` |
  | `[]byte` read each value as one number | `[]byte` holds the text of the first value, `[][]byte` one per value |
  | A key with an unbalanced bracket (`a[=1`) was a 400 | It is an unknown key and ignored |

  A field that cannot be bound fails `BindForm` and `BindHeader` on every
  request, and `BindQuery` and `BindURI` on every one that has a value to bind,
  not only when its key is sent.
- `stdx.New` returns `*stdx.Engine` instead of `httpx.Engine`, so the engine is
  an `http.Handler` without a type assertion. An assertion on the result no
  longer compiles; drop it. A variable that has to hold another adapter's engine
  too needs its type written out: `var engine httpx.Engine = stdx.New()`.

  Before: `stdx.New().(http.Handler).ServeHTTP(w, r)`

  After: `stdx.New().ServeHTTP(w, r)`

- `stdx`: a server given to `WithServer` with a `TLSConfig` is served over TLS.
  The configuration used to be ignored and the server answered plain HTTP. The
  certificate has to come from the `TLSConfig`; without one `Start` returns an
  error.
- `stdx`: a route that uses one parameter name twice, such as
  `/orgs/:id/users/:id`, panics at registration, also when a group prefix holds
  the first. `Param` returned the first value while `Params` and `BindURI` took
  the last, so a check on one and a lookup by the other could mean different
  resources. Rename one of the two. `httpxtest` pins it
  (`Router/DuplicateRoutePanics`).
- `ginx` and `hertzx`: `ClientIP` on an engine the adapter creates ignores
  `X-Forwarded-For` and `X-Real-IP` unless `WithTrustedProxies` is given, as on
  `stdx`, `echox` and `fiberx`. Before, any client could choose the address that
  rate limits and logs saw. **Behind a reverse proxy, pass
  `WithTrustedProxies` with the proxy's address**; without it every request now
  reports the proxy. An engine passed through `WithEngine` keeps its own policy.
- `stdx`: `ClientIP` reports an address taken from `X-Forwarded-For` in canonical
  form: `::ffff:1.2.3.4` as `1.2.3.4`, and `2001:DB8::1` as `2001:db8::1`. It used
  to return the header's own spelling, so logs and rate limits could take one
  client for several. Stored addresses that are compared with it may need the same
  treatment.
- `stdx`: routes that share a position may name its parameter or wildcard
  differently, as `GET /orgs/:id` and `GET /orgs/:org_id/members` do; it used to
  panic at registration. Each handler reads the names of its own pattern. Two
  routes for one method that no request can tell apart still panic. `echox`,
  `fiberx` and `hertzx` already behaved this way; `ginx` still panics, a limit of
  gin's router.
- `FormFile` and `MultipartForm` return their errors through `WrapBindError` on
  every adapter and in `httpxmock`: a missing file or a body that is not a
  multipart form answers 400 (413 over the body limit) when the handler returns
  the error, where it answered 500. `errors.Is(err, http.ErrMissingFile)` still
  works on the net/http adapters.
- `JSON`, `Text` and `Bytes` on `stdx`, `ginx` and `echox` drop a
  `Content-Length` set earlier, except on a HEAD request. They know the length
  they write, and a stale one made net/http cut the response.

### Removed

- `(*MiddlewareChain).ComposeOwn`, deprecated since v0.0.7. Use
  `NewMiddlewareFallback`, or `ComposeMiddleware(h, chain.Own())`.

### Fixed

- `stdx`: binding into a `*map[string]string` or `*map[string][]string` left it
  empty, without an error, unless the keys were written `[name]`. It receives
  every key now. `httpxtest` pins it (`BindIntoMap`).
- `stdx`: a proxy that connects from a link-local address (`fe80::1%eth0`) is
  trusted when `WithTrustedProxies` covers it. The zone kept the address from ever
  matching, so `X-Forwarded-For` was ignored.
- `stdx`: a short form key such as `l[0].t[9999]` allocated a slice of that length,
  so with nested slices a 25 KB body allocated 160 MB. Memory is now
  proportional to the input.
- `ServeContent`: when seeking to the start of a range fails, the 500 response no
  longer carries the `Content-Range` of the range it could not send.
- `fiberx`: a panic with `http.ErrAbortHandler` closes the connection without an
  answer, as on the other four adapters. It ended the whole process, also behind
  a recovery middleware, because those pass this value on by convention. The
  meaning is now part of the `Handler` contract, and `conformance` pins it on
  all five adapters.
- A net/http middleware that answers while the chain below it is still running,
  such as `http.TimeoutHandler` behind `AdaptStdMiddleware`, let the late
  handler use a context the framework had handed to another request, mixing
  responses between clients. `stdx` was not affected. `ginx` now runs the chain
  on a copy of the `*gin.Context` and carries its request, keys, errors and
  status back when it finished first; a native `Abort` or `SetSameSite` made on
  one side of the middleware is no longer seen on the other. `echox`, `fiberx`
  and `hertzx` wait for the chain before returning; there such a middleware is
  documented as unsupported.
- `echox`: a parameter at the end of a pattern matched the rest of the path, so
  `/users/:id` answered `/users/1/posts` with `id = "1/posts"`; it is 404 now.
  `echox` and `ginx`: an empty segment no longer matches a parameter
  (`/users//posts` on `/users/:id/posts`).
- `ginx`: a layer that covers unmatched paths no longer sees parameters gin left
  over from a route it tried.
- An error rendered after the handler had set a `Content-Type` kept it, so a
  JSON error body could be labelled `text/csv`. `httpx.DefaultErrorHandler` and
  the adapters' default handlers set the JSON type. A custom error handler that
  renders with `JSON` should do the same.
- `stdx`: temporary files of a multipart form parsed below `AdaptStdMiddleware`
  are removed when the handler panics.
- `hertzx`: `Engine.Do` reports the length of the body it returns rather than a
  `Content-Length` the handler had set.

- `hertzx`: a handler mounted with `HandleStd` or wrapped by
  `AdaptStdMiddleware` now gets a request whose `RequestURI` is the request
  target, as every other adapter provides. It was empty, which crashed
  net/http code that reads it (`swaggo/http-swagger` indexes a match of it).
  `httpxtest` pins it for all adapters (`StdBridge/HandleStdSeesRequestURI`).
- `LimitRequestBody` (so `WithMaxBodySize` on `stdx`, `ginx` and `echox`): a
  client streaming a body far over the limit read a connection reset instead of
  the 413 on Go 1.26, because a refused request's body was wrapped in
  `http.MaxBytesReader`, which hid it from net/http's decision to half-close
  and linger before closing. A refused request (declared `Content-Length`
  above the limit) now keeps the body it arrived with; the answer is still sent
  at once with `Connection: close` and the body is still not read. The caller
  must not read the body of a refused request.

## v0.0.7 (2026-11-19)

### Breaking changes

- **Breaking** `stdx`, `ginx`, `echox`: a server the adapter creates (the
  default, or `WithAddr`) now has `ReadHeaderTimeout` (10 s; exported as
  `DefaultReadHeaderTimeout` in `stdx`, `ginx`, and `echox`) and `IdleTimeout`
  (120 s; exported as `DefaultIdleTimeout` in `stdx`, `ginx`, and `echox`), so
  a client that sends its headers slowly or leaves a keep-alive connection idle
  no longer holds it forever. No whole-request read or write timeout is set. A
  server supplied with `WithServer` is unchanged.

- **Breaking** behaviour on every adapter, aligning them on one contract:
  - `BindForm` binds the form body only (urlencoded and multipart fields);
    URL query values are `BindQuery`'s. ginx, echox and hertzx used to bind
    query values too. hertzx decodes the body with go-playground/form, so
    `*multipart.FileHeader` fields are no longer filled by `BindForm`; use
    `FormFile`.
  - A Content-Type set with `SetHeader` before a write is replaced by `Text`,
    `Bytes` and `DataFromReader` (with a type), and kept by `JSON`, so a
    handler can answer `application/problem+json`. `DataFromReader` with an
    empty type leaves the header alone (echox used to label it text/plain).
  - After the response is committed, `SetHeader`, `SetCookie` and the
    Content-Type of a later write no longer change what
    `ResponseHeaderValues` reports, which is now the response as sent.
    fiberx and hertzx no longer report the framework's default Content-Type
    when nothing set one; fiberx's `NewConfig` sets
    `DisableDefaultContentType`.
  - `DataFromReader` with 1xx/204/304 commits the status, closes the reader
    unread and returns nil, like `Text`, `Bytes` and `JSON`.
  - `Stream` sends the status line and headers before its callback runs.
  - `WithErrorHandler(nil)` is ignored on every adapter: the handler
    configured before it stays (echox and stdx used to reset to the
    default). ginx's and hertzx's `WithNativeErrorHandler(nil)` are ignored too.
  - `BindQuery`, `BindForm`, `BindURI`, and `BindHeader` bind only struct
    fields carrying an explicit matching tag (`query`, `form`, `uri`,
    `header`), recursing into embedded anonymous structs and preserving
    `*map[string]string` and `*map[string][]string`; untagged or `json`-only
    fields are left untouched.
  - Trailing-slash variants of registered routes now return `404` on `ginx`
    and `hertzx` too (`RedirectTrailingSlash = false`), matching `stdx`,
    `echox`, and `fiberx` and preventing `Location` reflection of
    `X-Forwarded-Prefix`.
  - Duplicate route registrations for the same method and equivalent path shape
    now panic on `echox` and `fiberx` too, matching `stdx`, `ginx`, and
    `hertzx`.
- **Breaking** `echox`:
  - Upgraded `github.com/labstack/echo/v4` to `v4.16.5`, which defaults to
    using the connection peer IP when `Echo.IPExtractor` is nil instead of
    trusting forwarding headers from every peer; configure
    `WithTrustedProxies` when running behind a reverse proxy.
  - Unregistered `OPTIONS` requests on matched paths now pass through
    engine-scope `Use` middleware and render `405` via the configured error
    handler instead of Echo's automatic `204` (`UseNative` middleware such as
    CORS still runs and may intercept first).
  - Route errors are always rendered inside the route, at the end of the
    composed chain, as on ginx and with `WithErrorHandler`. With the default
    configuration an echo middleware registered with `UseNative` now gets nil
    back from `next` and reads the rendered status from the response, instead
    of receiving the error. An `HTTPErrorHandler` set on the echo instance
    after `New` renders route errors too.
- **Breaking** `fiberx`: `BodyReader` and `Bind*` read the raw request body:
  a gzip body is no longer decompressed (no other adapter did), and an unknown
  `Content-Encoding` no longer writes a 415 into the response. `BindJSON` uses
  the app's `JSONDecoder`. Multipart parsing still goes through fasthttp.
- **Breaking** `httpxtest`: `Scenario.BenchmarkOnly` is removed (a response
  too large to review is recorded as a json-sha256 digest instead; see
  `httpxtest/golden`).
- **Breaking** for third-party adapters run through `httpxtest`: the new cases
  below pin contracts an adapter may not meet yet.

### Added

- Support levels, stated in the README and every package's documentation:
  `stdx` is the reference implementation and sphere's default engine, `ginx`
  is production-ready and implements every interface, `echox` is
  experimental, and `fiberx` and `hertzx` are incomplete reference adapters
  not meant for production.
- `httpxtest` cases. `Regression/JSONMarshalErrorKeepsStatus`,
  `Contract/StdMiddlewareCallsNextTwice`,
  `RouteFallback/EngineMiddlewareReplacesNotFoundError`,
  `ContextBoundary/ValueReachesErrorHandler`,
  `Response/FileUnreadableIsForbidden`, `Response/FileKeepsRequestURL`,
  `Response/BodylessStatusDropsBody`, `Response/SetHeaderEmptyValueIsSent`,
  `Response/RedirectKeepsEveryValidCode`, `Request/BindFormIgnoresQuery`,
  `Request/BindExplicitTagsOnlyAndNoCrossSourceOverwrite`,
  `RouteFallback/OptionsWithoutRouteIsNotAllowed`,
  `Router/DuplicateRoutePanics`, the `Headers` group (Content-Type precedence,
  unset and post-commit headers) and the `StdBridge` group (HandleStd and
  `AdaptStdMiddleware` against the response the chain built). Every
  `TestRequester` response must also carry a net/http status line ("200 OK").
- `(*SSEWriter).SendEvent` for emitting named or default SSE events with a
  guaranteed `data:` line (even when the payload is empty).
- `(*ginx.Engine).ServeHTTP` and `(*echox.Engine).ServeHTTP`, implementing
  `http.Handler`, along with exported `DefaultReadHeaderTimeout` and
  `DefaultIdleTimeout` constants matching `stdx`.
- Unpublished `benchmarks/go.mod` excluding `benchmarks/` from published root
  module archives.
- Each adapter runs the shared suite from its own module
  (`<adapter>/conformance_test.go`); `make golden` records and verifies there.
- `LICENSE` (MIT), which the README already referred to.

### Changed

- Error responses are cheaper: `ParseError`/`ClassifyError` no longer
  allocate (about 340 ns and 7 allocations down to under 50 ns and none), and
  stdx's `DefaultErrorHandler` writes the error body without reflection,
  byte-identical to `encoding/json`. A stdx 404 costs about 105 ns and no
  allocation, down from about 590 ns and 3.
- `httpx.CheckServeFile` also opens the file, so an unreadable file is a 403
  on every adapter instead of the framework's 404 on fiberx and hertzx.
- hertzx `Stop` waits for in-flight requests until its context is done (hertz
  capped the wait at `ExitWaitTimeout`, 5 s by default); the standard
  transport's own 30 s cap remains.
- `httpxmock` counts `Committed` and `ResponseHeaderValues` in `CallCount`.
- `httpxtest`: duplicate cases are removed (their unique assertions folded
  into the cases kept), the `ReleaseRegression` group is gone, and `Run` ends
  with a `GoldenFilesInUse` check that fails on a golden file no case uses.
  The `StandardContext` contract no longer pins `Done`/`Deadline`, which
  depend on how the request was built.
- `(*SSEWriter).SendData("")` now emits `"data: \n\n"` (delegating to
  `SendEvent("", data)`) so `EventSource` clients dispatch empty-data messages;
  `Send(&SSEEvent{...})` is unchanged.
- Deprecated `(*MiddlewareChain).ComposeOwn` in favor of
  `NewMiddlewareFallback` or `ComposeMiddleware` with `MiddlewareChain.Own`.
- `conformance`: every real-listener and stress test runs on all five
  adapters (stdx was missing from several); legacy
  `conformance/performance_benchmark_test.go` (`make bench` / `make bench-5x`)
  is removed in favor of `BenchmarkAdapter`, `BenchmarkSuite`, and
  `BenchmarkNative`; weak lifecycle tests covered by
  `TestEngineLifecycleErrorsConformance` are removed; stdx-only regressions
  moved to `stdx`.
- `make api-compat` compares against the latest released tag (override with
  `API_BASELINE`), includes `stdx`, and checks against
  `compat/api-incompatibilities.txt`.
- `benchmarks/report.py` derives the network section's conclusion from the
  run and reads framework versions from the compiled binary;
  `benchmarks/network.py` writes under `results/latest/` by default.

### Fixed

- ginx, echox and stdx: the temporary files of a multipart upload larger than
  the in-memory budget (32 MiB) are removed after the request even when a
  layer called `SetContext` before the form was parsed. net/http only removes
  them for the request it served, so they were left on disk.
- fiberx and hertzx: a `Stop` right after `Start` no longer leaves the server
  serving with `Start` never returning and `IsRunning` reporting false.
- A failed `JSON` encode no longer leaves the requested status behind on
  echox, fiberx and stdx.
- stdx `AdaptStdMiddleware` no longer hangs when the net/http middleware calls
  `next` more than once.
- stdx and echox recognize a multipart body whatever the case of its media
  type (hertzx matches it case-sensitively, as hertz does).
- net/http bridges (`HandleStd`, `AdaptStdMiddleware`): a mounted handler or
  middleware sees the headers the chain set, its `Header().Set` replaces and
  `Del` deletes; a write into a committed response appends (fiberx, hertzx);
  a middleware that stops the chain without writing leaves an outer error to
  be rendered (ginx, fiberx, hertzx); `WriteHeader` alone commits (ginx); the
  hertzx writer implements `http.Flusher` and passes a streamed body through
  instead of buffering it.
- echox: an engine-scope layer that replaces the 404/405 error has its error
  rendered; an `echo.ErrNotFound` returned by a route (or by `File`) is no
  longer mistaken for an unmatched path; `Text` and `Bytes` with 1xx/204/304
  succeed without a body; `File` goes through `httpx.ServeFile`; each method
  keeps its own named-wildcard name (GET `/files/*a` and POST `/files/*b`).
- hertzx: `File` leaves the request URI alone and serves names containing
  `#`, `?` or `%`; `Redirect(300)` sends 300 rather than 302; the error
  handler receives the context set with `SetContext`; `Flush` sends the
  status line and headers before any body; `Do` reports a "200 OK" status
  line; a committing write no longer allocates hertz's key map.
- fiberx: `BindJSON` returns `httpx.WrapBindError(io.EOF)` on an empty body,
  matching the other adapters; `File` serves names containing `#`, `?` or `%`;
  `Bind*` no longer runs a `StructValidator` configured on an app passed through
  `WithEngine`; `ClientIP` no longer returns a view of pooled request memory;
  `Do` has no 1 s timeout; `HandleStd`/`Static` follow the post-commit rules.
- ginx: `Text` and `Bytes` return write errors instead of recording them in
  gin's error list.
- ginx and hertzx: `SetHeader(key, "")` sends an empty header instead of
  deleting it.
- Core & `httpxmock`: `StaticFileHandler` guards `fsys == nil`, enforces
  exact prefix boundaries (`/assets/*` no longer matches `/assets` or
  `/assets2/`), and verifies regular files on open (`CheckServeFile`);
  `LimitRequestBody` only sends `Connection: close` on HTTP/1.x (`ProtoMajor < 2`);
  `WrapBindError` preserves partial `StatusError`/`CodeError`/`MessageError`;
  `Close` reports listener close failures even after shutdown context expiry;
  `MiddlewareFallback.Handler` initialization is lock-free race-safe; `SSEWriter`
  reuses its encoder and checks short writes; `httpxmock` initializes nil request
  headers cleanly and isolates multipart/body/stream captures.
- Adapter parity & safety: `stdx`, `ginx`, `echox`, `fiberx`, and `hertzx`
  reject nil/non-pointer `Bind*` targets with 400 and isolate `BindForm`/multipart
  parsing from malformed query strings; `ginx.WithTrustedProxies` normalizes
  IPv4-mapped IPv6 CIDRs via `cidr.String()`; `ginx` recovers gin's validator
  panics on nil pointer fields; `fiberx` clones fasthttp-backed map bindings
  (`BindQuery`/`BindForm`/`BindHeader`) and honors `StrictRouting`/`CaseSensitive`
  in `routeOrder`; `hertzx.File` delegates to `httpx.ServeFile` (eliminating
  `.hertz.gz` sidecar writes and file caching), `Start()` converts netpoll bind
  panics into errors, and `Flush`/`Stream` align on 1xx/204/304.

## v0.0.6 (2026-10-08)

### Breaking changes

- **Breaking** for third-party adapters run through `httpxtest`: new cases
  pin contracts an adapter may not meet yet, and fail until it does. The
  `BodyLimit` group requires the adapter to wire `Options.MaxBodySize` to its
  own body limit; `Router/StaticBeatsParamRegardlessOfOrder`,
  `Router/ExactPathMatch`, `RouteFallback/HeadWithoutRouteIsNotAllowed`,
  `RequestEdges/PlusInPathParam`, `RequestEdges/EncodedStaticSegment`,
  `Response/FileRefusesDirectoryAndMissingPath`,
  `Response/FileIgnoresIndexHTMLRequestPath` and the 304/305/306 subtests of
  `Regression/InvalidRedirectCode` require the routing, `File` and `Redirect`
  behaviour described below. New `Caps.RawPathRouting` declares an engine
  that matches routes against the still-encoded path (a caller-built fiber
  app with UnescapePath off).
- **Breaking** `fiberx`: an engine built by the adapter now routes
  like stdx and the other adapters: case sensitive (`/ADMIN` no longer matches
  `/admin`), strict about trailing slashes (`/users/1/` no longer matches
  `/users/:id`), and a GET route no longer answers HEAD (405, and `Allow` no
  longer lists HEAD). `NewConfig` sets `CaseSensitive`, `StrictRouting` and
  `DisableHeadAutoRegister`; an app passed through `WithEngine` keeps its own
  settings.
- **Breaking** `fiberx`: route precedence no longer depends on
  registration order: `/users/new` beats `/users/:id` registered before it,
  and a parameter beats a wildcard. A route that would have to move across a
  `UseNative` middleware (or anything registered on the fiber app directly)
  whose path could match it now panics at registration.

### Added

- `WithMaxBodySize(n int64)` on all five adapters: a request body over `n`
  bytes on a route registered through the adapter is answered 413 through the
  configured error handler, before the route's httpx middleware runs (a body
  of unknown length on ginx/echox/stdx fails the read that passes `n`
  instead). The default adds no limit; fiberx and hertzx keep their
  framework's own limit (4 MiB), raised to `n` when `n` is larger (on fiberx
  only for an app the adapter builds). Root helper `httpx.LimitRequestBody`
  and `httpxtest.Options.MaxBodySize`.
- `httpx.ResponseHeaderEditor` / `httpx.AsResponseHeaderEditor`: an optional
  capability, implemented by all five adapters and `httpxmock`, to append to a
  response header (`AddHeader`, e.g. `Vary`) and read back its values
  (`ResponseHeaderValues`). httpxtest case
  `Response/ResponseHeaderEditorAppends`.
- `httpx.CheckServeFile`, the check every `File` implementation runs first,
  and `httpx.ServeFile`, a `File` for adapters writing through a net/http
  `ResponseWriter` (used by ginx, stdx and `httpxmock`).

### Changed

- **Behaviour change** `File` on every adapter (and `httpxmock`) serves
  regular files only. A missing path or a directory writes nothing and returns
  a 404 `httpx.Error` rendered by the error handler: hertzx no longer returns
  an HTML directory listing naming the server path, fiberx no longer
  redirects to the directory's absolute server path, ginx/stdx no longer
  write net/http's plain-text 404 (or list or redirect a directory) while
  returning nil, and echox no longer serves a directory's `index.html` or
  reports a missing file as 500. ginx and stdx serve through
  `http.ServeContent`, so a request URL ending in `/index.html` is no longer
  redirected to `./` nor one containing `..` rejected, as on the other
  adapters.
- **Behaviour change** `ParseError` (and so `ClassifyError`/`RenderError`)
  classifies an error carrying no status whose chain holds a
  `*http.MaxBytesError` as 413 instead of 500.
- **Behaviour change** `ValidRedirectCode`, and so `Redirect` on every
  adapter and `httpxmock`, accepts only 300, 301, 302, 303, 307 and 308: 304,
  305 and 306 now return an error and write nothing instead of sending a
  `Location` the client never follows. httpxtest case
  `Regression/InvalidRedirectCode` covers them.

### Fixed

- `WrapBindError` reports a `*http.MaxBytesError` (request body over its
  limit) as 413 instead of 400.
- `fiberx`: a literal `+` in the path is no longer decoded to a space in
  `Param`, `Params` and `BindURI` (`/u/+8613800` gave `" 8613800"`); route
  parameters now decode like `url.PathUnescape`, as on the other adapters.
- `fiberx`: `AdaptStdMiddleware` no longer buffers a streamed response
  (`Stream`, SSE, `DataFromReader` with a body stream) until it ends; the
  stream is passed through with the headers the middleware set before
  calling next, except `Content-Length` and `Content-Encoding`, which would
  not describe a body that bypasses the middleware's writer.
- `hertzx`: `BodyReader` returned an empty body on a real server, which
  buffers the request instead of streaming it; `Engine.Do` now delivers the
  body the same way, so in-process tests see what production sees.
- `ginx`, `hertzx`, `fiberx`: an engine-scope layer that committed a response
  for an unmatched path (404/405) and still returned the error no longer gets a
  second error document appended (gin, hertz) or its response replaced (fiber).
- `hertzx`, `fiberx`: `Stream` on a committed response follows the post-commit
  rule: status and Content-Type stay frozen and the streamed bytes follow the
  body already written (fiber dropped that body; hertz rewrote the header).
- `ginx`: `DataFromReader` commits even when the reader is empty, and returns
  the copy error for a known size too (gin recorded it in `c.Errors` only).
- `echox`: `JSON` with 1xx/204/304 writes no body, so it no longer returns
  `http.ErrBodyNotAllowed` on a real server.
- `hertzx`: headers an `AdaptStdMiddleware` layer set before calling next,
  except `Content-Length` and `Content-Encoding`, reach the client on a
  streamed response (`Stream`, `Flush`, SSE) for the keys the handler did not
  set, so the stream keeps its own `Content-Type`, and what the layer writes
  after the stream started is dropped instead of appended to it.

## v0.0.5

The first release of `stdx`, and the release where the five adapters stopped
disagreeing. Thirteen planned changes plus eight found by a pre-release review;
seven of the twenty-one are cases where the same call returned different
answers per framework.

This release is **breaking**. Everything below that changes a signature or
removes a symbol is listed under Breaking changes, with what to write instead.

### Breaking changes

**`Responder.DataFromReader` takes `size int64`**

```go
DataFromReader(code int, contentType string, r io.Reader, size int) error    // v0.0.4
DataFromReader(code int, contentType string, r io.Reader, size int64) error  // v0.0.5
```

Every framework and `Content-Length` itself are `int64`; the old doc carried a
"limited to 2GiB on 32-bit" caveat and callers were writing `int(size)`.
Fiber's `SendStream` and hertz's `SetBodyStream` still take `int`, so a length
that does not fit degrades to `-1` (chunked) rather than truncating into a
`Content-Length` that does not match the body.

**One error-handler option name across all five adapters**

| v0.0.4 | v0.0.5 |
| --- | --- |
| `ginx.WithHTTPXErrorHandler(httpx.ErrorHandler)` | `ginx.WithErrorHandler(httpx.ErrorHandler)` |
| `hertzx.WithHTTPXErrorHandler(httpx.ErrorHandler)` | `hertzx.WithErrorHandler(httpx.ErrorHandler)` |
| `ginx.WithErrorHandler(ginx.ErrorHandler)` | `ginx.WithNativeErrorHandler(ginx.ErrorHandler)` |
| `hertzx.WithErrorHandler(hertzx.ErrorHandler)` | `hertzx.WithNativeErrorHandler(hertzx.ErrorHandler)` |
| `echox.DefaultHTTPErrorHandler` | `echox.DefaultErrorHandler` |
| `ginx.WithServerAddr`, `echox.WithServerAddr` | `WithAddr` (absorbed the lazy `*http.Server` creation) |
| `ginx.QueryBinding` | unexported |

`WithErrorHandler` used to mean the native handler shape on ginx/hertzx and the
`httpx.ErrorHandler` shape on the other three, so portable setup code could not
be written. It is now `httpx.ErrorHandler` everywhere. `DefaultErrorHandler` is
the name on all five and means *this adapter's default in its native shape* —
the five signatures differ on purpose, and for stdx the native shape happens to
be `httpx.ErrorHandler`. It is not interchangeable across adapters;
`WithErrorHandler` is the portable surface.

Filled in for parity: `UseNative` on echox/fiberx/hertzx (ginx already had it),
and `FromEcho`/`FromFiber`/`FromStd` alongside `FromGin`/`FromHertz`. `UseNative`
is now the only way to mount a native middleware — see *One middleware type*
below. **stdx has no `UseNative` on purpose**: it has no framework chain to hand
a layer to, so the only possible body would be `Use(AdaptStdMiddleware(mw))`.

**Binding no longer validates**

Adapters used to run go-playground/validator with gin's `binding` tag after
every successful decode. That made multi-source binding impossible: with

```go
struct {
    Name string `json:"name"`
    ID   string `uri:"id" binding:"required"`
}
```

the sequence `BindJSON` → `BindHeader` → `BindQuery` → `BindURI` — which is what
`protoc-gen-sphere` generates — failed with 400 at `BindJSON`, validating a
`uri` field nothing had populated yet. All five adapters did this.

`Bind*` now decodes and does not validate; a `binding` tag means nothing to
httpx. Validation belongs above this layer: `protoc-gen-sphere` emits
`protovalidate.Validate(&in)`, and code that wants something else calls its own
validator. `WrapBindError` is unchanged — a *decode* failure is still 400.

`binding.Validator` is never assigned. Mutating a process-wide variable in a
third-party package would disable validation for unrelated gin code in the same
binary, so ginx instead discards the validator's verdict; gin's multipart and
JSON decoders are not reproducible outside its `binding` package.

**One middleware type, and it is the composed one**

v0.0.4 had two ways to write a layer. `httpx.Middleware` was
`func(Context) error`, continued the chain with `ctx.Next()`, and took its own
handler slot in the framework's chain. `httpx.Interceptor` was
`func(next Handler) Handler`, was composed into the route at registration, and
held no per-request state.

v0.0.5 ships **one**. The composed form takes the `Middleware` name; the
Next-driven form is gone, along with `Context.Next()` and the machinery that
converted between the two.

```go
type Middleware func(next Handler) Handler   // was Interceptor
Use(m ...Middleware)                         // was UseInterceptor
Group(prefix string, m ...Middleware) Router
```

| v0.0.4 | v0.0.5 |
| --- | --- |
| `httpx.Interceptor` | `httpx.Middleware` |
| `httpx.InterceptorScope` | `httpx.MiddlewareScope` |
| `scope.UseInterceptor(...)` | `scope.Use(...)` |
| `httpx.ComposeInterceptors` | `httpx.ComposeMiddleware` |
| `httpx.InterceptorChain`, `httpx.NewInterceptorChain` | `httpx.MiddlewareChain`, `httpx.NewMiddlewareChain` |
| `httpx.InterceptorFallback`, `httpx.NewInterceptorFallback` | `httpx.MiddlewareFallback`, `httpx.NewMiddlewareFallback` |
| `httpx.Middleware` (`func(Context) error`) | *removed* |
| `httpx.UseInterceptor(scope, ...)` (free function) | *removed* — `Use` is a method on every scope |
| `httpx.AsMiddleware`, `httpx.AsInterceptor` | *removed* — there is nothing to convert |
| `Context.Next()` | *removed* — a layer is handed `next` and calls it |
| `ginx.AdaptGinMiddleware`, `echox.AdaptEchoMiddleware`, `fiberx.AdaptFiberMiddleware`, `hertzx.AdaptHertzMiddleware` | *removed* — use `UseNative` |

**Migrating a `func(httpx.Context) error` layer.** Wrap the body in a closure
that takes the rest of the chain, and replace `ctx.Next()` with `next(ctx)`:

```go
// v0.0.4
func RequestID(ctx httpx.Context) error {
    ctx.SetContext(withRequestID(ctx.Context()))
    return ctx.Next()
}

// v0.0.5
func RequestID(next httpx.Handler) httpx.Handler {
    return func(ctx httpx.Context) error {
        ctx.SetContext(withRequestID(ctx.Context()))
        return next(ctx)
    }
}
```

A layer that stopped the chain by returning without calling `Next` now returns
without calling `next` — same shape, one less thing to know about:

```go
// both releases
func RequireAuth(next httpx.Handler) httpx.Handler {
    return func(ctx httpx.Context) error {
        if !authorized(ctx) {
            return ctx.Text(http.StatusUnauthorized, "denied")
        }
        return next(ctx)
    }
}
```

The two signatures are unrelated — `func(Context) error` is not assignable to
`func(Handler) Handler`, and no untyped func literal fits both — so every call
site that passed the old form is a **compile error**, never a silent change of
behavior. The one shape that *would* have changed silently, `Group(prefix, mw)`,
is covered by the same rule.

**Three behavior changes come with the collapse**, because the composed form's
rules are now the only rules:

- A layer registered with `Use` runs **inside** anything registered with
  `UseNative` on the same scope, whatever the call order. On v0.0.4 a
  `Middleware` interleaved with native middleware in registration order.
- An error from an inner layer is rendered **at the route**, where the chain was
  composed, not at the layer that produced it. A layer that logs or measures the
  outcome must use the error `next` returned, not only `Context.StatusCode()`.
- `engine.Use` after a `Group` exists now reaches the routes that group registers
  afterwards, on all five adapters. On v0.0.4 that worked on echox and fiberx
  (which composed `Use` into the route) and silently reached nothing on
  ginx/hertzx/stdx.

**Can the new form still do what the old one did?**

Yes, with exactly one exception. Every row below was measured on all five
adapters plus the caller-built fiber suite, not reasoned about:

| What a v0.0.4 `Middleware` could do | v0.0.5 | How it reads now |
| --- | --- | --- |
| run before the rest of the chain | yes | before `next(ctx)` |
| run after it | yes | after `next(ctx)` |
| stop the chain | yes | return without calling `next` — no `Abort` bookkeeping, no second-`Next` hazard |
| inspect the error the chain returned | yes | `err := next(ctx)`; it propagates outward through every layer |
| recover a downstream panic and answer instead | yes | `defer`/`recover` around `next(ctx)` |
| cover unmatched paths (404/405) | yes, at engine scope | `engine.Use` runs for a request no route handled; a group's layers do not, because a 404 belongs to no group |
| apply only to routes registered after it | yes | the chain is snapshotted per route at registration, as gin's `Use` always was |
| replace the request `context.Context`, short-circuit with a response | yes | unchanged — same `Context` |
| **sit outside a native framework middleware** | **no** | native is always outermost on its scope |

The exception is real and cannot be worked around by restructuring. A v0.0.4
`Middleware` occupied its own native handler slot, so `Use(A)`,
`UseNative(N)`, `Use(C)` produced A → N → C. Now every httpx layer on a scope
shares the route's single slot, which is what makes the chain cost one call per
layer and allocate nothing — and that slot is inside the native ones. Moving the
httpx layer to a parent group does not help; measured, with `OUTER` on the parent
and the native layer on the child:

```
native-pre  OUTER-pre  INNER-pre  handler  INNER-post  OUTER-post  native-post
```

Who this bites: code that wanted its own layer to wrap a *native* recovery or
logging middleware — with native outermost, a native `gin.Recovery()` absorbs the
panic before an httpx layer above it can see it. The way out is to recover in the
httpx form instead (`sphere/server/middleware/logger.RecoveryLog`), which is what
`sphere-layout` already does. Native middleware registered directly on the
framework engine before it reaches `WithEngine` is unaffected — it was outermost
in v0.0.4 too.

**Native middleware is `UseNative` only**

The four `Adapt<Framework>Middleware` functions are removed and cannot be
expressed in the composed form. `AdaptGinMiddleware`'s own doc said why: *"The
native middleware may also continue the chain itself with gin's Next, which works
because every httpx middleware occupies its own gin handler slot."* It no longer
does — all of a scope's httpx layers share the route's single slot — so a native
middleware's `c.Next()` would advance gin past that slot instead of into the
layer below. The same reasoning holds for hertz (`ctx.Next`), fiber (`c.Next`)
and echo (the `echo.HandlerFunc` a `MiddlewareFunc` is handed is the whole
composed chain, not the next layer).

```go
router.Use(ginx.AdaptGinMiddleware(gin.Recovery()))   // v0.0.4
router.(*ginx.Router).UseNative(gin.Recovery())       // v0.0.5
```

`UseNative` was already the documented preference on all four. `stdx` still has
none, for the reason it never had one.

**`AdaptStdMiddleware` stays**, on all five, rewritten in the composed form.
`func(http.Handler) http.Handler` is framework-neutral, so it maps onto
`func(next Handler) Handler` more directly than onto the Next-driven form. It
returns `httpx.Middleware` as before, so `router.Use(x.AdaptStdMiddleware(mw))`
is unchanged at the call site. Everything the implementations bought is
preserved: request mutation, writer wrapping, short-circuiting, and on `stdx`
the isolation of a timed-out handler's continuation (`http.TimeoutHandler`) and
the writer/header-cache behavior.

**Removed**

| Removed | Instead |
| --- | --- |
| `httpx.WithJson`, `httpx.H` | `sphere/server/httpz.WithJson` — honors a handler-set status, routes 204/304 through `NoContent`, returns `DataResponse[T]` |
| `httpx.AsResponseInfo` | `ResponseInfo` is part of `Context`; read `ctx.StatusCode()` |
| `httpx.ListenAndAutoShutdown` | no callers existed; `httpx.Start`/`Close` remain |

**`httpx.ParseError` no longer falls back to `err.Error()`**

An error carrying no `MessageError` now yields an empty message instead of its
raw text. `ParseError` is the default `ErrorParser` in `sphere/httpz`, so that
string reached a response body — driver errors, SQL, panic text. Anything that
renders should use `RenderError`/`ClassifyError`, which still substitute
`http.StatusText(status)` and are unchanged. `ParseError(nil)` returns
`(0, 500, "")` instead of panicking.

**Anonymous wildcards are rejected at registration**

`/files/*` used to panic on ginx/hertzx with a framework-worded message and be
accepted by echox/fiberx/stdx, while `httpx.ValidateWildcardPath` called it
legal. All five now reject it identically with httpx's own error. Write
`/files/*name`. A named wildcard registers directly on every adapter, so
`httpx.FixWildcardPathIfNeed` is not something application code should call —
it is adapter-internal in practice and its result must not be passed to
`Handle`.

### What made one form possible

Collapsing the two forms only works if the survivor can do everything the other
one could. Two things had to become true first; both are in this release.

**An engine-scope chain covers unmatched paths**

Measured on v0.0.4, all five adapters, with the two forms side by side:

```
request /known  →  Use=1  Interceptor=1
request /nope   →  Use=1  Interceptor=0
```

A composed chain goes into registered routes, and a 404 never reaches a route, so
nothing composed into one ran. That is why an access log, a panic recovery layer
and a CORS preflight had to be written in the Next-driven form — all three must
see a request that did not route — and it was the last thing only that form could
do. Both columns are `1` on all five now, which is what left one form to keep.

The rule is a split, not a blanket:

| | matched route | unmatched path (404/405) |
| --- | --- | --- |
| engine-scope `Use` | runs | **runs** |
| group-scope `Use` | runs | never runs |

A group's chain must not cover a 404: the request belongs to no group, so there is
no scope to pick, and picking one by prefix would make the answer depend on how
the route table happens to be split up. Both halves are tested, on all five
adapters plus the caller-built-`fiber.App` suite, by `httpxtest`'s
`MiddlewareScope` group.

An engine-scope layer may also *answer* an unmatched path — return without
calling `next` and the fallback does not render — which is what a CORS preflight
or a single-page-app rewrite needs. A layer that returns without answering does
not turn a 404 into a 200 either: the fallback's own status is the floor.

The composition is cached against the chain's current layer list and rebuilt only
after a `Use` call, because the fallback is installed inside `New` (before any
registration, so it cannot snapshot) and composing per request would allocate one
closure per layer on the cheapest request there is to send. A 404 on ginx costs
7 allocations with no middleware and 7 with eight — flat; pinned by
`ginx/middleware_alloc_test.go`. The assumption is that registration finishes
before serving starts; a `Use` racing a request is race-free rather than merely
unlikely (the layer list is replaced, never mutated in place) and that request
sees either the old chain or the new one.

v0.0.4's `Caps.InterceptsUnmatchedPathInsideUse` recorded where the composed
chain sat relative to engine-scope `Use` middleware on an unmatched path (inside
on ginx/hertzx/stdx, after on echox/fiberx). The capability is gone with the
distinction: `Use` *is* the composed chain now, so there is nothing for it to sit
inside or after.

**Late registration reaches groups that already exist**

Measured on v0.0.4, all five:

```go
e.UseInterceptor(A); g := e.Group("/"); e.UseInterceptor(B); g.GET("/x", h)
// A runs, B does not, silently
```

`Group` copied its parent's slice, so a layer registered afterwards reached
nothing. A group now holds a *reference* to its parent's chain and a route's chain
is resolved when the route is registered, which is what the contract already said.
Routes registered before the call still keep the chain they were registered with —
that is gin's rule for its own `Use`, and it is what makes a registered route
immutable. The reference costs one pointer hop per route registration and nothing
per request: the composed chain is still built once, still holds no per-request
state, still 0 allocations.

The Next-driven `Middleware` had the same trap, and per-framework answers to it:

| | `ginx` | `hertzx` | `stdx` | `echox` | `fiberx` |
| --- | --- | --- | --- | --- | --- |
| late `Engine.Use` reached an existing group, v0.0.4 | no | no | no | yes | yes |
| late `Engine.UseInterceptor`, v0.0.4 | no | no | no | no | no |
| `Engine.Use`, v0.0.5 | **yes** | **yes** | **yes** | **yes** | **yes** |

That row was documented as a deliberate asymmetry in v0.0.4 because unifying it
would have meant reaching into three frameworks' group semantics. With one form
the chain is entirely ours and the question does not arise.

**What it costs and what it buys**

A bare 10-layer chain, measured through each framework's own dispatcher
(`BenchmarkHTTPXTestSuite/.../Middleware10`):

| | `ginx` | `echox` | `fiberx` | `hertzx` | `stdx` |
| --- | --- | --- | --- | --- | --- |
| ns/op | 47 | 66 | 93 | 304 | 35 |
| allocs/op | 0 | 2 | 1 | 4 | 0 |

Every allocation left is the adapter's per-request cost on an empty route, not
the chain: the same scenario with no middleware measures 34 / 57 / 81 / 296 / 27
ns at identical allocation counts. On v0.0.4 the Next-driven form allocated one
layer object per layer per request; a 10-layer chain cost 438–637 ns everywhere
except stdx.

**The contract wording changed**

The composed form's documented coverage was "composed into registered routes, not
unmatched paths". It is now the split above, restated in `middleware.go`,
`CLAUDE.md` and `README.md`. `interceptor.go` was renamed to `middleware.go` with
it; the root `router.go` keeps `Handler`, `Registrar`, `Router` and `Engine`, and
`Middleware`/`MiddlewareScope` moved out of it into `middleware.go` next to the
chain types.

Two adapter-facing types are new in the root module, `httpx.MiddlewareChain` and
`httpx.MiddlewareFallback`. Application code does not need them; they exist so
the two rules above are written once instead of five times, and so a third-party
adapter can get them right the same way the official five do.

### Bug fixes

- **echox 404'd every route under a group prefix ending in `/`.** echo joins a
  group prefix and a route path by string concatenation, so `Group("/")` followed
  by `GET("/x")` registered `//x` and nothing matched `/x`; `Group("/api/")` +
  `GET("")` registered `/api` where the other four register `/api/`. `BasePath()`
  reported the right thing either way, so it was silent, and the shared suite only
  ever called `Group("")` — the one prefix shape that cannot expose it. It was
  fatal in practice rather than at the edges: every `protoc-gen-sphere` service
  registers on `route.Group("/")`, and `sphere-layout` uses `engine.Group("/")`
  and `api.Group("/")` throughout, so on echox every generated route 404'd.
  Pre-existing since the adapter was written, not a regression. echox now derives
  what echo is handed from the same `joinPaths`-maintained base path the other
  four use, and `Static`/`StaticFS`/`HandleStd` — which register through `Handle`
  — are fixed with it. The suite gained a `GroupPrefix` group covering `""`,
  `"/"`, `"/api"`, `"/api/"`, nested combinations, an empty or `"/"` route path on
  each, and each mount kind on each, for all five adapters plus the
  caller-built-`fiber.App` suite.
- **404 and 405** bypassed the configured `ErrorHandler` on ginx/hertzx, which
  answered with the framework's plain-text body, and reported a wrong-method
  request as 404 because `HandleMethodNotAllowed` defaults off. All five now
  render both through `httpx.ErrorHandler` with the same status, body and
  Content-Type.
- **`BindURI` disagreed with `Param` for named wildcards**, three ways and
  silently: ginx added a leading slash, echox and fiberx bound `""` with no
  error, hertzx and stdx were correct. Generated wildcard routes therefore bound
  nothing on two adapters. The contract is now that `BindURI` into `uri:"x"`
  yields exactly `Param("x")`.
- **The named-wildcard mapping was process-global** on echox/fiberx, keyed by
  the *normalized* pattern, so two engines in one process that normalized to the
  same key overwrote each other. `FullPath()` reported the other engine's
  pattern and `Param` returned `""`. It is per engine now. This mattered because
  `FullPath` feeds `httpz.MatchOperation`, which gates auth and rate limiting.
- **`FullPath()` leaked httpx's own wildcard rewrite** on echox/fiberx,
  reporting `/files/*` for a route registered as `/files/*filepath`.
- **echox did not percent-decode route params**, so `/files/a/b%2Fc.txt` bound
  `a/b%2Fc.txt` where the other four bound `a/b/c.txt`.
- **fiberx `Header("Host")` and `BindHeader`** returned the Host where the other
  four return empty, and after the first fix the two disagreed with each other.
- **`Engine.Stop` never force-closed** when the caller's context expired, leaving
  connections serving with no way to cut them. ginx/echox/stdx now force-close
  via `http.Server.Close`. fiberx also used to report a failed shutdown as
  success whenever the caller's context happened to be done.
- **A `ginx` binding failure could be reported as success.** Any
  `*reflect.ValueError{Kind: Invalid}` panic was dropped and `nil` returned; a
  panic of that shape from the *decode* phase left a half-written destination
  and no error. It is now dropped only when the panicking stack shows gin's
  validator below it.
- **An `ErrorHandler` that renders nothing** left echox/fiberx/stdx answering
  200 with an empty body — including for a path that matched no route. The
  error's own status is now the floor on all five.
- **`stdx.FromStd`**'s `Native.Engine()` is `nil` and any method call on it
  panicked, undocumented. Documented now, deliberately still `nil`: a stand-in
  engine would answer for a route table and a trusted-proxy policy that do not
  exist.
- **echox's `New`** overwrote a caller's `echo.HTTPErrorHandler` unconditionally
  while `NewConfig` kept a guard to preserve it. The precedence is one
  documented rule now.

### Known behavior notes

- **404/405 body is not uniform when a custom `ErrorHandler` writes nothing.**
  Status is (404/405 on all five), and the default handler's body is identical
  everywhere. But a handler that only logs leaves ginx and hertzx with their
  framework text and the other three empty. Suppressing that text would mean the
  adapter forging a commit for a handler that declined to write, so it is left
  alone.
- **fiberx cannot cut an established connection on `Stop`**, and neither can
  hertzx — fasthttp has no `Server.Close` and hertz's is `Shutdown` with an
  expired context. Both close the listener. Declared as
  `httpxtest.Caps.ForcedStopCutsConnections` and verified in both directions
  against a real listener, so the claim cannot drift into documentation.
- **`FromEcho` cannot resolve a named wildcard**, even on a route this adapter
  registered: echo's group middleware slots are shared across routes, so only the
  per-engine table resolves it and a detached context has no pointer to one.
  `FullPath` reports echo's `/files/*`, `Param("name")` is empty, and `Param("*")`
  reaches the value. `FromFiber` does resolve it, because there the mapping is on
  the request.
- **fiberx pays one extra allocation per request on routes with a named
  wildcard.** Nothing elsewhere; pinned by `fiberx/wildcard_alloc_test.go`.
- **hertzx's 405 has no `Allow` header** while ginx's does — hertz does not
  expose the matched methods.
- `HandleMethodNotAllowed` being on means `HEAD` against a GET-only route is now
  405 rather than 404, uniformly.
- **`SetContext` below is visible above on all five now.** Every layer of a
  composed chain is handed the same `Context`, so a `SetContext` in the handler
  is what an outer layer reads after `next` returns. hertzx used to diverge —
  the Next-driven form gave each layer its own context with its own `baseCtx`,
  so an outer layer kept the value it had set itself. Pinned by
  `conformance/TestWrapperSetContextAfterNext`.

### Downstream migration

Line numbers below are against the state at the time of writing.

The largest piece is the middleware collapse: `sphere/server/middleware` ships
every layer twice, once as a Next-driven `httpx.Middleware` wrapper and once as
an `httpx.Interceptor`. Each pair becomes one function under the plain name —
delete the wrapper, rename the `*Interceptor` half:

| Wrapper to delete | Rename to it |
| --- | --- |
| `logger/logger.go:29` `Log` | `logger/logger.go:35` `LogInterceptor` |
| `logger/logger.go:83` `RecoveryLog` | `logger/logger.go:88` `RecoveryLogInterceptor` |
| `ratelimiter/rate_limiter.go:76` `NewRateLimiter` | `ratelimiter/rate_limiter.go:83` `NewRateLimiterInterceptor` |
| `ratelimiter/rate_limiter.go:148` `NewRateLimiterByClientIP` | `ratelimiter/rate_limiter.go:155` `NewRateLimiterByClientIPInterceptor` |
| `auth/auth.go:162` `NewAuthMiddleware` | `auth/auth.go:169` `NewAuthInterceptor` |
| `auth/permission.go:20` `NewPermissionMiddleware` | `auth/permission.go:25` `NewPermissionInterceptor` |
| `cors/cors.go:83` `NewCORS` | `cors/cors.go:94` `NewCORSInterceptor` |
| `online/online.go:83` `(*Online).Middleware` | `online/online.go:89` `(*Online).Interceptor` |

All eight wrappers are one line — `httpx.AsMiddleware(<the other one>(...))` —
so deleting them is mechanical. The ninth pair is not:
`selector/selector.go:83` `NewSelectorMiddleware` has a body of its own that
calls `ctx.Next()` (`selector.go:90`) and must be deleted outright, with
`selector.go:99` `NewSelectorInterceptor` renamed to `NewSelectorMiddleware`.

`sphere/server/middleware/chain_bench_test.go` exists to compare the two forms
(see its package comment at lines 2-3, and the `httpx.UseInterceptor` calls at
83, 87 and 89). With one form it measures one thing; either drop the `mode`
dimension or delete it.

`sphere-layout` has three `engine.Use(...)` call sites, all in
`internal/pkg/httpsrv/httpsrv.go` (lines 42, 48 and 64) — they keep working
unchanged once the constructors above return the composed type, and their
comments about why engine-wide concerns "stay on `Use`" rather than becoming
interceptors are now describing a distinction that no longer exists.
`internal/server/dash/web.go` drops the second line at each
`httpx.UseInterceptor(...)` call (72, 81, 84 and 99) in favour of `Use` or
`Group`'s variadic.

The two `sphere` test fakes that implement `httpx.Router`/`httpx.Engine` by hand
need **no** change after all: `stubEngine`/`stubRouter`
(`sphere/server/service/file/web_test.go:83,85,103,109`) and `miniRouter`
(`sphere/storage/test/fileserver_http_test.go:264,271`) already spell their
methods `Use(...httpx.Middleware)` and `Group(string, ...httpx.Middleware)`, and
those are the v0.0.5 signatures. Only the meaning of the type changed, and their
bodies are no-ops.

| Where | Change |
| --- | --- |
| `sphere/storage/fileserver/fileserver.go:233` | `int(result.Size)` → `result.Size` (`DownloadResult.Size` is already `int64`) |
| `sphere/storage/test/fileserver_http_test.go:544` | `size int` → `size int64` in the `miniContext` responder, and drop the now-redundant `int64(size)` at the `io.CopyN` below |
| `sphere-layout/internal/pkg/httpsrv/httpsrv.go:45` | `ginx.WithHTTPXErrorHandler(...)` → `ginx.WithErrorHandler(...)` |
| `sphere/server/httpz/sse_test.go:505` | `ginx.WithServerAddr(addr)` → `ginx.WithAddr(addr)` |
| `sphere-layout/internal/pkg/httpsrv/httpsrv_test.go:21,27` | `httpx.WithJson` → `httpz.WithJson` (byte-identical response) |

Also worth doing, not required to compile:

- `sphere/storage/fileserver/fileserver.go` `RegisterFileDownloader` can register
  `/*filename` directly and read `Param("filename")`. Calling
  `httpx.FixWildcardPathIfNeed` and registering its result is now wrong as well
  as redundant — the result is the anonymous form, which this release rejects.
  (Registering the named form directly also works on v0.0.4, so this can land
  before the upgrade.)
- `sphere/server/httpz/error.go:95` — the `|| message == err.Error()` half of
  that test is dead now that `ParseError` no longer leaks, and it was the half
  that discarded a custom parser's message when it happened to equal
  `err.Error()`. The comment block above it describes behavior that no longer
  exists.
- `sphere/server/httpz/metadata.go` `EndpointsToMatches` indexes every route
  twice, verbatim and in anonymous form, to absorb the old `FullPath()` leak.
  That is no longer necessary.
- Three `httpx.ResponseInfo` mentions in `sphere` comments describe an
  `AsResponseInfo`-era "when available" probe and are stale prose.
- Nothing in `protoc-gen-sphere` changes: generated code uses only
  `httpx.Context`/`Handler`/`Router`, `Group`/`Handle`, `Bind*` and
  `ctx.Context()`, and there are no `binding` struct tags anywhere in the sphere
  stack, so dropping validation is a no-op for it. Its `route.Group("/")` takes no
  extra arguments, so the `Group` signature change is a no-op too — and the
  echox prefix fix means those routes answer on echox for the first time.
- `sphere/server/middleware/selector/selector.go`'s package comment (line 2) and
  the doc on the surviving constructor still describe `ctx.Next()`.
- `sphere/server/middleware/chain_bench_test.go`'s package comment describes a
  comparison that no longer has two sides.

### Releasing

The root module and the adapters cannot be tagged together: the adapters'
`go.mod` must require a root version that is already downloadable, and
`scripts/check-release.sh` enforces it.

```
git tag v0.0.5 && git push origin v0.0.5     # root first
make prepare-release TAG=v0.0.5              # bump adapter go.mod/go.sum
# commit those, then
make release-check TAG=v0.0.5                # per-adapter tidy + test with GOWORK=off
make tag-all TAG=v0.0.5                      # ginx fiberx echox hertzx stdx
```

`stdx` has never been tagged, so `stdx/v0.0.5` is its first release. It is also
absent from `scripts/check-api-compat.sh`, whose baseline is still `v0.0.3`;
both want updating after this release. CI runs `make check` only, so neither
affects it.
