package main

import (
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// Regression suite for the config-watch reload disruption bug.
//
// Production symptom ("all sessions suddenly stopped"): editing any watched
// config file bumps config_revision; the internal config-watch reload
// (source="watch") lets the reconciler treat every drifted session as needing
// drain / re-prime / restart, including an attached or always-on one. Unlike
// `gc reload --soft`, the watch path did not accept drift in place.
//
// acceptConfigDriftForProtectedSessions runs on that tick before the reconciler
// and rebaselines the hash of attached, pending-interaction, actively-used and
// always-on named sessions. Idle sessions are left alone and still reconcile.
//
// These tests run the same two-phase order as the tick: the acceptance pass,
// then the full reconcile.

// assertAgentNotReplaced fails when the running agent process was stopped,
// relaunched or started again after the test's single initial Start. IsRunning
// alone cannot tell: a restart within the same tick leaves a running session.
func assertAgentNotReplaced(t *testing.T, env *reconcilerTestEnv, sessionName string) {
	t.Helper()
	starts := 0
	for _, call := range env.sp.Calls {
		if call.Name != sessionName {
			continue
		}
		switch call.Method {
		case "Start":
			starts++
		case "Stop", "Relaunch":
			t.Fatalf("agent process was replaced (%s); stderr=%s", call.Method, env.stderr.String())
		}
	}
	if starts > 1 {
		t.Fatalf("agent process was started %d times; stderr=%s", starts, env.stderr.String())
	}
}

// storedConfigHash reads the durable started_config_hash from the store (not the
// stale in-memory bead) so the test observes what the acceptance pass actually
// wrote.
func storedConfigHash(t *testing.T, store beads.Store, id string) string {
	t.Helper()
	b, err := store.Get(id)
	if err != nil {
		t.Fatalf("reading session bead %s: %v", id, err)
	}
	return b.Metadata["started_config_hash"]
}

// reloadSnapshotBeads re-reads the open session beads for the reconcile phase.
func reloadSnapshotBeads(t *testing.T, store beads.Store) []beads.Bead {
	t.Helper()
	items, err := store.List(beads.ListQuery{Label: sessionBeadLabel})
	if err != nil {
		t.Fatalf("listing session beads: %v", err)
	}
	return items
}

func reloadSnapshot(t *testing.T, store beads.Store) *sessionBeadSnapshot {
	t.Helper()
	snap, err := loadSessionBeadSnapshot(store)
	if err != nil {
		t.Fatalf("loading session snapshot: %v", err)
	}
	return snap
}

// TestAttachedSessionConfigDriftAcceptedInPlaceOnWatchReload: an alive, attached
// (external tmux / Remote Control) session in drift must have its drift accepted
// in place by the watch-reload pass — started_config_hash updated to the current
// hash — and then survive the reconcile with NO drain and NO stop.
func TestAttachedSessionConfigDriftAcceptedInPlaceOnWatchReload(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{Agents: []config.Agent{{Name: "worker"}}}
	env.addRunningWorkerDesiredWithNewConfig()
	session := env.createSessionBead("worker", "worker")
	env.markSessionActive(&session)
	startedHash := runtime.CoreFingerprint(runtime.Config{Command: "test-cmd"})
	env.setSessionMetadata(&session, map[string]string{
		"started_config_hash": startedHash,
	})
	env.sp.SetAttached("worker", true)

	// Phase 1: watch-reload protected-drift acceptance (what the tick runs
	// before the reconciler when configChanged and the reload is not --soft).
	res := acceptConfigDriftForProtectedSessions(
		sessionFrontDoor(env.store), env.desiredState, reloadSnapshot(t, env.store),
		env.sp, env.dt, env.cfg, configDriftAttachedProbe(env.sp, "", env.store, env.cfg), env.clk, &env.stderr,
	)
	if res.Updated != 1 {
		t.Fatalf("attached session drift must be accepted in place; updated=%d stderr=%s", res.Updated, env.stderr.String())
	}
	got := storedConfigHash(t, env.store, session.ID)
	if got == startedHash || got == "" {
		t.Fatalf("started_config_hash must be rebaselined off the stale hash; got=%q stale=%q", got, startedHash)
	}

	// Phase 2: reconcile with the post-acceptance bead — reconciler sees no
	// drift, so no drain / re-prime / restart.
	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("attached session must NOT be drained by acceptance pass; got %+v", ds)
	}
	env.reconcile(reloadSnapshotBeads(t, env.store))
	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("attached session must NOT drain on config drift after acceptance; got drain=%+v stderr=%s", ds, env.stderr.String())
	}
	assertAgentNotReplaced(t, env, "worker")
}

