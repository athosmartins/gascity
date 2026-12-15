package main

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/orders"
)

// ga-cteherb review 2, M5: gateOpenWorkBounded abandons a gate goroutine on
// timeout/cancel, and that goroutine keeps using the per-dispatch tracking
// index while the next order's gate goroutine uses it too. Concurrent access
// to the index's maps must be safe (a map race is a fatal runtime error that
// kills the supervisor).
func TestOrderDispatchTrackingIndexConcurrentAccessIsSafe(t *testing.T) {
	idx := newOrderDispatchTrackingIndex()
	store := beads.NewMemStore()
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				key := fmt.Sprintf("store:%d", (g+i)%7)
				keys := []string{key}
				stores := []beads.Store{store}
				_, _ = idx.hasOpenTracking(stores, keys, "order:x")
				_, _ = idx.hasOpenWork(stores, keys, "order:x", func([]beads.Store, string) (bool, error) { return false, nil }, true)
				_, _ = idx.lastRunFunc(stores, keys, nil)("order:x")
			}
		}(g)
	}
	wg.Wait()
}

// countingStoreFn counts store opens so a test can see whether the dispatch
// loop kept iterating orders after its context was cancelled.
func TestOrderDispatchStopsLoopWhenContextCancelled(t *testing.T) {
	store := beads.NewMemStore()
	var opens atomic.Int32
	var aa []orders.Order
	for i := 0; i < 20; i++ {
		aa = append(aa, orders.Order{
			Name:     fmt.Sprintf("o%d", i),
			Trigger:  "cooldown",
			Interval: "5m",
			Exec:     "true",
		})
	}
	m := &memoryOrderDispatcher{
		aa: aa,
		storeFn: func(_ execStoreTarget) (beads.Store, error) {
			opens.Add(1)
			return store, nil
		},
		execRun: shellExecRunner,
		rec:     events.Discard,
		stderr:  &syncBuffer{},
		cfg:     &config.City{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.dispatch(ctx, t.TempDir(), time.Now())
	m.drain(context.Background())
	if n := opens.Load(); n != 0 {
		t.Fatalf("dispatch with a cancelled ctx opened %d stores; the loop must stop at once instead of spawning a gate goroutine per order", n)
	}
}
