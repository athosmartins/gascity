package main

import (
	"io"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/session/sessiontest"
)

// ga-h2y6rsc: a never-started pending create gets its lease from the first tick that
// saw it. The shape under test is the 07/12 one: a reconcile tick lasts 10-13 min, a
// create made just after tick N's snapshot is first seen by tick N+1, and by then the
// 10 min lease (anchored on CreatedAt) was already spent, so tick N+1 rolled it back
// before it could start.

func resetPendingCreateFirstSeen(t *testing.T) {
	t.Helper()
	pendingCreateFirstSeen.Lock()
	pendingCreateFirstSeen.at = map[string]pendingCreateSighting{}
	pendingCreateFirstSeen.Unlock()
	t.Cleanup(func() {
		pendingCreateFirstSeen.Lock()
		pendingCreateFirstSeen.at = map[string]pendingCreateSighting{}
		pendingCreateFirstSeen.Unlock()
	})
}

// slowTickCreate is a never-started create that was made `age` before now, in the
// state a `gc session new --no-attach` leaves it.
func slowTickCreate(name string, now time.Time, age time.Duration, extra map[string]string) beads.Bead {
	created := now.Add(-age)
	meta := map[string]string{
		"session_name":              name,
		"template":                  "gate-reviewer",
		"state":                     "creating",
		"pending_create_claim":      "true",
		"pending_create_started_at": pendingCreateStartedAtNow(created),
	}
	for k, v := range extra {
		meta[k] = v
	}
	return beads.Bead{ID: "id-" + name, Status: "open", Type: sessionBeadType, Labels: []string{sessionBeadLabel}, CreatedAt: created, Metadata: meta}
}

func lb11Infos(t *testing.T, list ...beads.Bead) []sessionpkg.Info {
	t.Helper()
	infos := make([]sessionpkg.Info, 0, len(list))
	for _, b := range list {
		infos = append(infos, sessiontest.SeedBead(t, b))
	}
	return infos
}

func TestPendingCreateLease_CountsFromTheFirstTickThatSawIt(t *testing.T) {
	resetPendingCreateFirstSeen(t)
	clk := &clock.Fake{Time: time.Date(2026, 12, 7, 17, 28, 0, 0, time.UTC)}
	// Made 12 min ago, just after the previous tick's snapshot; this tick is the first
	// to look at it.
	session := slowTickCreate("gate-reviewer-adhoc-seen-1", clk.Now(), 12*time.Minute, nil)

	if !pendingCreateNeverStartedLeaseExpiredInfo(sessiontest.SeedBead(t, session), clk) {
		t.Fatal("control: with no tick having seen it, a 12 min old create reads as lease-expired (the CreatedAt anchor)")
	}

	notePendingCreatesSeenByTick("city-a", lb11Infos(t, session), clk)

	if pendingCreateNeverStartedLeaseExpiredInfo(sessiontest.SeedBead(t, session), clk) {
		t.Fatal("a create the previous tick could not have seen reads as lease-expired in the first tick that sees it: the reconciler would roll it back before any start")
	}
	if pendingCreateLeaseExpiredForRollbackInfo(sessiontest.SeedBead(t, session), clk, 0) {
		t.Fatal("pendingCreateLeaseExpiredForRollback is true for a create seen this tick")
	}
	if !pendingCreateLeaseActiveInfo(sessiontest.SeedBead(t, session), clk, 0) {
		t.Fatal("pendingCreateLeaseActive is false for a create seen this tick (heal / pool-slot sweep would drop it)")
	}

	clk.Time = clk.Time.Add(pendingCreateNeverStartedTimeout - time.Second)
	if pendingCreateNeverStartedLeaseExpiredInfo(sessiontest.SeedBead(t, session), clk) {
		t.Fatal("lease expired before pendingCreateNeverStartedTimeout counted from the first sighting")
	}
	clk.Time = clk.Time.Add(2 * time.Second)
	if !pendingCreateNeverStartedLeaseExpiredInfo(sessiontest.SeedBead(t, session), clk) {
		t.Fatal("a create no tick managed to start must still expire pendingCreateNeverStartedTimeout after the first sighting, or a dead create holds its alias forever")
	}
	if !pendingCreateLeaseExpiredForRollbackInfo(sessiontest.SeedBead(t, session), clk, 0) {
		t.Fatal("pendingCreateLeaseExpiredForRollback is false after the lease counted from the first sighting ran out")
	}
}

