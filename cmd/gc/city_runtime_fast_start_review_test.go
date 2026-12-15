package main

// ga-cteherb (b): regression tests for the four findings of the adversarial
// review of the fast start lane.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/events"
)

// stampHookStore runs onStamp just before a start writes the in-flight
// lease (last_woke_at) and can fail that write once.
type stampHookStore struct {
	beads.Store
	mu        sync.Mutex
	onStamp   func()
	failStamp bool
}

func (s *stampHookStore) SetMetadataBatch(id string, kvs map[string]string) error {
	if strings.TrimSpace(kvs["last_woke_at"]) != "" {
		s.mu.Lock()
		hook, fail := s.onStamp, s.failStamp
		s.onStamp, s.failStamp = nil, false
		s.mu.Unlock()
		if hook != nil {
			hook()
		}
		if fail {
			return errors.New("injected stamp failure")
		}
	}
	return s.Store.SetMetadataBatch(id, kvs)
}

func tickStartsWithGuard(cr *CityRuntime, store beads.Store, session beads.Bead, tp TemplateParams) int {
	return executePlannedStartsTraced(
		context.Background(),
		[]startCandidate{{session: &session, tp: tp, order: 0}},
		cr.cfg, map[string]TemplateParams{tp.SessionName: tp}, cr.sp, store, "test-city", "",
		clock.Real{}, events.Discard, time.Minute, ioDiscard{}, ioDiscard{}, nil,
		withAsyncStartExecution(),
		withAsyncStartLimiter(cr.asyncStartLimiter),
		withAsyncStartTracker(&cr.asyncStarts),
		cr.startLaneGuardOption(),
	)
}

func noFurtherStart(t *testing.T, sp *gatedStartProvider, within time.Duration) {
	t.Helper()
	select {
	case name := <-sp.startSignals:
		t.Fatalf("session %s was started a second time", name)
	case <-time.After(within):
	}
}

// Finding 1 (HIGH): a tick that begins while the fast lane is executing a
// start, and whose snapshot therefore predates the in-flight stamp, must not
// start the same session again — neither while the lane's start is in
// flight nor after it finished.
func TestFastStartLaneTickBeganMidLaneStartDoesNotDoubleStart(t *testing.T) {
	store := &stampHookStore{Store: beads.NewMemStore()}
	sp := newGatedStartProvider()
	cr := newFastLaneTestRuntime(t, sp, store)
	t.Cleanup(func() { sp.release("worker-1") })
	stale := createNeverStartedPendingCreate(t, store, "worker-1")
	tp := TemplateParams{Command: "worker", SessionName: "worker-1", TemplateName: "worker"}
	cr.fastStart.publishDesired(DesiredStateResult{State: map[string]TemplateParams{"worker-1": tp}})

	// A tick begins (and snapshots the session without last_woke_at) after
	// the lane selected the session but before its stamp is written.
	store.onStamp = func() { cr.fastStart.markTickBegan(time.Now()) }

	if got := cr.fastStartLanePass(context.Background()); got != 1 {
		t.Fatalf("fast lane enqueued %d start(s), want 1", got)
	}
	sp.waitForStarts(t, 1)

	if got := tickStartsWithGuard(cr, store, stale, tp); got != 0 {
		t.Fatalf("tick with a stale snapshot woke %d while the lane start is in flight, want 0", got)
	}
	noFurtherStart(t, sp, 300*time.Millisecond)

	sp.release("worker-1")
	cr.asyncStarts.wg.Wait()
	if got := tickStartsWithGuard(cr, store, stale, tp); got != 0 {
		t.Fatalf("same tick woke %d after the lane start finished, want 0 (its snapshot is stale)", got)
	}
	noFurtherStart(t, sp, 300*time.Millisecond)
}

// Finding 1: the claim is shared both ways — while the tick's own async
// start is in flight the fast lane must not start the session.
func TestFastStartLaneSkipsSessionClaimedByTick(t *testing.T) {
	store := beads.NewMemStore()
	sp := newGatedStartProvider()
	cr := newFastLaneTestRuntime(t, sp, store)
	t.Cleanup(func() { sp.release("worker-1") })
	session := createNeverStartedPendingCreate(t, store, "worker-1")
	tp := TemplateParams{Command: "worker", SessionName: "worker-1", TemplateName: "worker"}
	cr.fastStart.publishDesired(DesiredStateResult{State: map[string]TemplateParams{"worker-1": tp}})
	cr.fastStart.markTickBegan(time.Now())

	if got := tickStartsWithGuard(cr, store, session, tp); got != 1 {
		t.Fatalf("tick woke %d, want 1", got)
	}
	sp.waitForStarts(t, 1)
	if !cr.fastStart.claimed("worker-1") {
		t.Fatal("tick's in-flight start holds no claim")
	}
	// Even with the in-flight stamp gone (e.g. a stale read), the claim
	// alone keeps the lane away.
	if err := store.SetMetadata(session.ID, "last_woke_at", ""); err != nil {
		t.Fatal(err)
	}
	if got := cr.fastStartLanePass(context.Background()); got != 0 {
		t.Fatalf("fast lane enqueued %d start(s) of a session the tick is starting, want 0", got)
	}
	noFurtherStart(t, sp, 300*time.Millisecond)
	sp.release("worker-1")
	cr.asyncStarts.wg.Wait()
	if cr.fastStart.claimed("worker-1") {
		t.Fatal("claim not released after the async start finished")
	}
}

