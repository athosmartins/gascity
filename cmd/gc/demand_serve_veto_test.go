package main

import (
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

func scaleCheckCountForRoutedBead(t *testing.T, bead beads.Bead) int {
	t.Helper()
	const template = "rig/worker"
	store := beads.NewMemStore()
	if bead.Title == "" {
		bead.Title = "work"
	}
	if bead.Type == "" {
		bead.Type = "task"
	}
	bead.Status = "open"
	bead.Metadata = map[string]string{beadmeta.RoutedToMetadataKey: template}
	if _, err := store.Create(bead); err != nil {
		t.Fatalf("create routed bead: %v", err)
	}
	counts, _, errs := defaultScaleCheckCounts([]defaultScaleCheckTarget{{
		template: template,
		storeKey: "rig:rig",
		store:    store,
	}})
	if len(errs) != 0 {
		t.Fatalf("defaultScaleCheckCounts errors: %v", errs)
	}
	return counts[template]
}

func TestDefaultScaleCheckCountsExcludesNextActionParkVeto(t *testing.T) {
	for label, want := range map[string]int{
		"next-action:mayor":            0,
		"next-action:athos+oracle":     0,
		"next-action:wa-crew-constroi": 1,
		"next-action:wa-crew-corrige":  1,
	} {
		if got := scaleCheckCountForRoutedBead(t, beads.Bead{Labels: []string{label}}); got != want {
			t.Errorf("%s: count = %d, want %d", label, got, want)
		}
	}
}

func TestDefaultScaleCheckCountsExcludesPilotTextVetoPrefixVeto(t *testing.T) {
	for _, label := range []string{"pilot:text-veto:engine-rebuild-text-pattern", "blocked-reason:decision", "exec:manual"} {
		if got := scaleCheckCountForRoutedBead(t, beads.Bead{Labels: []string{label}}); got != 0 {
			t.Errorf("%s: count = %d, want 0", label, got)
		}
	}
}

func TestDefaultScaleCheckCountsExcludesEpicTitledAndEpicTypedBeads(t *testing.T) {
	for _, tc := range []struct {
		name string
		bead beads.Bead
		want int
	}{
		{"EPIC colon title", beads.Bead{Title: "EPIC: migrar crew"}, 0},
		{"accented title", beads.Bead{Title: "épico cobertura"}, 0},
		{"epic type", beads.Bead{Type: "epic"}, 0},
		{"mid-sentence", beads.Bead{Title: "bug: EPIC titles leak"}, 1},
		{"no delimiter", beads.Bead{Title: "EPICENTER dashboard"}, 1},
	} {
		if got := scaleCheckCountForRoutedBead(t, tc.bead); got != tc.want {
			t.Errorf("%s: count = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestDefaultScaleCheckCountsExcludesInFlightSourceBeads(t *testing.T) {
	for _, label := range []string{"story:in-flight", "pilot:dispatched"} {
		if got := scaleCheckCountForRoutedBead(t, beads.Bead{Labels: []string{label}}); got != 0 {
			t.Errorf("%s: count = %d, want 0", label, got)
		}
	}
}