func TestPendingCreateLease_FirstSightingNeverMovesTheLeaseEarlier(t *testing.T) {
	resetPendingCreateFirstSeen(t)
	clk := &clock.Fake{Time: time.Date(2026, 12, 7, 17, 28, 0, 0, time.UTC)}
	session := slowTickCreate("gate-reviewer-adhoc-seen-2", clk.Now(), 20*time.Minute, nil)
	notePendingCreatesSeenByTick("city-a", lb11Infos(t, session), clk)
	// A later stamp (the create was re-stamped after the sighting) still wins.
	restamped := clk.Now().Add(5 * time.Minute)
	session.Metadata["pending_create_started_at"] = pendingCreateStartedAtNow(restamped)

	clk.Time = clk.Time.Add(5*time.Minute + pendingCreateNeverStartedTimeout - time.Second)
	if pendingCreateNeverStartedLeaseExpiredInfo(sessiontest.SeedBead(t, session), clk) {
		t.Fatal("lease ignored a pending_create_started_at that is later than the first sighting")
	}
	clk.Time = clk.Time.Add(2 * time.Second)
	if !pendingCreateNeverStartedLeaseExpiredInfo(sessiontest.SeedBead(t, session), clk) {
		t.Fatal("lease did not expire pendingCreateNeverStartedTimeout after the later stamp")
	}
}

func TestPendingCreateLease_OnlyNeverStartedCreatesAreRegistered(t *testing.T) {
	resetPendingCreateFirstSeen(t)
	clk := &clock.Fake{Time: time.Date(2026, 12, 7, 17, 28, 0, 0, time.UTC)}
	never := slowTickCreate("gate-reviewer-adhoc-seen-3a", clk.Now(), 12*time.Minute, nil)
	started := slowTickCreate("gate-reviewer-adhoc-seen-3b", clk.Now(), 12*time.Minute, map[string]string{"last_woke_at": "2026-12-07T17:20:00Z"})
	noClaim := slowTickCreate("gate-reviewer-adhoc-seen-3c", clk.Now(), 12*time.Minute, map[string]string{"pending_create_claim": ""})
	closed := slowTickCreate("gate-reviewer-adhoc-seen-3d", clk.Now(), 12*time.Minute, nil)
	closed.Status = "closed"

	notePendingCreatesSeenByTick("city-a", lb11Infos(t, never, started, noClaim, closed), clk)

	if _, ok := pendingCreateFirstSeenAt(sessiontest.SeedBead(t, never)); !ok {
		t.Error("the never-started create was not registered")
	}
	for name, b := range map[string]beads.Bead{"started": started, "no claim": noClaim, "closed": closed} {
		if _, ok := pendingCreateFirstSeenAt(sessiontest.SeedBead(t, b)); ok {
			t.Errorf("%s session was registered, but the lease only applies to never-started pending creates", name)
		}
	}
	// A started create keeps the attempt-stale rule, untouched by the table.
	if pendingCreateNeverStartedLeaseExpiredInfo(sessiontest.SeedBead(t, started), clk) {
		t.Error("a create with last_woke_at must never read as never-started-expired")
	}
}

func TestPendingCreateLease_ForgetsCreatesThatStartedOrWentAway(t *testing.T) {
	resetPendingCreateFirstSeen(t)
	clk := &clock.Fake{Time: time.Date(2026, 12, 7, 17, 28, 0, 0, time.UTC)}
	a := slowTickCreate("gate-reviewer-adhoc-seen-4a", clk.Now(), time.Minute, nil)
	b := slowTickCreate("gate-reviewer-adhoc-seen-4b", clk.Now(), time.Minute, nil)
	notePendingCreatesSeenByTick("city-a", lb11Infos(t, a, b), clk)

	// Next tick: a started (last_woke_at set), b is gone from the snapshot.
	a.Metadata["last_woke_at"] = "2026-12-07T17:29:00Z"
	other := slowTickCreate("gate-reviewer-adhoc-seen-4c", clk.Now(), time.Minute, nil)
	notePendingCreatesSeenByTick("city-a", lb11Infos(t, a, other), clk)

	if _, ok := pendingCreateFirstSeenAt(sessiontest.SeedBead(t, a)); ok {
		t.Error("a create that started is still registered")
	}
	if _, ok := pendingCreateFirstSeenAt(sessiontest.SeedBead(t, b)); ok {
		t.Error("a create that left the snapshot is still registered")
	}
	if _, ok := pendingCreateFirstSeenAt(sessiontest.SeedBead(t, other)); !ok {
		t.Error("a create that appeared in the second tick was not registered")
	}
}

func TestPendingCreateLease_FirstSightingIsKeptAcrossTicks(t *testing.T) {
	resetPendingCreateFirstSeen(t)
	clk := &clock.Fake{Time: time.Date(2026, 12, 7, 17, 28, 0, 0, time.UTC)}
	session := slowTickCreate("gate-reviewer-adhoc-seen-5", clk.Now(), 12*time.Minute, nil)
	notePendingCreatesSeenByTick("city-a", lb11Infos(t, session), clk)
	first, _ := pendingCreateFirstSeenAt(sessiontest.SeedBead(t, session))

	clk.Time = clk.Time.Add(11 * time.Minute) // a later tick looks at it again
	notePendingCreatesSeenByTick("city-a", lb11Infos(t, session), clk)

	if got, _ := pendingCreateFirstSeenAt(sessiontest.SeedBead(t, session)); !got.Equal(first) {
		t.Fatalf("first sighting moved from %v to %v on a later tick: the lease would never expire", first, got)
	}
	if !pendingCreateNeverStartedLeaseExpiredInfo(sessiontest.SeedBead(t, session), clk) {
		t.Fatal("a create seen 11 min ago and still never started must read as lease-expired")
	}
}