// Finding 2 (MEDIUM): a lane start that never actually ran (here: its
// pre-wake write failed) must not make the tick skip the session.
func TestFastStartLaneFailedLaunchDoesNotStrandSession(t *testing.T) {
	store := &stampHookStore{Store: beads.NewMemStore(), failStamp: true}
	sp := newGatedStartProvider()
	cr := newFastLaneTestRuntime(t, sp, store)
	t.Cleanup(func() { sp.release("worker-1") })
	session := createNeverStartedPendingCreate(t, store, "worker-1")
	tp := TemplateParams{Command: "worker", SessionName: "worker-1", TemplateName: "worker"}
	cr.fastStart.publishDesired(DesiredStateResult{State: map[string]TemplateParams{"worker-1": tp}})
	cr.fastStart.markTickBegan(time.Now().Add(-time.Second))

	if got := cr.fastStartLanePass(context.Background()); got != 0 {
		t.Fatalf("fast lane enqueued %d start(s) despite the failed pre-wake write, want 0", got)
	}
	if cr.fastStart.claimed("worker-1") {
		t.Fatal("failed lane start kept its claim")
	}
	current, err := store.Get(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := tickStartsWithGuard(cr, store, current, tp); got != 1 {
		t.Fatalf("tick woke %d, want 1 (the lane never started it)", got)
	}
	if names := sp.waitForStarts(t, 1); len(names) != 1 || names[0] != "worker-1" {
		t.Fatalf("started = %v, want [worker-1]", names)
	}
}

// Finding 3 (MEDIUM): the fast lane's snapshot reads must not register a
// pending create as "seen by a tick" — that would start its never-started
// lease earlier than the tick alone would.
func TestFastStartLaneDoesNotStartPendingCreateLeaseClock(t *testing.T) {
	resetPendingCreateFirstSeen(t)
	store := beads.NewMemStore()
	sp := newGatedStartProvider()
	cr := newFastLaneTestRuntime(t, sp, store)
	session := createNeverStartedPendingCreate(t, store, "worker-1")
	// Published desired state without this session: the lane reads the
	// snapshot, finds it eligible, but has no template params to start it.
	cr.fastStart.publishDesired(DesiredStateResult{State: map[string]TemplateParams{}})

	if got := cr.fastStartLanePass(context.Background()); got != 0 {
		t.Fatalf("fast lane enqueued %d, want 0", got)
	}
	if at, ok := pendingCreateFirstSeenAt(session); ok {
		t.Fatalf("fast lane registered the create as first seen at %s; only ticks may start the lease clock", at)
	}
}

// Finding 4 (MEDIUM-LOW): while a prepared reload waits for commit, the
// lane must not start sessions on the pre-reload config.
func TestFastStartLaneSkipsWhilePreparedReloadAwaitsCommit(t *testing.T) {
	store := beads.NewMemStore()
	sp := newGatedStartProvider()
	cr := newFastLaneTestRuntime(t, sp, store)
	t.Cleanup(func() { sp.release("worker-1") })
	createNeverStartedPendingCreate(t, store, "worker-1")
	tp := TemplateParams{Command: "worker", SessionName: "worker-1", TemplateName: "worker"}
	cr.fastStart.publishDesired(DesiredStateResult{State: map[string]TemplateParams{"worker-1": tp}})

	cr.reloadPrepActive.Store(true)
	cr.reloadPrepMu.Lock()
	cr.reloadPrepReady = &preparedReload{source: reloadSourceWatch}
	cr.reloadPrepMu.Unlock()
	if got := cr.fastStartLanePass(context.Background()); got != 0 {
		t.Fatalf("fast lane enqueued %d start(s) while a prepared reload awaits commit, want 0", got)
	}
	if cr.takePreparedReload() == nil {
		t.Fatal("prepared reload vanished")
	}
	if got := cr.fastStartLanePass(context.Background()); got != 1 {
		t.Fatalf("fast lane enqueued %d start(s) once no reload is pending, want 1", got)
	}
	sp.waitForStarts(t, 1)
	sp.release("worker-1")
	cr.asyncStarts.wg.Wait()
}

// Finding 4: committing a reload waits for a fast-lane pass that is
// executing starts, and invalidates the desired state the lane would use,
// so no lane start straddles a config swap.
func TestReloadCommitSerializesWithFastLane(t *testing.T) {
	lane := newFastStartLane()
	lane.publishDesired(DesiredStateResult{State: map[string]TemplateParams{}})
	lane.startMu.Lock() // a lane pass is executing starts

	var locked atomic.Bool
	unlocked := make(chan func())
	go func() {
		unlock := lane.lockForReloadCommit()
		locked.Store(true)
		unlocked <- unlock
	}()
	time.Sleep(100 * time.Millisecond)
	if locked.Load() {
		t.Fatal("reload commit did not wait for the in-progress lane pass")
	}
	lane.startMu.Unlock()
	var unlock func()
	select {
	case unlock = <-unlocked:
	case <-time.After(3 * time.Second):
		t.Fatal("reload commit never got the start lock")
	}
	if _, ok := lane.desiredSnapshot(); ok {
		t.Fatal("pre-reload desired state still published to the lane")
	}
	unlock()

	var nilLane *fastStartLane
	nilLane.lockForReloadCommit()() // disabled lane: no-op
}