// newIdleUnpinnedAlwaysNamedDriftEnv builds an alive, idle, unpinned,
// unattached always-on named session (mode="always") whose started_config_hash
// no longer matches the current config. It sets none of the other protective
// signals:
//   - no pin_awake
//   - no sp.SetAttached, so IsAttached reads false
//   - no sp.SetActivity, so there is no recent activity (markSessionActive only
//     writes bead metadata)
//
// Only the probe-independent mode=="always" rule can protect this session.
func newIdleUnpinnedAlwaysNamedDriftEnv(t *testing.T) (*reconcilerTestEnv, beads.Bead, string, string) {
	t.Helper()
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "worker", StartCommand: "true"}},
		NamedSessions: []config.NamedSession{{Template: "worker", Mode: "always"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		Command:                 "new-cmd",
		SessionName:             sessionName,
		TemplateName:            "worker",
		ConfiguredNamedIdentity: "worker",
		ConfiguredNamedMode:     "always",
	}
	if err := env.sp.Start(t.Context(), sessionName, runtime.Config{Command: "new-cmd"}); err != nil {
		t.Fatalf("starting named session: %v", err)
	}
	session := env.createSessionBead(sessionName, "worker")
	env.markSessionActive(&session)
	startedHash := runtime.CoreFingerprint(runtime.Config{Command: "test-cmd"})
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "always",
		"started_config_hash":        startedHash,
		// NO pin_awake. NO attach. NO activity. Genuinely idle.
	})
	// Sanity: this is real drift, and the session is genuinely not attached so
	// the test cannot pass by accident via the attach/pin guard.
	if cur := runtime.CoreFingerprint(runtime.Config{Command: "new-cmd"}); cur == startedHash {
		t.Fatalf("test setup error: stored hash %q must differ from current", startedHash)
	}
	if env.sp.IsAttached(sessionName) {
		t.Fatalf("test setup error: session must NOT be attached (the whole point)")
	}
	return env, session, sessionName, startedHash
}

// TestIdleUnpinnedAlwaysNamedSessionNotDisruptedOnConfigChangedTick reproduces
// the catastrophic path on the CONFIG-CHANGED tick: the watch-reload acceptance
// pass must protect the idle, unpinned, unattached always-named Mayor (via the
// probe-independent mode=="always" clause) and rebaseline its hash, so the
// following reconcile sees no drift and never kills / re-primes / drains it.
func TestIdleUnpinnedAlwaysNamedSessionNotDisruptedOnConfigChangedTick(t *testing.T) {
	env, session, sessionName, startedHash := newIdleUnpinnedAlwaysNamedDriftEnv(t)

	// Phase 1: config-changed tick → protected-drift acceptance pass.
	res := acceptConfigDriftForProtectedSessions(
		sessionFrontDoor(env.store), env.desiredState, reloadSnapshot(t, env.store),
		env.sp, env.dt, env.cfg, configDriftAttachedProbe(env.sp, "", env.store, env.cfg), env.clk, &env.stderr,
	)
	if res.Updated != 1 {
		t.Fatalf("idle unpinned always-named session drift must be accepted in place (mode=always clause); updated=%d stderr=%s", res.Updated, env.stderr.String())
	}
	if got := storedConfigHash(t, env.store, session.ID); got == startedHash || got == "" {
		t.Fatalf("always-named session hash must be rebaselined off the stale hash; got=%q stale=%q", got, startedHash)
	}

	// Phase 2: reconcile with the post-acceptance bead — no drift, no disruption.
	env.reconcile(reloadSnapshotBeads(t, env.store))
	if !env.sp.IsRunning(sessionName) {
		t.Fatalf("idle unpinned always-named session must NOT be restarted/killed (re-primed) on config drift; stderr=%s", env.stderr.String())
	}
	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("idle unpinned always-named session must NOT be drained on config drift; got drain=%+v stderr=%s", ds, env.stderr.String())
	}
	assertAgentNotReplaced(t, env, sessionName)
}

// TestIdleUnpinnedAlwaysNamedSessionNotResetOutOfBand is the test the review
// said was missing. It exercises the OUT-OF-BAND (non-configChanged) steady-state
// tick: drift surfaces WITHOUT the acceptance pass running first (stale hash
// carried in from session start, or drift only actionable after an idle/detach
// transition). The reconciler reaches its drift-reset decision directly. The
// short-circuit in the named-session reset block (sessionProtectedFromConfigDrift
// → silentRebaselineSessionHashes) must soft-accept in place — NOT kill / re-prime
// / drain. On the unpatched reconciler this session hits
// resetConfiguredNamedSessionForConfigDrift and dies.
func TestIdleUnpinnedAlwaysNamedSessionNotResetOutOfBand(t *testing.T) {
	env, session, sessionName, startedHash := newIdleUnpinnedAlwaysNamedDriftEnv(t)

	// NO acceptance pass — straight into the reconciler on a steady-state tick.
	env.reconcile([]beads.Bead{session})
	assertAgentNotReplaced(t, env, sessionName)

	if !env.sp.IsRunning(sessionName) {
		t.Fatalf("out-of-band: idle unpinned always-named session must NOT be restarted/killed on config drift; stderr=%s", env.stderr.String())
	}
	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("out-of-band: idle unpinned always-named session must NOT be drained on config drift; got drain=%+v stderr=%s", ds, env.stderr.String())
	}
	// The short-circuit soft-accepts in place: the durable hash must be
	// rebaselined so the session does not re-trigger drift every subsequent tick.
	if got := storedConfigHash(t, env.store, session.ID); got == startedHash || got == "" {
		t.Fatalf("out-of-band: always-named session hash must be rebaselined in place; got=%q stale=%q", got, startedHash)
	}

	// A second steady-state tick must be stable too (no flap, no disruption).
	env.reconcile(reloadSnapshotBeads(t, env.store))
	assertAgentNotReplaced(t, env, sessionName)
	if !env.sp.IsRunning(sessionName) {
		t.Fatalf("out-of-band: always-named session must stay running on a follow-up steady-state tick; stderr=%s", env.stderr.String())
	}
	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("out-of-band: always-named session must NOT drain on a follow-up steady-state tick; got drain=%+v stderr=%s", ds, env.stderr.String())
	}
}

