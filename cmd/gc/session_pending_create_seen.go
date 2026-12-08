package main

import (
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
)

// A never-started pending create gets its lease from the first reconciler tick
// that examined it, not from its CreatedAt (ga-h2y6rsc).
//
// The never-started lease (pendingCreateNeverStartedTimeout, 10 min) used to be
// anchored on pending_create_started_at / CreatedAt. That assumes a tick looks at a
// new create within a few minutes. Under load the tick is serial and takes 10-13 min
// (demand_snapshot.load alone is ~6 min), so a `gc session new --no-attach` made just
// after tick N took its session snapshot is first seen by tick N+1, 10-13 min later.
// By then the lease is already spent: tick N+1 rolls the create back
// ("lease expired and no live runtime") in its reconcile pass, BEFORE its start phase
// could ever run, and the supervisor log never shows a start line for it. The
// dispatcher then creates a replacement, which makes the next tick slower still
// (159 rollbacks in ~5 h on 07/12, 34 gate reviews bounced in a day).
//
// A create that no tick has examined cannot be dead: nothing has had the chance to
// start it. So the lease only starts counting at the first tick that saw it. A create
// that a tick examined and did not start (and the wake budget did not defer: that case
// has its own hold, session_wake_budget_hold.go) still rolls back 10 min after that
// tick, as before.
//
// The table is in memory only. It is filled by the controller's own session snapshot
// load (CityRuntime.loadSessionBeadSnapshotWithPartial, the first session read of every
// tick and of startup), never by the predicate. Two consequences, both on purpose:
//   - A session no controller snapshot has registered (unit tests of the predicates, the
//     CLI) keeps the old CreatedAt-anchored behaviour exactly.
//   - A supervisor restart drops it, which only gives every pending create one more
//     lease window counted from the first snapshot of the new process.
//
// Entries are keyed by session_name and dropped when the session is no longer a
// never-started pending create in the tick's snapshot (started, rolled back, closed).

var pendingCreateFirstSeen = struct {
	sync.Mutex
	at map[string]time.Time
}{at: map[string]time.Time{}}

func pendingCreateSeenClockNow(clk clock.Clock) time.Time {
	if clk != nil {
		return clk.Now()
	}
	return time.Now()
}

// isNeverStartedPendingCreate is the shape the lease applies to: a pending-create
// claim with no start attempt recorded yet.
func isNeverStartedPendingCreate(session beads.Bead) bool {
	if session.Status == "closed" {
		return false
	}
	if strings.TrimSpace(session.Metadata["pending_create_claim"]) != "true" {
		return false
	}
	return strings.TrimSpace(session.Metadata["last_woke_at"]) == ""
}

// notePendingCreatesSeenByTick records, once per create, the first tick that saw it,
// and forgets every session that is no longer a never-started pending create. The
// controller calls it on every successful session snapshot load, which is before any
// lease predicate of the tick (the stuck-creating reaper and the reconcile pass).
//
// sessions is the tick's session snapshot. An empty snapshot changes nothing: it
// cannot tell "no creates left" from "the read came back empty", and pruning on it
// would send every still-pending create back to the CreatedAt anchor (the old, earlier
// rollback). Pruning is only for memory; a pruned entry that is registered again later
// just starts that create's lease later, never earlier.
func notePendingCreatesSeenByTick(sessions []beads.Bead, clk clock.Clock) {
	if len(sessions) == 0 {
		return
	}
	now := pendingCreateSeenClockNow(clk)
	current := make(map[string]struct{}, len(sessions))
	for _, session := range sessions {
		if !isNeverStartedPendingCreate(session) {
			continue
		}
		name := strings.TrimSpace(session.Metadata["session_name"])
		if name == "" {
			continue
		}
		current[name] = struct{}{}
	}
	pendingCreateFirstSeen.Lock()
	defer pendingCreateFirstSeen.Unlock()
	for name := range pendingCreateFirstSeen.at {
		if _, ok := current[name]; !ok {
			delete(pendingCreateFirstSeen.at, name)
		}
	}
	for name := range current {
		if _, ok := pendingCreateFirstSeen.at[name]; !ok {
			pendingCreateFirstSeen.at[name] = now
		}
	}
}

// pendingCreateFirstSeenAt returns when a tick first examined session, or false when
// no tick has registered it (the lease then keeps its CreatedAt anchor).
func pendingCreateFirstSeenAt(session beads.Bead) (time.Time, bool) {
	name := strings.TrimSpace(session.Metadata["session_name"])
	if name == "" {
		return time.Time{}, false
	}
	pendingCreateFirstSeen.Lock()
	defer pendingCreateFirstSeen.Unlock()
	at, ok := pendingCreateFirstSeen.at[name]
	return at, ok
}