// An empty snapshot cannot tell "no creates left" from "the read came back empty".
func TestPendingCreateLease_EmptySnapshotChangesNothing(t *testing.T) {
	resetPendingCreateFirstSeen(t)
	clk := &clock.Fake{Time: time.Date(2026, 12, 7, 17, 28, 0, 0, time.UTC)}
	session := slowTickCreate("gate-reviewer-adhoc-seen-6", clk.Now(), 12*time.Minute, nil)
	notePendingCreatesSeenByTick("city-a", lb11Infos(t, session), clk)

	notePendingCreatesSeenByTick("city-a", nil, clk)

	if _, ok := pendingCreateFirstSeenAt(sessiontest.SeedBead(t, session)); !ok {
		t.Fatal("an empty snapshot dropped the table: every pending create would fall back to the earlier CreatedAt anchor")
	}
}

// The wiring: the controller's own snapshot load is what registers the creates, so the
// stuck-creating reaper (which runs before the reconcile pass in the same tick) sees
// the lease from the first look too.
func TestCityRuntimeLoadSessionBeadSnapshot_RegistersPendingCreates(t *testing.T) {
	resetPendingCreateFirstSeen(t)
	store := beads.NewMemStore()
	created, err := store.Create(beads.Bead{
		Title:  "gate reviewer",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{
			"session_name":         "gate-reviewer-adhoc-seen-7",
			"template":             "gate-reviewer",
			"state":                "creating",
			"pending_create_claim": "true",
		},
	})
	if err != nil {
		t.Fatalf("Create session bead: %v", err)
	}
	cr := &CityRuntime{standaloneCityStore: store, stderr: io.Discard, stdout: io.Discard}

	snapshot := cr.loadSessionBeadSnapshot()
	if snapshot == nil {
		t.Fatal("loadSessionBeadSnapshot returned nil")
	}

	got, err := store.Get(created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if _, ok := pendingCreateFirstSeenAt(sessiontest.SeedBead(t, got)); !ok {
		t.Fatal("loading the controller's session snapshot did not register the never-started pending create")
	}
}

// A failed load registers nothing and must not clear what is already registered.
func TestCityRuntimeLoadSessionBeadSnapshot_FailedLoadKeepsTable(t *testing.T) {
	resetPendingCreateFirstSeen(t)
	clk := &clock.Fake{Time: time.Date(2026, 12, 7, 17, 28, 0, 0, time.UTC)}
	session := slowTickCreate("gate-reviewer-adhoc-seen-8", clk.Now(), 12*time.Minute, nil)
	notePendingCreatesSeenByTick("city-a", lb11Infos(t, session), clk)
	cr := &CityRuntime{standaloneCityStore: sessionSnapshotListFailStore{Store: beads.NewMemStore()}, stderr: io.Discard, stdout: io.Discard}

	if snapshot := cr.loadSessionBeadSnapshot(); snapshot != nil {
		t.Fatalf("snapshot = %v, want nil when the session list fails", snapshot)
	}

	if _, ok := pendingCreateFirstSeenAt(sessiontest.SeedBead(t, session)); !ok {
		t.Fatal("a failed snapshot load cleared the first-sighting table")
	}
}

// One supervisor process reconciles several cities: a city's snapshot must not
// drop the sightings of another, or that city's lease restarts on every tick and
// a dead create never expires.
func TestPendingCreateLease_OtherCitySnapshotKeepsThisCitysSighting(t *testing.T) {
	resetPendingCreateFirstSeen(t)
	clk := &clock.Fake{Time: time.Date(2026, 12, 7, 17, 28, 0, 0, time.UTC)}
	a := slowTickCreate("gate-reviewer-adhoc-city-a", clk.Now(), 12*time.Minute, nil)
	b := slowTickCreate("gate-reviewer-adhoc-city-b", clk.Now(), 12*time.Minute, nil)
	notePendingCreatesSeenByTick("city-a", lb11Infos(t, a), clk)
	first, _ := pendingCreateFirstSeenAt(sessiontest.SeedBead(t, a))

	for range 3 {
		clk.Time = clk.Time.Add(4 * time.Minute)
		notePendingCreatesSeenByTick("city-b", lb11Infos(t, b), clk)
		notePendingCreatesSeenByTick("city-a", lb11Infos(t, a), clk)
	}

	if got, ok := pendingCreateFirstSeenAt(sessiontest.SeedBead(t, a)); !ok || !got.Equal(first) {
		t.Fatalf("city-a sighting = %v (%v), want the first one %v", got, ok, first)
	}
	if !pendingCreateNeverStartedLeaseExpiredInfo(sessiontest.SeedBead(t, a), clk) {
		t.Fatal("city-a create seen 12 min ago never expired: the other city's snapshot restarted its lease")
	}
}
