package main

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

// ga-h2y6rsc: the ready-assigned-work pass reads each store once instead of once per
// open session identity (~150 `bd ready --assignee X` subprocesses per store, serial,
// 3-6 s each under load: demand_snapshot.load was 140-590 s of a 10-13 min tick).

type readyCountingStore struct {
	*beads.MemStore
	queries []beads.ReadyQuery
	// partialUnfiltered makes the unfiltered read answer with a PartialResultError (bd
	// skipped a corrupt bead); failUnfiltered makes it fail outright.
	partialUnfiltered bool
	failUnfiltered    bool
}

func (s *readyCountingStore) Ready(query ...beads.ReadyQuery) ([]beads.Bead, error) {
	q := beads.ReadyQuery{}
	if len(query) > 0 {
		q = query[0]
	}
	s.queries = append(s.queries, q)
	if q.Assignee == "" {
		if s.failUnfiltered {
			return nil, errors.New("bd ready: dolt unreachable")
		}
		rows, err := s.MemStore.Ready(query...)
		if err != nil {
			return nil, err
		}
		if s.partialUnfiltered {
			return rows, &beads.PartialResultError{Op: "bd ready", Err: errors.New("skipped corrupt ready bead")}
		}
		return rows, nil
	}
	return s.MemStore.Ready(query...)
}

func seedReadyWork(t *testing.T, store beads.Store, assignee string, n int) []string {
	t.Helper()
	var ids []string
	for i := 0; i < n; i++ {
		b, err := store.Create(beads.Bead{
			Title:    fmt.Sprintf("work %s #%d", assignee, i),
			Type:     "task",
			Status:   "open",
			Assignee: assignee,
		})
		if err != nil {
			t.Fatalf("create work for %q: %v", assignee, err)
		}
		ids = append(ids, b.ID)
	}
	return ids
}

func beadIDs(list []beads.Bead) []string {
	ids := make([]string, 0, len(list))
	for _, b := range list {
		ids = append(ids, b.ID)
	}
	return ids
}

func TestReadyAssignedWorkByAssignee_OneReadForAllAssigneesInAssigneeOrder(t *testing.T) {
	store := &readyCountingStore{MemStore: beads.NewMemStore()}
	// Created in an order unlike the assignee order, plus unassigned and unwanted work.
	bIDs := seedReadyWork(t, store, "worker-b", 3)
	aIDs := seedReadyWork(t, store, "worker-a", 1)
	seedReadyWork(t, store, "", 2)             // queued pool work: never assigned work
	seedReadyWork(t, store, "someone-else", 2) // not an open session identity
	seedReadyWork(t, store, "worker-quiet", 0) // an assignee with nothing ready
	assignees := []string{"worker-a", "worker-quiet", "worker-b"}

	ready, errs := readyAssignedWorkByAssignee(store, assignees, 2)

	if len(errs) != 0 {
		t.Fatalf("errs = %v, want none", errs)
	}
	if len(store.queries) != 1 || store.queries[0].Assignee != "" {
		t.Fatalf("Ready queries = %#v, want exactly one unfiltered read for %d assignees", store.queries, len(assignees))
	}
	// Assignee order, then the store's own order inside an assignee, cut at limit=2.
	want := append(append([]string{}, aIDs...), bIDs[:2]...)
	if got := beadIDs(ready); !reflect.DeepEqual(got, want) {
		t.Fatalf("ready IDs = %v, want %v", got, want)
	}
}

// The single read must return exactly what the per-assignee probes returned.
func TestReadyAssignedWorkByAssignee_MatchesPerAssigneeProbes(t *testing.T) {
	store := &readyCountingStore{MemStore: beads.NewMemStore()}
	for i, assignee := range []string{"worker-1", "worker-2", "worker-3", "worker-4"} {
		seedReadyWork(t, store, assignee, i+1)
	}
	seedReadyWork(t, store, "", 3)
	seedReadyWork(t, store, "unlisted", 2)
	assignees := []string{"worker-3", "worker-1", "worker-4", "worker-2", "worker-ghost"}

	for _, limit := range []int{0, 1, 2, 5} {
		got, errs := readyAssignedWorkByAssignee(store, assignees, limit)
		want, wantErrs := readyAssignedWorkPerAssignee(store, assignees, limit)
		if len(errs) != 0 || len(wantErrs) != 0 {
			t.Fatalf("limit %d: errs = %v / %v, want none", limit, errs, wantErrs)
		}
		if !reflect.DeepEqual(beadIDs(got), beadIDs(want)) {
			t.Fatalf("limit %d: single read = %v, per-assignee probes = %v", limit, beadIDs(got), beadIDs(want))
		}
	}
}

