package stdx

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/go-sphere/httpx"
)

// Stop(ctx) is not "ask nicely": a drain the caller's context cuts short must
// still leave the listener closed and IsRunning false, with no timeout error.
// A request is held open across Stop so the drain has something to wait for.
func TestEngineForcedStop(t *testing.T) {
	engine, addr := listenEngine(t)

	release := make(chan struct{})
	var once sync.Once
	openGate := func() { once.Do(func() { close(release) }) }
	defer openGate()

	entered := make(chan struct{}, 1)
	engine.Group("").GET("/hold", func(ctx httpx.Context) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return ctx.Text(http.StatusOK, "done")
	})

	served := make(chan error, 1)
	go func() { served <- engine.Start() }()
	t.Cleanup(func() {
		openGate()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = engine.Stop(ctx)
	})
	waitReachable(t, engine, addr)

	holdCtx, cancelHold := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelHold()
	held := make(chan struct{})
	go func() {
		defer close(held)
		req, err := http.NewRequestWithContext(holdCtx, http.MethodGet, "http://"+addr+"/hold", nil)
		if err != nil {
			return
		}
		resp, err := oneShotClient(0).Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the held request never reached the handler")
	}

	// Already-expired context: nothing can be drained, so only the forced path runs.
	stopCtx, cancelStop := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancelStop()
	<-stopCtx.Done()

	stopped := make(chan error, 1)
	go func() { stopped <- engine.Stop(stopCtx) }()
	var stopErr error
	select {
	case stopErr = <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return")
	}
	if stopErr != nil {
		t.Fatalf("Stop with an expired context = %v, want nil: a forced stop is still a successful stop", stopErr)
	}

	if engine.IsRunning() {
		t.Fatal("IsRunning() is true after Stop returned")
	}
	if stillAccepting(addr) {
		t.Fatalf("still accepting connections on %s after Stop", addr)
	}

	// The handler is parked on a gate nothing opens, so the held request can
	// only finish by being cut.
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the request in flight outlived a forced Stop")
	}

	openGate()
	<-held
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("Start after Stop = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after Stop")
	}
}

// Closing a listener is not instantaneous on every transport, so a refusal is
// given a window to appear rather than sampled once.
func stillAccepting(addr string) bool {
	deadline := time.Now().Add(2 * time.Second)
	for {
		if !dialable(addr) {
			return false
		}
		if time.Now().After(deadline) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Start returns nil, not net/http's "server closed", once a graceful Stop ended
// an engine that has served requests, and the engine cannot be started again.
func TestGracefulStopAfterServing(t *testing.T) {
	engine, addr := listenEngine(t)
	engine.Group("").GET("/ping", func(ctx httpx.Context) error {
		return ctx.Text(http.StatusOK, "pong")
	})
	served := make(chan error, 1)
	go func() { served <- engine.Start() }()
	waitReachable(t, engine, addr)
	resp, err := oneShotClient(2 * time.Second).Get("http://" + addr + "/ping")
	if err != nil || resp == nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := engine.Stop(stopCtx); err != nil {
		t.Fatalf("Stop = %v, want nil", err)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("Start after graceful Stop = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after Stop")
	}
	if engine.IsRunning() {
		t.Fatal("IsRunning() is true after Stop")
	}
	if err := startWithTimeout(t, engine); !errors.Is(err, httpx.ErrEngineClosed) {
		t.Fatalf("restart after Stop = %v, want ErrEngineClosed", err)
	}
}

// startWithTimeout fails the test if Start blocks: a closed engine must return immediately.
func startWithTimeout(t *testing.T, engine httpx.Engine) error {
	t.Helper()
	errCh := make(chan error, 1)
	go func() {
		errCh <- engine.Start()
	}()
	select {
	case err := <-errCh:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return; a closed engine must fail immediately")
		return nil
	}
}

// Of two concurrent Start calls one serves and the other fails at once.
func TestConcurrentDoubleStart(t *testing.T) {
	engine, addr := listenEngine(t)
	engine.Group("").GET("/ping", func(ctx httpx.Context) error {
		return ctx.Text(http.StatusOK, "pong")
	})

	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			errs <- engine.Start()
		}()
	}

	var firstErr error
	select {
	case firstErr = <-errs:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent double Start did not return an error from the loser")
	}
	if firstErr == nil {
		t.Fatal("first exiting Start in concurrent double-Start = nil, want error")
	}
	waitReachable(t, engine, addr)

	resp, err := oneShotClient(2 * time.Second).Get("http://" + addr + "/ping")
	if err != nil || resp == nil {
		t.Fatalf("GET /ping: %v", err)
	}
	_ = resp.Body.Close()

	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := engine.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	wg.Wait()
	if secondErr := <-errs; secondErr != nil {
		t.Fatalf("serving Start after Stop = %v, want nil", secondErr)
	}
}
