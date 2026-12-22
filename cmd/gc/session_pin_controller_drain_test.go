package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// pinDrainEnv drives whole ticks (desired state, sweep, reconcile with real
// drain ops) over one running pool session.
type pinDrainEnv struct {
	*reconcilerTestEnv
	t        *testing.T
	cityPath string
	id       string
	// provider overrides e.sp for the reconcile pass when set.
	provider runtime.Provider
}

const pinDrainSession = "worker-bd-123"

func newPinDrainEnv(t *testing.T, pin string) *pinDrainEnv {
	t.Helper()
	env := newReconcilerTestEnv()
	env.clk.Time = time.Now().UTC()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:              "worker",
			StartCommand:      "true",
			MinActiveSessions: intPtr(0),
			MaxActiveSessions: intPtr(2),
			ScaleCheck:        "echo 0",
		}},
	}
	meta := map[string]string{
		"session_name":         pinDrainSession,
		"template":             "worker",
		"agent_name":           "worker",
		"pool_slot":            "1",
		poolManagedMetadataKey: boolMetadata(true),
		"state":                "active",
		"session_key":          "conversation-1",
		"continuation_epoch":   "1",
		"generation":           "1",
		"instance_token":       "token-1",
		"last_woke_at":         env.clk.Now().Add(-time.Hour).Format(time.RFC3339),
	}
	if pin != "" {
		meta["pin_awake"] = pin
	}
	bead, err := env.store.Create(beads.Bead{
		Title:    "worker",
		Type:     sessionBeadType,
		Labels:   []string{sessionBeadLabel, "agent:worker"},
		Metadata: meta,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := env.sp.Start(context.Background(), pinDrainSession, runtime.Config{Command: "true"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := env.sp.SetMeta(pinDrainSession, "GC_INSTANCE_TOKEN", "token-1"); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	return &pinDrainEnv{reconcilerTestEnv: env, t: t, cityPath: t.TempDir(), id: bead.ID}
}

func (e *pinDrainEnv) bead() beads.Bead {
	e.t.Helper()
	got, err := e.store.Get(e.id)
	if err != nil {
		e.t.Fatalf("Get: %v", err)
	}
	return got
}

func (e *pinDrainEnv) tick() {
	e.t.Helper()
	result := buildDesiredState("test-city", e.cityPath, e.clk.Now(), e.cfg, e.sp, e.store, io.Discard)
	snapshot, err := loadSessionBeadSnapshot(e.store)
	if err != nil {
		e.t.Fatalf("loadSessionBeadSnapshot: %v", err)
	}
	sweepUndesiredPoolSessionBeads(e.cityPath, beads.SessionStore{Store: e.store}, nil, snapshot, result.State, e.cfg, e.sp, false)
	snapshot, err = loadSessionBeadSnapshot(e.store)
	if err != nil {
		e.t.Fatalf("loadSessionBeadSnapshot: %v", err)
	}
	current, err := e.store.List(beads.ListQuery{Label: sessionBeadLabel})
	if err != nil {
		e.t.Fatalf("List: %v", err)
	}
	e.desiredState = result.State
	var sp runtime.Provider = e.sp
	if e.provider != nil {
		sp = e.provider
	}
	reconcileSessionBeads(
		context.Background(), current, e.desiredState, configuredSessionNames(e.cfg, "", e.store), e.cfg, sp,
		e.store, newDrainOps(sp), nil, nil, e.dt, PoolDesiredCounts(ComputePoolDesiredStates(e.cfg, nil, snapshot.OpenInfos(), result.ScaleCheckCounts)), false, nil, "test-city",
		nil, e.clk, e.rec, 0, 0, &e.stdout, &e.stderr,
		e.startOptions...,
	)
}

// run ticks n times, letting a queued asynchronous stop land between ticks.
func (e *pinDrainEnv) run(n int) {
	e.t.Helper()
	for range n {
		e.tick()
		if isDrainAckStopPendingInfo(e.sessionInfo(e.id)) {
			deadline := time.Now().Add(5 * time.Second)
			for e.sp.IsRunning(pinDrainSession) {
				if time.Now().After(deadline) {
					e.t.Fatalf("queued stop never landed; stderr=%s", e.stderr.String())
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		e.clk.Time = e.clk.Time.Add(30 * time.Second)
	}
}

// A controller drain stops a pinned session's runtime and nothing else: the
// bead stays open and asleep with its conversation, tick after tick, and comes
// back once the reason for the drain is gone.
func TestControllerDrainParksPinnedPoolSession(t *testing.T) {
	suspendAgent := func(on bool) func(*pinDrainEnv) {
		return func(e *pinDrainEnv) { e.cfg.Agents[0].Suspended = on }
	}
	suspendRig := func(on bool) func(*pinDrainEnv) {
		return func(e *pinDrainEnv) {
			e.cfg.Agents[0].Dir = "frontend"
			e.cfg.Rigs = []config.Rig{{Name: "frontend", Path: e.cityPath + "/frontend", Suspended: on}}
			b := e.bead()
			e.setSessionMetadata(&b, map[string]string{"template": "frontend/worker", "agent_name": "frontend/worker"})
		}
	}
	suspendCity := func(on bool) func(*pinDrainEnv) {
		return func(e *pinDrainEnv) { e.cfg.Workspace.Suspended = on }
	}
	suspendSession := func(e *pinDrainEnv) {
		b := e.bead()
		suspendSessionMetadata(e.reconcilerTestEnv, &b)
	}
	wakeSession := func(e *pinDrainEnv) {
		if _, err := sessionFrontDoor(e.store).WakeSession(e.id, e.clk.Now().UTC(), session.WakeOpts{}); err != nil {
			e.t.Fatalf("WakeSession: %v", err)
		}
	}
	// Suspending a session that is already asleep drains nothing; the bead must
	// be kept all the same.
	suspendAsleep := func(sleepReason string) func(*pinDrainEnv) {
		return func(e *pinDrainEnv) {
			if err := e.sp.Stop(pinDrainSession); err != nil {
				e.t.Fatalf("Stop: %v", err)
			}
			b := e.bead()
			e.setSessionMetadata(&b, map[string]string{
				"state":        "asleep",
				"sleep_reason": sleepReason,
				"last_woke_at": "",
				"slept_at":     e.clk.Now().UTC().Format(time.RFC3339),
			})
			suspendSession(e)
		}
	}
	for _, tc := range []struct {
		name    string
		suspend func(*pinDrainEnv)
		resume  func(*pinDrainEnv)
	}{
		{name: "agent suspended", suspend: suspendAgent(true), resume: suspendAgent(false)},
		{name: "rig suspended", suspend: suspendRig(true), resume: suspendRig(false)},
		{name: "city suspended", suspend: suspendCity(true), resume: suspendCity(false)},
		{name: "gc session suspend", suspend: suspendSession, resume: wakeSession},
		{name: "gc session suspend, asleep after city stop", suspend: suspendAsleep("city-stop"), resume: wakeSession},
		{name: "gc session suspend, asleep idle", suspend: suspendAsleep("idle"), resume: wakeSession},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newPinDrainEnv(t, "true")
			tc.suspend(env)

			env.run(8)

			got := env.bead()
			if got.Status == "closed" {
				t.Fatalf("pinned bead closed (close_reason=%q)\nstdout:\n%s\nstderr:\n%s", got.Metadata["close_reason"], env.stdout.String(), env.stderr.String())
			}
			if env.sp.IsRunning(pinDrainSession) {
				t.Fatalf("suspended session still running; metadata=%v\nstderr:\n%s", got.Metadata, env.stderr.String())
			}
			if state, reason := got.Metadata["state"], got.Metadata["sleep_reason"]; state != "asleep" || reason == "" || reason == "drained" {
				t.Fatalf("state=%q sleep_reason=%q, want asleep with the drain's reason", state, reason)
			}
			if got.Metadata["session_key"] != "conversation-1" {
				t.Fatalf("session_key = %q, want the parked conversation", got.Metadata["session_key"])
			}

			tc.resume(env)
			env.run(3)

			got = env.bead()
			if got.Status == "closed" || !env.sp.IsRunning(pinDrainSession) {
				t.Fatalf("resumed session: status=%q running=%v metadata=%v\nstderr:\n%s", got.Status, env.sp.IsRunning(pinDrainSession), got.Metadata, env.stderr.String())
			}
			if got.Metadata["session_key"] != "conversation-1" {
				t.Fatalf("session_key = %q after resume, want the parked conversation", got.Metadata["session_key"])
			}
		})
		t.Run(tc.name+"/unpinned", func(t *testing.T) {
			env := newPinDrainEnv(t, "")
			tc.suspend(env)

			env.run(8)

			if got := env.bead(); got.Status != "closed" {
				t.Fatalf("unpinned bead stayed open: %v\nstderr:\n%s", got.Metadata, env.stderr.String())
			}
		})
	}
}

// The pin does not outrank the session's own drain-ack.
func TestSelfDrainAckStillRetiresPinnedPoolSession(t *testing.T) {
	env := newPinDrainEnv(t, "true")
	if err := newDrainOps(env.sp).setDrainAck(pinDrainSession); err != nil {
		t.Fatalf("setDrainAck: %v", err)
	}

	env.run(4)

	if got := env.bead(); got.Status != "closed" {
		t.Fatalf("self-drained pinned bead stayed open: %v\nstderr:\n%s", got.Metadata, env.stderr.String())
	}
}

// unreadableAckOrigin fails the read of who acknowledged a drain, and nothing
// else.
type unreadableAckOrigin struct{ *runtime.Fake }

func (p unreadableAckOrigin) GetMeta(name, key string) (string, error) {
	if key == reconcilerDrainAckSourceKey {
		return "", errors.New("provider read failed")
	}
	return p.Fake.GetMeta(name, key)
}

// With the origin unreadable the controller cannot tell its own drain from a
// self-drain, and must not close the pinned bead on that.
func TestUnreadableDrainAckOriginDoesNotClosePinnedSession(t *testing.T) {
	e := newPinDrainEnv(t, "true")
	e.cfg.Agents[0].Suspended = true
	e.provider = unreadableAckOrigin{e.sp}

	e.run(8)
	if got := e.bead(); got.Status == "closed" {
		t.Fatalf("pinned bead closed (close_reason=%q)", got.Metadata["close_reason"])
	}
	if !strings.Contains(e.stderr.String(), "drain-ack origin unread") {
		t.Fatalf("the unreadable origin never reached the finalize; stderr=%s", e.stderr.String())
	}

	e.provider = nil
	e.run(8)
	got := e.bead()
	if got.Status == "closed" || got.Metadata["state"] != "asleep" || e.sp.IsRunning(pinDrainSession) {
		t.Errorf("after the read recovers: status=%q state=%q running=%v, want open, asleep, stopped",
			got.Status, got.Metadata["state"], e.sp.IsRunning(pinDrainSession))
	}
}
