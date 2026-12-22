package main

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/session"
)

// ga-esorlre.6, end to end: build desired state, sweep, reconcile. The sweep
// alone is not the property: the reconciler runs in the same tick over the same
// open beads, so a bead the sweep keeps can still be closed right after it.
func TestPinnedPoolSessionSurvivesTickAndWakes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		max       int
		pin       string
		suspended bool
		wantOpen  bool
		wantAwake bool
	}{
		{name: "pinned, pool of two", max: 2, pin: "true", wantOpen: true, wantAwake: true},
		{name: "pinned, singleton crew shape", max: 1, pin: "true", wantOpen: true, wantAwake: true},
		{name: "pinned, suspended agent stays parked", max: 1, pin: "true", suspended: true, wantOpen: true},
		{name: "unpinned control, pool of two", max: 2},
		{name: "unpinned control, singleton crew shape", max: 1},
		{name: "unreadable pin value is not a pin", max: 2, pin: "yes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newReconcilerTestEnv()
			env.clk.Time = time.Now().UTC()
			env.cfg = &config.City{
				Workspace: config.Workspace{Name: "test-city"},
				Agents: []config.Agent{{
					Name:              "worker",
					StartCommand:      "true",
					Suspended:         tc.suspended,
					MinActiveSessions: intPtr(0),
					MaxActiveSessions: intPtr(tc.max),
					ScaleCheck:        "echo 0",
				}},
			}
			meta := map[string]string{
				"session_name":         "worker-bd-123",
				"template":             "worker",
				"agent_name":           "worker",
				"pool_slot":            "1",
				poolManagedMetadataKey: boolMetadata(true),
				"state":                "asleep",
				"sleep_reason":         "city-stop",
				"session_key":          "conversation-1",
				"continuation_epoch":   "1",
				"generation":           "1",
			}
			if tc.pin != "" {
				meta["pin_awake"] = tc.pin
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

			cityPath := t.TempDir()
			tick := func() {
				result := buildDesiredState("test-city", cityPath, env.clk.Now(), env.cfg, env.sp, env.store, io.Discard)
				snapshot, err := loadSessionBeadSnapshot(env.store)
				if err != nil {
					t.Fatalf("loadSessionBeadSnapshot: %v", err)
				}
				sweepUndesiredPoolSessionBeads(cityPath, beads.SessionStore{Store: env.store}, nil, snapshot, result.State, env.cfg, env.sp, false)
				snapshot, err = loadSessionBeadSnapshot(env.store)
				if err != nil {
					t.Fatalf("loadSessionBeadSnapshot: %v", err)
				}
				current, err := env.store.List(beads.ListQuery{Label: sessionBeadLabel})
				if err != nil {
					t.Fatalf("List: %v", err)
				}
				env.desiredState = result.State
				reconcileSessionBeads(
					context.Background(), current, env.desiredState, configuredSessionNames(env.cfg, "", env.store), env.cfg, env.sp,
					env.store, nil, nil, nil, env.dt, PoolDesiredCounts(ComputePoolDesiredStates(env.cfg, nil, snapshot.OpenInfos(), result.ScaleCheckCounts)), false, nil, "test-city",
					nil, env.clk, env.rec, 0, 0, &env.stdout, &env.stderr,
					env.startOptions...,
				)
			}
			// The second tick proves the woken session is not drained or closed
			// for having no demand.
			tick()
			env.clk.Time = env.clk.Time.Add(2 * time.Minute)
			tick()
			if ds := env.dt.get(bead.ID); ds != nil && tc.wantAwake {
				t.Fatalf("woken pinned session is draining: %+v", ds)
			}

			got, err := env.store.Get(bead.ID)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if open := got.Status != "closed"; open != tc.wantOpen {
				t.Fatalf("bead open = %v, want %v (close_reason=%q)\nstdout:\n%s\nstderr:\n%s", open, tc.wantOpen, got.Metadata["close_reason"], env.stdout.String(), env.stderr.String())
			}
			if awake := env.sp.IsRunning("worker-bd-123"); awake != tc.wantAwake {
				t.Fatalf("runtime running = %v, want %v\nstdout:\n%s\nstderr:\n%s", awake, tc.wantAwake, env.stdout.String(), env.stderr.String())
			}
			if tc.wantAwake && got.Metadata["session_key"] != "conversation-1" {
				t.Fatalf("session_key = %q, want the parked conversation", got.Metadata["session_key"])
			}
		})
	}
}

// Pool demand must land on the pinned session, not mint a sibling next to it.
func TestPoolDemandReusesPinnedAsleepSession(t *testing.T) {
	for _, tc := range []struct {
		pin       string
		wantReuse bool
	}{
		{pin: "true", wantReuse: true},
		{pin: "", wantReuse: false},
	} {
		t.Run("pin="+tc.pin, func(t *testing.T) {
			store := beads.NewMemStore()
			cfgAgent := config.Agent{Name: "oracle", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(3)}
			asleep, err := store.Create(beads.Bead{
				Title:  "oracle",
				Type:   sessionBeadType,
				Labels: []string{sessionBeadLabel, "template:oracle"},
				Metadata: map[string]string{
					"template":     "oracle",
					"session_name": "oracle-parked",
					"state":        string(session.StateAsleep),
					"sleep_reason": "city-stop",
					"pool_managed": "true",
					"pin_awake":    tc.pin,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			bp := &agentBuildParams{beadStore: store, sessionBeads: newSessionBeadSnapshot([]beads.Bead{asleep}), agents: []config.Agent{cfgAgent}}
			got, _, err := selectOrCreatePoolSessionBead(bp, &cfgAgent, "oracle", nil, map[string]bool{}, map[int]bool{})
			if err != nil {
				t.Fatalf("selectOrCreatePoolSessionBead: %v", err)
			}
			if reused := got.ID == asleep.ID; reused != tc.wantReuse {
				t.Fatalf("reused = %v, want %v", reused, tc.wantReuse)
			}
		})
	}
}
