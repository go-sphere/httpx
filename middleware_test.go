package httpx

import (
	"context"
	"sync"
	"testing"
)

func TestMiddlewareChainIgnoresNil(t *testing.T) {
	chain := NewMiddlewareChain()
	chain.Use(nil, nil)
	if got := chain.Own(); len(got) != 0 {
		t.Fatalf("Own() after nil Use = %d, want 0", len(got))
	}
}

func TestMiddlewareFallbackHandlerSingleLoad(t *testing.T) {
	chain := NewMiddlewareChain()
	leaf := func(Context) error { return nil }
	fb := NewMiddlewareFallback(chain, leaf)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 100 {
			chain.Use(func(next Handler) Handler {
				return func(c Context) error { return next(c) }
			})
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			if h := fb.Handler(); h == nil {
				t.Error("Handler() = nil")
				return
			}
		}
	}()
	wg.Wait()

	// Final call after mutations must see the latest chain snapshot.
	finalCalls := 0
	chain2 := NewMiddlewareChain()
	fb2 := NewMiddlewareFallback(chain2, func(Context) error { return nil })
	_ = fb2.Handler()
	chain2.Use(func(next Handler) Handler {
		return func(c Context) error {
			finalCalls++
			return next(c)
		}
	})
	_ = fb2.Handler()(nopContext{})
	if finalCalls != 1 {
		t.Fatalf("finalCalls = %d, want 1", finalCalls)
	}
}

type nopContext struct{ ctxEmbed }

func (nopContext) Context() context.Context { return context.Background() }
