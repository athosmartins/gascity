package session

import (
	"errors"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
)

// listFailStore answers every List with err — the shape of a Dolt that is
// timing out right after a reboot.
type listFailStore struct {
	beads.Store
	err error
}

func (s listFailStore) List(beads.ListQuery) ([]beads.Bead, error) { return nil, s.err }

// ga-grgi631: the hybrid session provider decides the host by NAME
// (remote_match = "-remote-"). autoSessionName used to turn ANY error of the
// uniqueness check — including "could not read the store" — into the legacy
// "s-<beadID>" name, which has no role in it: a remote-only reviewer then
// stayed on the mini's tmux and was refused there. "Could not read" is a third
// state, not "name taken": the readable name is built from the bead's own
// unique id, so it is kept.
func TestAutoSessionNameKeepsRoleWhenUniquenessReadFails(t *testing.T) {
	const template = "gate-reviewer-remote-mini16"
	const beadID = "ga-wisp-0jusjb"
	store := listFailStore{Store: beads.NewMemStore(), err: errors.New("dolt: i/o timeout")}
	mgr := NewManagerWithOptions(store, runtime.NewFake())

	got := mgr.autoSessionName(template, beadID)

	if strings.HasPrefix(got, autoSessionNamePrefix) {
		t.Fatalf("autoSessionName(%q, %q) = %q: a store read error fell back to the legacy s-<id> name, which carries no -remote- for the hybrid provider", template, beadID, got)
	}
	if !strings.Contains(got, "-remote-") {
		t.Fatalf("autoSessionName(%q, %q) = %q, want a name containing -remote-", template, beadID, got)
	}
	if want := "gate-reviewer-remote-mini16-gawisp0jusjb"; got != want {
		t.Fatalf("autoSessionName = %q, want %q", got, want)
	}
}

// A name that is POSITIVELY held by another session still falls back to the
// guaranteed-unique legacy form: only the read error above changed.
func TestAutoSessionNameFallsBackWhenNameIsHeld(t *testing.T) {
	const template = "gate-reviewer-remote-mini16"
	const beadID = "ga-wisp-0jusjb"
	store := beads.NewMemStore()
	readable, ok := ReadableAutoSessionName(template, beadID)
	if !ok {
		t.Fatalf("no readable name for %q/%q", template, beadID)
	}
	if _, err := store.Create(beads.Bead{
		Title:    "holder",
		Type:     BeadType,
		Labels:   []string{LabelSession, "template:" + template},
		Metadata: map[string]string{"session_name": readable, "template": template},
	}); err != nil {
		t.Fatalf("seed holder: %v", err)
	}
	mgr := NewManagerWithOptions(store, runtime.NewFake())

	if got, want := mgr.autoSessionName(template, beadID), sessionNameFor(beadID); got != want {
		t.Fatalf("autoSessionName with the readable name held = %q, want legacy %q", got, want)
	}
}

// And the plain case keeps working: a free readable name is used.
func TestAutoSessionNameUsesReadableWhenFree(t *testing.T) {
	mgr := NewManagerWithOptions(beads.NewMemStore(), runtime.NewFake())
	if got, want := mgr.autoSessionName("gate-reviewer-remote-mini16", "ga-wisp-0jusjb"), "gate-reviewer-remote-mini16-gawisp0jusjb"; got != want {
		t.Fatalf("autoSessionName = %q, want %q", got, want)
	}
}
