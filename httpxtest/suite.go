package httpxtest

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/go-sphere/httpx"
)

// Options describe the engine one case needs.
type Options struct {
	// ErrorHandler, when non-nil, must be installed as the engine's
	// framework-neutral error handler (the adapter's WithErrorHandler option).
	ErrorHandler httpx.ErrorHandler
	// MaxBodySize, when positive, must be installed as the engine's request
	// body limit (the adapter's WithMaxBodySize option).
	MaxBodySize int64
}

// Caps declares the optional behavior an adapter supports. Cases depending on
// a capability skip with a reason when it is absent, so a missing feature stays
// visible in test output instead of being silently untested.
type Caps struct {
	// NamedWildcard reports httpx.RouterFeatureNamedWildcard.
	NamedWildcard bool
	// Flusher reports that Context implements httpx.Flusher.
	Flusher bool
	// InProcessUnknownLengthBody reports that the engine's httpx.TestRequester
	// can deliver a request whose body length is not known in advance. This
	// describes the in-process requester, not the serving path: fiber's app.Test
	// serializes a negative ContentLength as a literal "Content-Length: -1"
	// header, which fasthttp rejects, while fiber serves chunked requests over a
	// socket normally. False means the property cannot be *verified* in-process,
	// not that it is unsupported.
	InProcessUnknownLengthBody bool
	// ForcedStopCutsConnections reports that when Engine.Stop's context
	// expires, the adapter also cuts the connections still being served,
	// instead of only closing the listener and leaving them to finish. Closing
	// the listener is the contract and every adapter does it; the frameworks
	// differ on the rest. net/http has Server.Close, so ginx, echox and stdx cut
	// in-flight connections; fasthttp has no equivalent (and fiber hands out no
	// listener to close behind its back), and hertzx's Engine.Close is Shutdown
	// with an already-expired context, which never touches an active connection.
	// Unlike the rest of Caps this is **not** checked by the Caps group — it
	// needs a real connection to hold open — so the conformance module verifies
	// it against actual behavior instead.
	ForcedStopCutsConnections bool
	// RawPathRouting reports that routes are matched against the path as
	// received, percent-escapes included, so a static segment a client
	// encodes does not match. Only a fiber app built with UnescapePath off and
	// passed through fiberx.WithEngine does this; every adapter-built engine
	// matches the decoded path. RequestEdges/EncodedStaticSegment checks the
	// declaration.
	RawPathRouting bool
	// MixedParamNames reports that routes sharing a position may name its
	// parameter differently, as GET /orgs/:id and GET /orgs/:org_id/members
	// do. gin's router allows one name per position and method and panics on
	// the second; the other adapters bind each route's own names.
	// Router/MixedParamNames checks the declaration.
	MixedParamNames bool
}

// Suite is what an adapter provides to run the shared cases.
type Suite struct {
	// Name identifies the adapter in failure messages.
	Name string
	// Caps declares optional behavior; see Caps.
	Caps Caps
	// NewEngine builds a fresh engine for one case. The engine must support
	// httpx.TestRequester so the suite can serve requests in-process; register
	// nothing on it, each case registers what it needs.
	NewEngine func(tb testing.TB, opts Options) httpx.Engine

	// Dispatch builds an engine with register applied and returns a function
	// that serves req through the framework's **own** dispatcher, reusing
	// whatever buffers that framework needs. It exists because the portable
	// path (httpx.TestRequester) allocates an *http.Response and reads its
	// body, which on an empty request dominates the measurement; without this
	// hook the benchmarks measure the harness. See the suites in
	// conformance/httpxtest_suite_test.go, where the benchmark tables use it.
	Dispatch func(tb testing.TB, register func(httpx.Router), req *http.Request) func()

	// StdMiddleware wraps a plain net/http middleware as an httpx.Middleware,
	// which is the adapter's AdaptStdMiddleware. It is a hook rather than part
	// of the Router interface, so the cases that mount net/http middleware skip
	// when it is nil.
	StdMiddleware func(func(http.Handler) http.Handler) httpx.Middleware

	// NativeMiddleware registers the framework's own middleware on scope — an
	// httpx.Router or httpx.Engine — through the adapter's UseNative. The layer
	// must record mark("native-pre"), continue the chain the *native* way (gin's
	// c.Next, echo's next(c), fiber's c.Next, hertz's rc.Next) and then record
	// mark("native-post"). It is a hook because UseNative takes the framework's
	// own middleware type, which the shared interface cannot name and no
	// httpx.Middleware can stand in for, since every httpx layer shares one
	// native handler slot. stdx leaves it nil and the cases mixing native and
	// httpx layers skip there.
	NativeMiddleware func(scope any, mark func(string))
}

