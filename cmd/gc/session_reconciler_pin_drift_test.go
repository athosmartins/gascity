package main

import (
	"context"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// ga-84rm: these tests run the full reconcile loop against an in-memory store
// and a fake runtime and assert the drain/restart decision. A pinned crew that
// is not a configured named session used to get a config-drift drain on every
// config_revision bump.

// TestPinnedSessionSparedFromConfigDriftDrain reproduces the exact Oracle/Mila
// case: an alive, idle, NON-named session (no configured_named_session) that is
// pinned (pin_awake=true) whose started_config_hash no longer matches the
// current fingerprint. The unpatched ordinary-session drift branch
// (session_reconciler.go beginSessionDrain "config-drift") drained it; the pin
// guard must defer instead.
func TestPinnedSessionSparedFromConfigDriftDrain(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{Agents: []config.Agent{{Name: "worker"}}}
	env.addRunningWorkerDesiredWithNewConfig()
	session := env.createSessionBead("worker", "worker")
	env.markSessionActive(&session)
	startedHash := runtime.CoreFingerprint(runtime.Config{Command: "test-cmd"})
	env.setSessionMetadata(&session, map[string]string{
		"started_config_hash": startedHash,
		"pin_awake":           "true",
	})

	// Sanity: hashes genuinely differ (real config drift, not a no-op).
	if cur := runtime.CoreFingerprint(runtime.Config{Command: "new-cmd"}); cur == startedHash {
		t.Fatalf("test setup error: stored hash %q must differ from current %q", startedHash, cur)
	}

	env.reconcile([]beads.Bead{session})

	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("ga-84rm: pinned session must NOT be drained on config drift; got drain=%+v stderr=%s",
			ds, env.stderr.String())
	}
}

// TestAttachedSessionSparedFromConfigDriftDrain covers the externally-attached
// (Remote Control tmux client) case for a non-named session.
func TestAttachedSessionSparedFromConfigDriftDrain(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{Agents: []config.Agent{{Name: "worker"}}}
	env.addRunningWorkerDesiredWithNewConfig()
	session := env.createSessionBead("worker", "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		"started_config_hash": runtime.CoreFingerprint(runtime.Config{Command: "test-cmd"}),
	})
	env.sp.SetAttached("worker", true)

	env.reconcile([]beads.Bead{session})

	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("ga-84rm: externally-attached session must NOT be drained on config drift; got drain=%+v stderr=%s",
			ds, env.stderr.String())
	}
}

// TestPinnedNamedSessionSparedFromConfigDriftRestart covers the named-session
// path: a pinned, alive, on_demand named session in drift is neither stopped nor
// started again. The protection is upstream's
// pinnedConfiguredNamedSessionKillProtected (through
// shouldDeferNamedSessionConfigDrift); our non-named pin guard runs after this
// branch. The unpinned case proves the drift does restart without the pin.
func TestPinnedNamedSessionSparedFromConfigDriftRestart(t *testing.T) {
	for _, tc := range []struct {
		pin         string
		wantTouched bool
	}{{pin: "true", wantTouched: false}, {pin: "", wantTouched: true}} {
		t.Run("pin="+tc.pin, func(t *testing.T) {
			env := newReconcilerTestEnv()
			env.cfg = &config.City{
				Workspace:     config.Workspace{Name: "test-city"},
				Agents:        []config.Agent{{Name: "worker", StartCommand: "true"}},
				NamedSessions: []config.NamedSession{{Template: "worker", Mode: "on_demand"}},
			}
			sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
			env.desiredState[sessionName] = TemplateParams{
				Command:                 "new-cmd",
				SessionName:             sessionName,
				TemplateName:            "worker",
				ConfiguredNamedIdentity: "worker",
				ConfiguredNamedMode:     "on_demand",
			}
			_ = env.sp.Start(context.Background(), sessionName, runtime.Config{Command: "test-cmd"})
			session := env.createSessionBead(sessionName, "worker")
			env.markSessionActive(&session)
			env.setSessionMetadata(&session, map[string]string{
				namedSessionMetadataKey:      "true",
				namedSessionIdentityMetadata: "worker",
				namedSessionModeMetadata:     "on_demand",
				"started_config_hash":        runtime.CoreFingerprint(runtime.Config{Command: "test-cmd"}),
				"pin_awake":                  tc.pin,
			})
			before := len(env.sp.Calls)

			env.reconcile([]beads.Bead{session})

			var touched []string
			for _, call := range env.sp.Calls[before:] {
				if call.Method == "Stop" || call.Method == "Start" {
					touched = append(touched, call.Method)
				}
			}
			if ds := env.dt.get(session.ID); ds != nil {
				touched = append(touched, "drain:"+ds.reason)
			}
			if got := len(touched) > 0; got != tc.wantTouched {
				t.Fatalf("pin=%q: stop/start/drain = %v, want any=%v; stderr=%s", tc.pin, touched, tc.wantTouched, env.stderr.String())
			}
		})
	}
}

