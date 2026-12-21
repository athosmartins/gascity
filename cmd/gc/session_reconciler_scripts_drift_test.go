package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/agent"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

var (
	scriptsDriftFreshWorker = config.Agent{Name: "wa-worker", WakeMode: "fresh"}
)

// setupScriptsDrift builds a live session of agentCfg that started with the
// staged scripts tree at one content hash and now sees another. A non-empty
// oldCommand makes the command drift as well. It returns the config the
// reconciler hashes for the live side.
func setupScriptsDrift(t *testing.T, agentCfg config.Agent, oldCommand, state string, stamps map[string]time.Duration) (*reconcilerTestEnv, beads.Bead, runtime.Config) {
	t.Helper()
	const name = "scripts-drift-1"
	copies := func(scriptsHash string) []runtime.CopyEntry {
		return []runtime.CopyEntry{
			{Src: "/city/settings.json", RelDst: ".claude/settings.json", Probed: true, ContentHash: "settings-hash"},
			{Src: "/city/scripts", RelDst: runtime.ScriptsCopyRelDst, Probed: true, ContentHash: scriptsHash},
		}
	}
	tp := TemplateParams{
		Command:      "steady-cmd",
		SessionName:  name,
		TemplateName: agentCfg.Name,
		Hints:        agent.StartupHints{CopyFiles: copies("scripts-new")},
	}
	env := newReconcilerTestEnv()
	env.cfg = &config.City{Agents: []config.Agent{agentCfg}}
	env.desiredState[name] = tp
	_ = env.sp.Start(context.Background(), name, runtime.Config{Command: tp.Command})
	session := env.createSessionBead(name, agentCfg.Name)

	current := sessionCoreConfigForHashInfo(tp, env.sessionInfo(session.ID))
	old := current
	old.CopyFiles = copies("scripts-old")
	if oldCommand != "" {
		old.Command = oldCommand
	}
	breakdown, err := json.Marshal(runtime.CoreFingerprintBreakdown(old))
	if err != nil {
		t.Fatalf("marshaling stored breakdown: %v", err)
	}
	meta := map[string]string{
		"started_config_hash": runtime.CoreFingerprint(old),
		"core_hash_breakdown": string(breakdown),
		"started_live_hash":   runtime.LiveFingerprint(current),
		"state":               state,
	}
	for key, ago := range stamps {
		meta[key] = env.clk.Now().Add(-ago).UTC().Format(time.RFC3339)
	}
	env.setSessionMetadata(&session, meta)
	return env, session, current
}

func requireConfigDriftDrain(t *testing.T, env *reconcilerTestEnv, id string) {
	t.Helper()
	ds := env.dt.get(id)
	if ds == nil {
		t.Fatalf("config drift must still drain; stdout=%s stderr=%s", env.stdout.String(), env.stderr.String())
	}
	if ds.reason != "config-drift" {
		t.Errorf("drain reason = %q, want config-drift", ds.reason)
	}
}

// Past the async-start window, a fresh-wake session whose only drift is the
// staged scripts tree is not drained: that copy is inert for it.
func TestReconcileSessionBeads_ConfigDriftScriptsOnlyDeferredForFreshWake(t *testing.T) {
	past := asyncStartDriftExemptionTimeout + time.Minute
	for _, tc := range []struct {
		name   string
		state  string
		stamps map[string]time.Duration
	}{
		{"committed", "active", map[string]time.Duration{"creation_complete_at": past}},
		{"stuck creating", "creating", map[string]time.Duration{"pending_create_started_at": past}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, session, _ := setupScriptsDrift(t, scriptsDriftFreshWorker, "", tc.state, tc.stamps)
			env.reconcile([]beads.Bead{session})
			if ds := env.dt.get(session.ID); ds != nil {
				t.Fatalf("scripts-only drift must not drain a fresh-wake session, got drain=%+v stderr=%s", ds, env.stderr.String())
			}
		})
	}
}

func TestReconcileSessionBeads_ConfigDriftScriptsAndCommandStillDrainsFreshWake(t *testing.T) {
	env, session, _ := setupScriptsDrift(t, scriptsDriftFreshWorker, "old-cmd", "active",
		map[string]time.Duration{"creation_complete_at": asyncStartDriftExemptionTimeout + time.Minute})
	env.reconcile([]beads.Bead{session})
	requireConfigDriftDrain(t, env, session.ID)
}