// Run executes every shared case against s, one subtest per case group.
// Suite.Name and Suite.NewEngine are required; Run fails t immediately when
// either is missing. Cases needing a capability s.Caps does not declare, or a
// nil optional hook, are skipped with a reason.
//
// When every case ran and passed, Run ends with a GoldenFilesInUse subtest
// that fails if an embedded golden contract was neither compared nor under a
// skipped case: a file no case produces any more.
func Run(t *testing.T, s Suite) {
	t.Helper()
	if s.Name == "" {
		t.Fatal("httpxtest: Suite.Name is required")
	}
	if s.NewEngine == nil {
		t.Fatal("httpxtest: Suite.NewEngine is required")
	}
	r := runner{suite: s, root: t.Name(), ledger: &goldenLedger{used: map[string]bool{}}}
	for _, g := range groups {
		t.Run(g.name, func(t *testing.T) {
			g.run(t, r)
		})
	}
	casesFailed := t.Failed()
	t.Run("GoldenFilesInUse", func(t *testing.T) {
		if casesFailed {
			t.Skip("a case failed, so a golden file it did not reach is not evidence of an orphan")
		}
		if reason, partial := partialRun(r.root); partial {
			t.Skip(reason)
		}
		r.ledger.checkOrphans(t, goldenFS)
	})
}

// caseGroup is one named collection of cases, registered by the cases_*.go
// files in this package.
type caseGroup struct {
	name string
	run  func(t *testing.T, r runner)
}

var groups []caseGroup

func register(name string, run func(t *testing.T, r runner)) {
	groups = append(groups, caseGroup{name: name, run: run})
}

type runner struct {
	suite  Suite
	root   string
	ledger *goldenLedger
}

// skipf skips the case and records it, so the golden contracts below it are
// not reported as orphaned. Cases skip through it rather than t.Skipf;
// TestCasesSkipThroughRunner enforces that.
func (r runner) skipf(t *testing.T, format string, args ...any) {
	t.Helper()
	r.ledger.skip(r.goldenStem(t))
	t.Skipf(format, args...)
}

// response is the part of an HTTP response the cases inspect.
type response struct {
	Status  int
	Body    string
	Headers http.Header
}

func (r runner) serve(t *testing.T, register func(httpx.Router), req *http.Request) response {
	t.Helper()
	return r.serveWith(t, Options{}, register, req)
}

func (r runner) serveWith(t *testing.T, opts Options, register func(httpx.Router), req *http.Request) response {
	t.Helper()
	return r.serveEngine(t, opts, func(engine httpx.Engine) {
		register(engine.Group(""))
	}, req)
}

// serveEngine is serveWith one level out: register is handed the Engine itself,
// for cases whose subject is Engine.Group or an engine-scope registration
// rather than anything a Router reaches.
func (r runner) serveEngine(t *testing.T, opts Options, register func(httpx.Engine), req *http.Request) response {
	t.Helper()
	engine := r.suite.NewEngine(t, opts)
	if engine == nil {
		t.Fatalf("%s: NewEngine returned nil", r.suite.Name)
	}
	register(engine)
	return r.serveOn(t, engine, req)
}

// serveOn dispatches one request against an engine that is already built and
// registered, for the cases whose subject is what a second request sees.
func (r runner) serveOn(t *testing.T, engine httpx.Engine, req *http.Request) response {
	t.Helper()
	requester, ok := httpx.AsTestRequester(engine)
	if !ok {
		t.Fatalf("%s: engine does not support httpx.TestRequester", r.suite.Name)
	}
	resp, err := requester.Do(req)
	if err != nil {
		t.Fatalf("%s: serve %s %s: %v", r.suite.Name, req.Method, req.URL.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	// The status line is net/http's "200 OK", as httptest.ResponseRecorder
	// reports it.
	if want := strconv.Itoa(resp.StatusCode) + " "; !strings.HasPrefix(resp.Status, want) {
		t.Fatalf("%s: response Status = %q, want it to start with %q", r.suite.Name, resp.Status, want)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s: read response body: %v", r.suite.Name, err)
	}
	headers := make(http.Header, len(resp.Header))
	for key, values := range resp.Header {
		headers[key] = append([]string(nil), values...)
	}
	return response{Status: resp.StatusCode, Body: string(body), Headers: headers}
}

func (r runner) assertGolden(t *testing.T, register func(httpx.Router), req *http.Request) {
	t.Helper()
	r.assertGoldenWith(t, Options{}, register, req)
}

func (r runner) assertGoldenWith(t *testing.T, opts Options, register func(httpx.Router), req *http.Request) {
	t.Helper()
	got := r.serveWith(t, opts, register, req)
	r.compareGolden(t, got)
}