// TestUnpinnedIdleSessionStillDrainsOnConfigDrift is the negative control: an
// unpinned, unattached, idle, non-named session in drift MUST still drain. This
// guards against the guard over-reaching and pinning everything alive.
func TestUnpinnedIdleSessionStillDrainsOnConfigDrift(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{Agents: []config.Agent{{Name: "worker"}}}
	env.addRunningWorkerDesiredWithNewConfig()
	session := env.createSessionBead("worker", "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		"started_config_hash": runtime.CoreFingerprint(runtime.Config{Command: "test-cmd"}),
	})

	env.reconcile([]beads.Bead{session})

	ds := env.dt.get(session.ID)
	if ds == nil {
		t.Fatalf("ga-84rm control: unpinned idle session SHOULD drain on config drift; stderr=%s",
			env.stderr.String())
	}
	if ds.reason != "config-drift" {
		t.Errorf("drain reason = %q, want config-drift", ds.reason)
	}
}

// TestPinnedSessionConfigDriftDrainAckIsCanceled covers the drain-ack arm: a
// config-drift drain the agent already acknowledged must not stop a session
// that is pinned.
func TestPinnedSessionConfigDriftDrainAckIsCanceled(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{Agents: []config.Agent{{Name: "worker"}}}
	env.addRunningWorkerDesiredWithNewConfig()
	session := env.createSessionBead("worker", "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		"started_config_hash": runtime.CoreFingerprint(runtime.Config{Command: "test-cmd"}),
		"pin_awake":           "true",
		"generation":          "1",
	})
	if err := setReconcilerDrainAckMetadata(env.sp, "worker", &drainState{reason: "config-drift", generation: 1}); err != nil {
		t.Fatalf("setting reconciler drain ack: %v", err)
	}

	env.reconcileWithPoolDesiredAndDrainOps([]beads.Bead{session}, map[string]int{"worker": 1}, newDrainOps(env.sp))

	if !env.sp.IsRunning("worker") {
		t.Fatalf("pinned session must not be stopped by an acked config-drift drain; stderr=%s", env.stderr.String())
	}
	if ack, _ := env.sp.GetMeta("worker", "GC_DRAIN_ACK"); ack != "" {
		t.Fatalf("GC_DRAIN_ACK = %q, want cleared", ack)
	}
}

// TestPinnedSessionConfigDriftAcceptedInPlaceOnWatchReload covers the
// config-watch acceptance pass for an idle, detached, pinned session.
func TestPinnedSessionConfigDriftAcceptedInPlaceOnWatchReload(t *testing.T) {
	for _, tc := range []struct {
		pin  string
		want int
	}{{pin: "true", want: 1}, {pin: "", want: 0}} {
		env := newReconcilerTestEnv()
		env.cfg = &config.City{Agents: []config.Agent{{Name: "worker"}}}
		env.addRunningWorkerDesiredWithNewConfig()
		session := env.createSessionBead("worker", "worker")
		env.markSessionActive(&session)
		env.setSessionMetadata(&session, map[string]string{
			"started_config_hash": runtime.CoreFingerprint(runtime.Config{Command: "test-cmd"}),
			"pin_awake":           tc.pin,
		})

		res := acceptConfigDriftForProtectedSessions(
			sessionFrontDoor(env.store), env.desiredState, reloadSnapshot(t, env.store),
			env.sp, env.dt, env.cfg, configDriftAttachedProbe(env.sp, "", env.store, env.cfg), env.clk, &env.stderr,
		)

		if res.Updated != tc.want {
			t.Errorf("pin_awake=%q: accepted %d sessions, want %d; stderr=%s", tc.pin, res.Updated, tc.want, env.stderr.String())
		}
	}
}