// failed is not empty: a store that just failed is neither probed ~150 more times nor
// read as "no assigned work" without an error for the caller to mark the pass partial.
func TestReadyAssignedWorkByAssignee_HardFailureIsOneErrorAndNoFallback(t *testing.T) {
	store := &readyCountingStore{MemStore: beads.NewMemStore(), failUnfiltered: true}
	seedReadyWork(t, store, "worker-a", 2)
	assignees := []string{"worker-a", "worker-b", "worker-c"}

	ready, errs := readyAssignedWorkByAssignee(store, assignees, 6)

	if len(ready) != 0 {
		t.Fatalf("ready = %v, want none from a failed read", beadIDs(ready))
	}
	if len(errs) != 1 {
		t.Fatalf("errs = %v, want exactly one error so the caller marks the store partial", errs)
	}
	if len(store.queries) != 1 {
		t.Fatalf("Ready queries = %#v, want the failed read only (no per-assignee fallback after a hard failure)", store.queries)
	}
}

// A corrupt ready bead makes the unfiltered read partial every tick. It must not turn
// every tick partial: fall back to the per-assignee reads, where it only matters to its
// own assignee.
func TestReadyAssignedWorkByAssignee_PartialReadFallsBackToPerAssigneeProbes(t *testing.T) {
	store := &readyCountingStore{MemStore: beads.NewMemStore(), partialUnfiltered: true}
	aIDs := seedReadyWork(t, store, "worker-a", 2)
	bIDs := seedReadyWork(t, store, "worker-b", 1)
	assignees := []string{"worker-a", "worker-b"}

	ready, errs := readyAssignedWorkByAssignee(store, assignees, 6)

	if len(errs) != 0 {
		t.Fatalf("errs = %v, want none: the per-assignee reads answered", errs)
	}
	if want := append(append([]string{}, aIDs...), bIDs...); !reflect.DeepEqual(beadIDs(ready), want) {
		t.Fatalf("ready IDs = %v, want %v", beadIDs(ready), want)
	}
	if len(store.queries) != 1+len(assignees) || store.queries[0].Assignee != "" || store.queries[1].Assignee != "worker-a" || store.queries[2].Assignee != "worker-b" {
		t.Fatalf("Ready queries = %#v, want the unfiltered read then one read per assignee", store.queries)
	}
}

// No assignee identities: the pass keeps its single unfiltered read (it never reaches
// the helper) and a 150-identity pass costs one read, not 150.
func TestCollectAssignedWorkBeads_ManySessionIdentitiesCostOneReadPerStore(t *testing.T) {
	store := &readyQueryRecordingStore{MemStore: beads.NewMemStore()}
	var sessions []beads.Bead
	for i := 0; i < 150; i++ {
		name := fmt.Sprintf("worker-%03d", i)
		session, err := store.Create(beads.Bead{
			Title:  name,
			Type:   sessionBeadType,
			Status: "open",
			Metadata: map[string]string{
				"session_name": name,
				"template":     "worker",
				"state":        "asleep",
			},
		})
		if err != nil {
			t.Fatalf("create session %s: %v", name, err)
		}
		sessions = append(sessions, session)
	}
	work, err := store.Create(beads.Bead{Title: "ready work", Type: "task", Status: "open", Assignee: "worker-077"})
	if err != nil {
		t.Fatalf("create work: %v", err)
	}

	got, _, _, partial := collectAssignedWorkBeadsWithStores(&config.City{}, store, nil, nil, newSessionBeadSnapshot(sessions))

	if partial {
		t.Fatal("collectAssignedWorkBeadsWithStores reported partial results")
	}
	if len(got) != 1 || got[0].ID != work.ID {
		t.Fatalf("collected = %v, want only %s", beadIDs(got), work.ID)
	}
	if len(store.readyQueries) != 1 {
		t.Fatalf("Ready queries = %d for 150 session identities, want 1", len(store.readyQueries))
	}
}
