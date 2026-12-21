package main

import (
	"context"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// reconcileFreshStartDrift runs one tick over a live session of agent whose
// command drifted since it started. stamps maps a metadata key to how long ago
// it was written; state is the raw state metadata.
func reconcileFreshStartDrift(t *testing.T, agent config.Agent, state string, stamps map[string]time.Duration) (*reconcilerTestEnv, beads.Bead) {
	t.Helper()
	const name = "start-drift-1"
	env := newReconcilerTestEnv()
	env.cfg = &config.City{Agents: []config.Agent{agent}}
	env.desiredState[name] = TemplateParams{Command: "new-cmd", SessionName: name, TemplateName: agent.Name}
	_ = env.sp.Start(context.Background(), name, runtime.Config{Command: "new-cmd"})
	session := env.createSessionBead(name, agent.Name)
	started, _ := driftHashes(t)
	meta := map[string]string{"started_config_hash": started, "state": state}
	for key, ago := range stamps {
		meta[key] = env.clk.Now().Add(-ago).UTC().Format(time.RFC3339)
	}
	env.setSessionMetadata(&session, meta)
	env.reconcile([]beads.Bead{session})
	return env, session
}

// A fresh-wake worker that started moments ago has claimed no work yet, so no
// other guard sees it. Draining it for config drift loses the whole dispatch.
// The window is longer than the 1-minute stale-creating one because a start
// against a loaded Dolt exceeds a minute.
func TestReconcileSessionBeads_ConfigDriftDeferredOnFreshWakeAsyncStart(t *testing.T) {
	freshWorker := config.Agent{Name: "wa-worker", WakeMode: "fresh"}
	// A gate-reviewer is exempt by name even without wake_mode=fresh.
	reviewer := config.Agent{Name: gateReviewerTemplateName}
	for _, tc := range []struct {
		name   string
		agent  config.Agent
		state  string
		stamps map[string]time.Duration
	}{
		{"worker still creating", freshWorker, "creating", map[string]time.Duration{"pending_create_started_at": 2 * time.Minute}},
		{"worker committed, work not yet claimed", freshWorker, "active", map[string]time.Duration{"creation_complete_at": 2 * time.Minute}},
		{"gate-reviewer still creating", reviewer, "creating", map[string]time.Duration{"pending_create_started_at": 2 * time.Minute}},
		{"gate-reviewer committed", reviewer, "active", map[string]time.Duration{"creation_complete_at": 2 * time.Minute}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, session := reconcileFreshStartDrift(t, tc.agent, tc.state, tc.stamps)
			if ds := env.dt.get(session.ID); ds != nil {
				t.Fatalf("fresh start must not be drained on config drift, got drain=%+v stderr=%s", ds, env.stderr.String())
			}
		})
	}
}

// The exemption is bounded and scoped: past the window, without a readable
// start stamp, or on a resume-wake agent, drift drains as before.
func TestReconcileSessionBeads_ConfigDriftStillDrainsOutsideFreshWakeAsyncStart(t *testing.T) {
	freshWorker := config.Agent{Name: "wa-worker", WakeMode: "fresh"}
	resumeWorker := config.Agent{Name: "worker"}
	past := asyncStartDriftExemptionTimeout + time.Minute
	for _, tc := range []struct {
		name   string
		agent  config.Agent
		state  string
		stamps map[string]time.Duration
	}{
		{"creating past the window", freshWorker, "creating", map[string]time.Duration{"pending_create_started_at": past}},
		{"committed past the window", freshWorker, "active", map[string]time.Duration{"creation_complete_at": past}},
		{"active with no start stamp", freshWorker, "active", nil},
		{"resume-wake creating", resumeWorker, "creating", map[string]time.Duration{"pending_create_started_at": 2 * time.Minute}},
		{"resume-wake just committed", resumeWorker, "active", map[string]time.Duration{"creation_complete_at": 2 * time.Minute}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, session := reconcileFreshStartDrift(t, tc.agent, tc.state, tc.stamps)
			ds := env.dt.get(session.ID)
			if ds == nil {
				t.Fatalf("config drift must still drain; stdout=%s stderr=%s", env.stdout.String(), env.stderr.String())
			}
			if ds.reason != "config-drift" {
				t.Errorf("drain reason = %q, want config-drift", ds.reason)
			}
		})
	}
}
