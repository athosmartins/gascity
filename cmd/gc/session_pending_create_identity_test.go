package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/session/sessiontest"
)

// flakyGetMetaProvider fails the first failCount GetMeta calls with err before
// delegating: a momentarily wedged tmux server over a healthy session (ga-s9sk5).
type flakyGetMetaProvider struct {
	runtime.Provider
	failCount int
	err       error
}

func (f *flakyGetMetaProvider) GetMeta(name, key string) (string, error) {
	if f.failCount > 0 {
		f.failCount--
		return "", f.err
	}
	return f.Provider.GetMeta(name, key)
}

var errTmuxWedged = fmt.Errorf("%w: tmux timed out", runtime.ErrRuntimeUnavailable)

func identityTestInfo() sessionpkg.Info {
	return sessionpkg.Info{
		ID:                  "gc-worker",
		SessionNameMetadata: "worker",
		Generation:          "2",
		InstanceToken:       "tok-worker",
	}
}

func identityTestRuntime(t *testing.T, meta map[string]string) *runtime.Fake {
	t.Helper()
	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), "worker", runtime.Config{}); err != nil {
		t.Fatal(err)
	}
	for k, v := range meta {
		if err := sp.SetMeta("worker", k, v); err != nil {
			t.Fatal(err)
		}
	}
	return sp
}

func TestPendingCreateIdentityRetriesTransientBlankRead(t *testing.T) {
	base := identityTestRuntime(t, map[string]string{"GC_SESSION_ID": "gc-worker", "GC_INSTANCE_TOKEN": "tok-worker"})
	// Exactly the two reads of the first pass fail.
	sp := &flakyGetMetaProvider{Provider: base, failCount: 2, err: errors.New("simulated transient tmux read failure")}

	if !runningSessionMatchesPendingCreateInfo(identityTestInfo(), "worker", sp) {
		t.Fatal("a session whose identity read failed once must still match its own live runtime on the re-read")
	}
}

func TestPendingCreateIdentityBlankAnswerIsNotOurs(t *testing.T) {
	sp := identityTestRuntime(t, nil)

	matched, unreadable := pendingCreateRuntimeIdentityInfo(identityTestInfo(), "worker", sp)
	if matched || unreadable {
		t.Fatalf("matched, unreadable = %v, %v; want false, false: a runtime that answers without identity is still rolled back", matched, unreadable)
	}
}

func TestPendingCreateIdentityPersistentReadFailureIsUnreadable(t *testing.T) {
	sp := &flakyGetMetaProvider{Provider: identityTestRuntime(t, nil), failCount: 100, err: errTmuxWedged}

	matched, unreadable := pendingCreateRuntimeIdentityInfo(identityTestInfo(), "worker", sp)
	if matched || !unreadable {
		t.Fatalf("matched, unreadable = %v, %v; want false, true", matched, unreadable)
	}
}

// A live runtime whose identity cannot be read is not "another session": the
// reconciler must leave the create alone.
func TestReconcileSessionBeads_UnreadableIdentityKeepsPendingCreate(t *testing.T) {
	store := beads.NewMemStore()
	clk := &clock.Fake{Time: time.Date(2026, 4, 26, 12, 1, 45, 0, time.UTC)}
	session, err := store.Create(beads.Bead{
		Title:  "worker",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: creatingMeta(map[string]string{
			"session_name":         "worker",
			"template":             "worker",
			"generation":           "2",
			"continuation_epoch":   "1",
			"instance_token":       "tok-worker",
			"pending_create_claim": "true",
			"last_woke_at":         clk.Now().Format(time.RFC3339),
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	sp := &flakyGetMetaProvider{Provider: identityTestRuntime(t, nil), failCount: 1000, err: errTmuxWedged}
	cfg := &config.City{Agents: []config.Agent{{Name: "worker"}}}
	tp := TemplateParams{Command: "worker", SessionName: "worker", TemplateName: "worker"}

	reconcileSessionBeads(
		context.Background(), []beads.Bead{session}, map[string]TemplateParams{"worker": tp},
		configuredSessionNames(cfg, "test-city", store), cfg, sp, store, nil, nil, nil,
		newDrainTracker(), map[string]int{"worker": 1}, false, map[string]bool{"worker": true}, "test-city",
		nil, clk, events.Discard, time.Minute, 0, ioDiscard{}, ioDiscard{},
	)

	updated, err := store.Get(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status == "closed" {
		t.Fatalf("bead closed (%q) on an identity read that failed", updated.Metadata["close_reason"])
	}
	if updated.Metadata["pending_create_claim"] != "true" {
		t.Fatalf("pending_create_claim = %q, want the claim untouched", updated.Metadata["pending_create_claim"])
	}
}

// The start path meets the same case when the runtime is already up: it must
// defer, not report "session exists" and roll the create back.
func TestExecutePlannedStarts_UnreadableIdentityKeepsPendingCreate(t *testing.T) {
	store := beads.NewMemStore()
	clk := &clock.Fake{Time: time.Date(2026, 4, 26, 12, 1, 45, 0, time.UTC)}
	session, err := store.Create(beads.Bead{
		Title:  "worker",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: creatingMeta(map[string]string{
			"session_name":         "worker",
			"template":             "worker",
			"generation":           "2",
			"continuation_epoch":   "1",
			"instance_token":       "tok-worker",
			"pending_create_claim": "true",
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	sp := &flakyGetMetaProvider{Provider: identityTestRuntime(t, nil), failCount: 1000, err: errTmuxWedged}
	cfg := &config.City{Agents: []config.Agent{{Name: "worker"}}}
	tp := TemplateParams{Command: "worker", SessionName: "worker", TemplateName: "worker"}

	executePlannedStarts(
		context.Background(),
		[]startCandidate{{info: sessiontest.SeedBead(t, session), tp: tp}},
		cfg, map[string]TemplateParams{"worker": tp}, sp, store, "test-city", clk, events.Discard,
		5*time.Second, ioDiscard{}, ioDiscard{},
		withStartStabilityWaiter(immediateStartStabilityWaiter),
		withSessionStaleKeyDetectionWaiter(immediateSessionStaleKeyDetectionWaiter),
	)

	updated, err := store.Get(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status == "closed" {
		t.Fatalf("bead closed (%q) on an identity read that failed", updated.Metadata["close_reason"])
	}
	if updated.Metadata["pending_create_claim"] != "true" {
		t.Fatalf("pending_create_claim = %q, want the claim untouched", updated.Metadata["pending_create_claim"])
	}
}
