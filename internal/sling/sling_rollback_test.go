package sling

import (
	"errors"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// A sling whose routing fails must not leave the bead holding the molecule it
// just attached: a retry would be refused with "already has attached molecule".
func TestSlingRoutingFailureRollsBackAttachedMolecule(t *testing.T) {
	for name, configure := range map[string]func(*SlingOpts){
		"on formula":      func(o *SlingOpts) { o.OnFormula = "code-review" },
		"default formula": func(o *SlingOpts) { o.Target.DefaultSlingFormula = stringPtr("code-review") },
	} {
		t.Run(name, func(t *testing.T) {
			runner := newFakeRunner()
			runner.on("gc.routed_to", errors.New("route failed"))
			cfg := &config.City{Workspace: config.Workspace{Name: "test"}}
			deps := testDeps(cfg, runtime.NewFake(), runner.run)
			b, err := deps.Store.Create(beads.Bead{Title: "work", Type: "task", Assignee: "someone"})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			opts := testOpts(config.Agent{Name: "mayor", MaxActiveSessions: intPtr(1)}, b.ID)
			configure(&opts)

			if _, err := DoSling(opts, deps, deps.Store); err == nil {
				t.Fatalf("DoSling succeeded, want the routing error; runner calls = %v", runner.calls)
			}

			got, err := deps.Store.Get(b.ID)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if got.Metadata["molecule_id"] != "" {
				t.Errorf("molecule_id = %q, want cleared", got.Metadata["molecule_id"])
			}
			all, err := deps.Store.List(beads.ListQuery{AllowScan: true})
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			for _, item := range all {
				if item.ID != b.ID && item.Type == "molecule" && item.Status != "closed" {
					t.Errorf("molecule %s left %s", item.ID, item.Status)
				}
			}
		})
	}
}
