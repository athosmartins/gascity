package main

// ga-cteherb review 2: regression tests for M2 (the lane honors the tick's
// FS-pressure skip and managed-Dolt preflight), M1 (the lane leaves
// control-dispatcher sessions to the tick) and L2 (per-session backoff after
// a lane start attempt).

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

func setupLanePendingCreate(t *testing.T, store beads.Store) (*CityRuntime, *gatedStartProvider) {
	t.Helper()
	sp := newGatedStartProvider()
	cr := newFastLaneTestRuntime(t, sp, store)
	t.Cleanup(func() { sp.release("worker-1") })
	createNeverStartedPendingCreate(t, store, "worker-1")
	tp := TemplateParams{Command: "worker", SessionName: "worker-1", TemplateName: "worker"}
	cr.fastStart.publishDesired(DesiredStateResult{State: map[string]TemplateParams{"worker-1": tp}})
	return cr, sp
}

// M2: under high FS pressure the tick skips its whole body (no starts); the
// lane must not start sessions behind its back.
func TestFastStartLaneSkipsUnderFSPressure(t *testing.T) {
	cr, sp := setupLanePendingCreate(t, beads.NewMemStore())
	old := fastStartLaneFSPressureHigh
	t.Cleanup(func() { fastStartLaneFSPressureHigh = old })
	fastStartLaneFSPressureHigh = func(io.Writer) bool { return true }

	if got := cr.fastStartLanePass(context.Background()); got != 0 {
		t.Fatalf("fast lane enqueued %d start(s) under high FS pressure, want 0", got)
	}
	noFurtherStart(t, sp, 200*time.Millisecond)

	fastStartLaneFSPressureHigh = func(io.Writer) bool { return false }
	if got := cr.fastStartLanePass(context.Background()); got != 1 {
		t.Fatalf("fast lane enqueued %d start(s) once pressure cleared, want 1", got)
	}
	sp.waitForStarts(t, 1)
}

// M2: while the city's managed Dolt has no published port the tick runs its
// preflight (repair) before any start; the lane must leave starts to it.
func TestFastStartLaneSkipsWhenManagedDoltUnpublished(t *testing.T) {
	t.Setenv("GC_BEADS", "bd")
	cr, sp := setupLanePendingCreate(t, beads.NewMemStore())
	cr.managedDoltOwned = func(string) (bool, error) { return true, nil }
	port := ""
	cr.managedDoltPort = func(string) string { return port }

	if got := cr.fastStartLanePass(context.Background()); got != 0 {
		t.Fatalf("fast lane enqueued %d start(s) with managed Dolt unpublished, want 0", got)
	}
	noFurtherStart(t, sp, 200*time.Millisecond)

	port = "3307"
	if got := cr.fastStartLanePass(context.Background()); got != 1 {
		t.Fatalf("fast lane enqueued %d start(s) once Dolt was published, want 1", got)
	}
	sp.waitForStarts(t, 1)
}

// M1: controlDispatcherTick reconciles control-dispatcher sessions
// synchronously, outside the lane claim; the lane must never pick them.
func TestFastStartLaneLeavesControlDispatcherToTick(t *testing.T) {
	store := beads.NewMemStore()
	sp := newGatedStartProvider()
	cr := newFastLaneTestRuntime(t, sp, store)
	cr.cfg.Agents = append(cr.cfg.Agents, config.Agent{Name: config.ControlDispatcherAgentName})
	t.Cleanup(func() { sp.release("cd-1") })
	session := createNeverStartedPendingCreate(t, store, "cd-1")
	if err := store.SetMetadata(session.ID, "template", config.ControlDispatcherAgentName); err != nil {
		t.Fatal(err)
	}
	tp := TemplateParams{Command: "dispatch", SessionName: "cd-1", TemplateName: config.ControlDispatcherAgentName}
	cr.fastStart.publishDesired(DesiredStateResult{State: map[string]TemplateParams{"cd-1": tp}})

	if got := cr.fastStartLanePass(context.Background()); got != 0 {
		t.Fatalf("fast lane enqueued %d control-dispatcher start(s), want 0", got)
	}
	noFurtherStart(t, sp, 200*time.Millisecond)
}

// L2: a create whose lane start attempt failed must not be retried by the
// lane on every pass (each retry writes a new generation to the store).
func TestFastStartLaneBacksOffAfterFailedAttempt(t *testing.T) {
	store := &stampHookStore{Store: beads.NewMemStore(), failStamp: true}
	cr, sp := setupLanePendingCreate(t, store)
	old := fastStartLaneRetryBackoff
	t.Cleanup(func() { fastStartLaneRetryBackoff = old })
	fastStartLaneRetryBackoff = time.Hour

	if got := cr.fastStartLanePass(context.Background()); got != 0 {
		t.Fatalf("first pass enqueued %d despite the injected failure, want 0", got)
	}
	attempted := 0
	store.mu.Lock()
	store.onStamp = func() { attempted++ }
	store.mu.Unlock()
	if got := cr.fastStartLanePass(context.Background()); got != 0 {
		t.Fatalf("pass inside the backoff enqueued %d, want 0", got)
	}
	if attempted != 0 {
		t.Fatalf("lane retried the failed create %d time(s) inside the backoff window", attempted)
	}

	fastStartLaneRetryBackoff = 0
	if got := cr.fastStartLanePass(context.Background()); got != 1 {
		t.Fatalf("pass after the backoff enqueued %d, want 1", got)
	}
	sp.waitForStarts(t, 1)
}
