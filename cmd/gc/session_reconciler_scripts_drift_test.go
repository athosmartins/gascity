package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/agent"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

var (
	scriptsDriftFreshWorker = config.Agent{Name: "wa-worker", WakeMode: "fresh"}
	scriptsDriftResumeCrew  = config.Agent{Name: "peter-wa"}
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
// staged scripts tree is not drained: that copy is inert for it. Its baseline
// is left alone: accepting in place is for resume-wake sessions only.
func TestReconcileSessionBeads_ConfigDriftScriptsOnlyDeferredForFreshWake(t *testing.T) {
	past := asyncStartDriftExemptionTimeout + time.Minute
	for _, tc := range []struct {
		name   string
		agent  config.Agent
		state  string
		stamps map[string]time.Duration
	}{
		{"committed", scriptsDriftFreshWorker, "active", map[string]time.Duration{"creation_complete_at": past}},
		{"stuck creating", scriptsDriftFreshWorker, "creating", map[string]time.Duration{"pending_create_started_at": past}},
		{"idle, no start stamp", scriptsDriftFreshWorker, "active", nil},
		{"gate-reviewer without wake_mode", config.Agent{Name: gateReviewerTemplateName}, "active", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, session, _ := setupScriptsDrift(t, tc.agent, "", tc.state, tc.stamps)
			before := env.sessionInfo(session.ID).StartedConfigHash
			env.reconcile([]beads.Bead{session})
			if ds := env.dt.get(session.ID); ds != nil {
				t.Fatalf("scripts-only drift must not drain a fresh-wake session, got drain=%+v stderr=%s", ds, env.stderr.String())
			}
			if got := env.sessionInfo(session.ID).StartedConfigHash; got != before {
				t.Errorf("started_config_hash = %q, want unchanged %q", got, before)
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

// A resume-wake crew session is never drained for a scripts-only drift: the
// core baseline moves to the current config and the live baseline stays.
func TestReconcileSessionBeads_ConfigDriftScriptsOnlyAcceptedInPlaceForResumeWake(t *testing.T) {
	env, session, current := setupScriptsDrift(t, scriptsDriftResumeCrew, "", "active", nil)
	liveBefore := env.sessionInfo(session.ID).StartedLiveHash

	env.reconcile([]beads.Bead{session})

	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("scripts-only drift must not drain a resume-wake session, got drain=%+v stderr=%s", ds, env.stderr.String())
	}
	got := env.sessionInfo(session.ID)
	if want := runtime.CoreFingerprint(current); got.StartedConfigHash != want {
		t.Errorf("started_config_hash = %q, want rebaselined to %q", got.StartedConfigHash, want)
	}
	if got.StartedLiveHash != liveBefore {
		t.Errorf("started_live_hash = %q, want untouched %q", got.StartedLiveHash, liveBefore)
	}
}

// A config-drift drain already under way is canceled once the drift turns out
// to be scripts-only.
func TestReconcileSessionBeads_ConfigDriftScriptsOnlyCancelsBegunDrainForResumeWake(t *testing.T) {
	env, session, _ := setupScriptsDrift(t, scriptsDriftResumeCrew, "", "active", nil)
	if !beginSessionDrainInfo(env.sessionInfo(session.ID), env.sp, env.dt, "config-drift", env.clk, time.Minute) {
		t.Fatal("could not begin the config-drift drain")
	}

	env.reconcile([]beads.Bead{session})

	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("begun config-drift drain must be canceled, got drain=%+v stderr=%s", ds, env.stderr.String())
	}
}

func TestReconcileSessionBeads_ConfigDriftStillDrainsResumeWakeBeyondScriptsOnly(t *testing.T) {
	for _, tc := range []struct {
		name       string
		oldCommand string
		state      string
		stamps     map[string]time.Duration
	}{
		{"command changed too", "old-cmd", "active", nil},
		{"still creating", "", "creating", map[string]time.Duration{"pending_create_started_at": asyncStartDriftExemptionTimeout + time.Minute}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, session, _ := setupScriptsDrift(t, scriptsDriftResumeCrew, tc.oldCommand, tc.state, tc.stamps)
			env.reconcile([]beads.Bead{session})
			requireConfigDriftDrain(t, env, session.ID)
		})
	}
}

// An entry added to or removed from CopyFiles is not a scripts-only drift.
func TestReconcileSessionBeads_ConfigDriftStillDrainsResumeWakeOnStructuralCopyChange(t *testing.T) {
	env, session, _ := setupScriptsDrift(t, scriptsDriftResumeCrew, "", "active", nil)
	tp := env.desiredState["scripts-drift-1"]
	tp.Hints.CopyFiles = append(tp.Hints.CopyFiles, runtime.CopyEntry{Src: "/city/extra", RelDst: "extra"})
	env.desiredState["scripts-drift-1"] = tp

	env.reconcile([]beads.Bead{session})

	requireConfigDriftDrain(t, env, session.ID)
}

type rebaselineErrStore struct{ beads.Store }

func (s rebaselineErrStore) SetMetadataBatch(id string, kvs map[string]string) error {
	if _, ok := kvs["started_config_hash"]; ok {
		return errors.New("write failed")
	}
	return s.Store.SetMetadataBatch(id, kvs)
}

// A session whose baseline cannot be written is neither drained nor marked
// accepted, so the next tick retries.
func TestReconcileSessionBeads_ConfigDriftScriptsOnlyRebaselineFailureKeepsSession(t *testing.T) {
	env, session, _ := setupScriptsDrift(t, scriptsDriftResumeCrew, "", "active", nil)
	before := env.sessionInfo(session.ID).StartedConfigHash
	env.store = rebaselineErrStore{env.store}

	env.reconcile([]beads.Bead{session})

	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("failed rebaseline must not drain, got drain=%+v stderr=%s", ds, env.stderr.String())
	}
	if got := env.sessionInfo(session.ID).StartedConfigHash; got != before {
		t.Errorf("started_config_hash = %q, want unchanged %q", got, before)
	}
}

// A scripts tree that cannot be read is not a drift to accept: an empty hash
// means the read failed, so the stored baseline is kept and nothing is drained.
func TestReconcileSessionBeads_ConfigDriftScriptsUnreadableKeepsBaselineForResumeWake(t *testing.T) {
	env, session, _ := setupScriptsDrift(t, scriptsDriftResumeCrew, "", "active", nil)
	env.desiredState["scripts-drift-1"].Hints.CopyFiles[1].ContentHash = ""
	before := env.sessionInfo(session.ID).StartedConfigHash

	env.reconcile([]beads.Bead{session})

	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("unreadable scripts must not drain, got drain=%+v stderr=%s", ds, env.stderr.String())
	}
	if got := env.sessionInfo(session.ID).StartedConfigHash; got != before {
		t.Errorf("started_config_hash = %q, want unchanged %q", got, before)
	}
	if !strings.Contains(env.stderr.String(), "cannot read .gc/scripts") {
		t.Errorf("stderr must report the failed read, got %q", env.stderr.String())
	}
}

func TestReconcileSessionBeads_ConfigDriftScriptsUnreadableReportedForFreshWake(t *testing.T) {
	env, session, _ := setupScriptsDrift(t, config.Agent{Name: "worker", WakeMode: "fresh"}, "", "active", nil)
	env.desiredState["scripts-drift-1"].Hints.CopyFiles[1].ContentHash = ""
	before := env.sessionInfo(session.ID).StartedConfigHash

	env.reconcile([]beads.Bead{session})

	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("unreadable scripts must not drain, got drain=%+v stderr=%s", ds, env.stderr.String())
	}
	if got := env.sessionInfo(session.ID).StartedConfigHash; got != before {
		t.Errorf("started_config_hash = %q, want unchanged %q", got, before)
	}
	if !strings.Contains(env.stderr.String(), "cannot read .gc/scripts") {
		t.Errorf("stderr must report the failed read, got %q", env.stderr.String())
	}
}