// TestIdleSessionConfigDriftNotAcceptedAndStillDrains is the negative control:
// an unpinned, unattached, idle, non-named session in drift must NOT be accepted
// in place by the protected-drift pass (so the fix doesn't over-reach and pin
// everything alive) and MUST still drain when the reconciler runs — preserving
// normal config-drift reconciliation for genuinely idle sessions.
func TestIdleSessionConfigDriftNotAcceptedAndStillDrains(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{Agents: []config.Agent{{Name: "worker"}}}
	env.addRunningWorkerDesiredWithNewConfig()
	session := env.createSessionBead("worker", "worker")
	env.markSessionActive(&session)
	startedHash := runtime.CoreFingerprint(runtime.Config{Command: "test-cmd"})
	env.setSessionMetadata(&session, map[string]string{
		"started_config_hash": startedHash,
	})
	// No attach, no pin, no pending interaction → not protected.

	res := acceptConfigDriftForProtectedSessions(
		sessionFrontDoor(env.store), env.desiredState, reloadSnapshot(t, env.store),
		env.sp, env.dt, env.cfg, configDriftAttachedProbe(env.sp, "", env.store, env.cfg), env.clk, &env.stderr,
	)
	if res.Updated != 0 {
		t.Fatalf("idle session drift must NOT be accepted in place; updated=%d", res.Updated)
	}
	if got := storedConfigHash(t, env.store, session.ID); got != startedHash {
		t.Fatalf("idle session hash must be left untouched for the reconciler; got=%q want=%q", got, startedHash)
	}

	env.reconcile(reloadSnapshotBeads(t, env.store))
	ds := env.dt.get(session.ID)
	if ds == nil {
		t.Fatalf("idle session SHOULD drain on config drift; stderr=%s", env.stderr.String())
	}
	if ds.reason != "config-drift" {
		t.Errorf("idle drain reason = %q, want config-drift", ds.reason)
	}
}

// TestAlwaysNamedOutOfBandAcceptKeepsLiveDriftDetectable: accepting core drift
// in place must not also swallow a session_live change, which the next tick
// re-applies without restarting anything.
func TestAlwaysNamedOutOfBandAcceptKeepsLiveDriftDetectable(t *testing.T) {
	env, session, sessionName, _ := newIdleUnpinnedAlwaysNamedDriftEnv(t)
	staleLive := runtime.LiveFingerprint(runtime.Config{SessionLive: []string{"old-live"}})
	env.setSessionMetadata(&session, map[string]string{"started_live_hash": staleLive})
	liveHash := func() string {
		got, err := env.store.Get(session.ID)
		if err != nil {
			t.Fatalf("reading session bead: %v", err)
		}
		return got.Metadata["started_live_hash"]
	}

	env.reconcile([]beads.Bead{session})
	if got := liveHash(); got != staleLive {
		t.Fatalf("started_live_hash = %q after the in-place accept, want stale %q (live drift must stay detectable)", got, staleLive)
	}

	env.reconcile(reloadSnapshotBeads(t, env.store))
	if got := liveHash(); got == staleLive {
		t.Fatalf("live drift was not re-applied on the next tick; stderr=%s", env.stderr.String())
	}
	assertAgentNotReplaced(t, env, sessionName)
}

// TestIdleAlwaysNamedSessionNotRelaunchedOnLaunchOnlyDrift: a relaunch in the
// warm box replaces the agent process, so it is as disruptive as a restart.
func TestIdleAlwaysNamedSessionNotRelaunchedOnLaunchOnlyDrift(t *testing.T) {
	env, session, sessionName, startedHash := newIdleUnpinnedAlwaysNamedDriftEnv(t)
	current := runtime.Config{Command: "new-cmd"}
	env.setSessionMetadata(&session, map[string]string{
		"started_provision_hash": runtime.ProvisionFingerprint(current),
		"started_launch_hash":    runtime.LaunchFingerprint(runtime.Config{Command: "test-cmd"}),
	})

	env.reconcile([]beads.Bead{session})

	assertAgentNotReplaced(t, env, sessionName)
	if !env.sp.IsRunning(sessionName) {
		t.Fatalf("session must stay running; stderr=%s", env.stderr.String())
	}
	if got := storedConfigHash(t, env.store, session.ID); got == startedHash || got == "" {
		t.Fatalf("hash must be rebaselined in place; got=%q stale=%q", got, startedHash)
	}
}
