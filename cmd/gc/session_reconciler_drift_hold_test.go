package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// A drift that is held off (interactive crew, pinned session) stays pending for
// as long as the session lives. Holding it off must not take the session out of
// the rest of the tick: that is where `gc session suspend` stops the runtime.

// suspendSessionMetadata writes what a managed `gc session suspend` writes.
func suspendSessionMetadata(env *reconcilerTestEnv, session *beads.Bead) {
	env.setSessionMetadata(session, map[string]string{
		"held_until":   env.clk.Now().Add(indefiniteHoldDuration).UTC().Format(time.RFC3339),
		"sleep_intent": "user-hold",
		"state":        "suspended",
	})
}

// namedDriftEnv wires an alive named session in config drift.
func namedDriftEnv(command string, meta map[string]string) (*reconcilerTestEnv, beads.Bead) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "worker", StartCommand: "true"}},
		NamedSessions: []config.NamedSession{{Template: "worker", Mode: "on_demand"}},
	}
	name := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[name] = TemplateParams{
		Command:                 command,
		SessionName:             name,
		TemplateName:            "worker",
		ConfiguredNamedIdentity: "worker",
		ConfiguredNamedMode:     "on_demand",
	}
	_ = env.sp.Start(context.Background(), name, runtime.Config{Command: command})
	session := env.createSessionBead(name, "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "on_demand",
		"started_config_hash":        runtime.CoreFingerprint(runtime.Config{Command: "old-cmd"}),
	})
	env.setSessionMetadata(&session, meta)
	return env, session
}

func TestSuspendStopsSessionWithHeldConfigDrift(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (*reconcilerTestEnv, beads.Bead)
	}{
		{name: "interactive crew", setup: func(t *testing.T) (*reconcilerTestEnv, beads.Bead) {
			return setupCrewDrift(t, config.Agent{Name: crewTemplate}, crewTemplateParams(rcCrewCommand), commandDrift)
		}},
		{name: "pinned session", setup: func(t *testing.T) (*reconcilerTestEnv, beads.Bead) {
			env, session := setupCrewDrift(t, config.Agent{Name: crewTemplate}, crewTemplateParams(plainCrewCommand), commandDrift)
			env.setSessionMetadata(&session, map[string]string{"pin_awake": "true"})
			return env, session
		}},
		{name: "named interactive crew", setup: func(*testing.T) (*reconcilerTestEnv, beads.Bead) {
			return namedDriftEnv(rcCrewCommand, nil)
		}},
		{name: "pinned named session", setup: func(*testing.T) (*reconcilerTestEnv, beads.Bead) {
			return namedDriftEnv(plainCrewCommand, map[string]string{"pin_awake": "true"})
		}},
	} {
		t.Run(tc.name+"/not suspended", func(t *testing.T) {
			env, session := tc.setup(t)
			staleHash := storedConfigHash(t, env.store, session.ID)

			// Two ticks: the second sees what the first one wrote.
			for range 2 {
				env.reconcile([]beads.Bead{session})
				if ds := env.dt.get(session.ID); ds != nil {
					t.Fatalf("held drift must not drain the session; drain=%+v stderr=%s", ds, env.stderr.String())
				}
				fresh, err := env.store.Get(session.ID)
				if err != nil {
					t.Fatal(err)
				}
				session = fresh
			}
			if !env.sp.IsRunning(env.sessionInfo(session.ID).SessionNameMetadata) {
				t.Fatalf("held drift must keep the runtime; stderr=%s", env.stderr.String())
			}
			if got := storedConfigHash(t, env.store, session.ID); got != staleHash {
				t.Fatalf("the drift must stay pending; stored=%q want %q", got, staleHash)
			}
		})
		t.Run(tc.name, func(t *testing.T) {
			env, session := tc.setup(t)
			suspendSessionMetadata(env, &session)
			staleHash := storedConfigHash(t, env.store, session.ID)

			env.reconcile([]beads.Bead{session})

			ds := env.dt.get(session.ID)
			if ds == nil || ds.reason != "user-hold" {
				t.Fatalf("suspended session must be drained for user-hold; drain=%+v stderr=%s", ds, env.stderr.String())
			}
			if got := storedConfigHash(t, env.store, session.ID); got != staleHash {
				t.Fatalf("the drift must stay pending; stored=%q want %q", got, staleHash)
			}
		})
	}
}

// The orphan drain also spares pinned sessions; a suspended one is not spared.
func TestSuspendStopsPinnedSessionOutsideDesiredState(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "worker", StartCommand: "true", MaxActiveSessions: intPtr(2)}},
	}
	_ = env.sp.Start(context.Background(), "worker-bd-123", runtime.Config{Command: "true"})
	session := env.createSessionBead("worker-bd-123", "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		poolManagedMetadataKey: boolMetadata(true),
		"pin_awake":            "true",
	})
	suspendSessionMetadata(env, &session)

	env.reconcile([]beads.Bead{session})

	if env.dt.get(session.ID) == nil {
		t.Fatalf("suspended pinned session must be drained; stderr=%s", env.stderr.String())
	}
}

// An unreadable suspension state file must neither wake a pinned session (its
// agent may be suspended there) nor drain it.
func TestPinUnreadableSuspensionStateIsInert(t *testing.T) {
	cityPath := t.TempDir()
	stateFile := citylayout.SuspensionStateFile(cityPath)
	if err := os.MkdirAll(filepath.Dir(stateFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stateFile, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "worker", StartCommand: "true", MaxActiveSessions: intPtr(2)}},
	}
	_ = env.sp.Start(context.Background(), "worker-bd-123", runtime.Config{Command: "true"})
	session := env.createSessionBead("worker-bd-123", "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		poolManagedMetadataKey: boolMetadata(true),
		"pin_awake":            "true",
	})

	wakes, err := pinWakesSession(env.cfg, cityPath, env.sessionInfo(session.ID))
	if wakes || err == nil {
		t.Fatalf("pinWakesSession = %v, %v; want false and the read error", wakes, err)
	}

	reconcileSessionBeadsAtPath(
		context.Background(), cityPath, []beads.Bead{session}, env.desiredState,
		configuredSessionNames(env.cfg, "", env.store), env.cfg, env.sp,
		env.store, nil, nil, nil, nil, env.dt, map[string]int{}, false, nil, "",
		nil, env.clk, env.rec, 0, 0, &env.stdout, &env.stderr,
		env.startOptions...,
	)
	if env.dt.get(session.ID) != nil {
		t.Fatalf("pinned session must not be drained; stderr=%s", env.stderr.String())
	}
}
