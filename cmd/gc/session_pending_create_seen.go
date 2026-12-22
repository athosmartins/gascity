package main

import (
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/clock"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// A never-started pending create gets its lease from the first reconciler tick
// that examined it, not from its CreatedAt (ga-h2y6rsc).
//
// The never-started lease (pendingCreateNeverStartedTimeout, 10 min) used to be
// anchored on pending_create_started_at / CreatedAt. That assumes a tick looks at a
// new create within a few minutes. On the 1.1.1 engine under load the serial tick took
// 10-13 min (demand_snapshot.load alone ~6 min), so a `gc session new --no-attach` made just
// after tick N took its session snapshot is first seen by tick N+1, 10-13 min later.
// By then the lease is already spent: tick N+1 rolls the create back
// ("lease expired and no live runtime") in its reconcile pass, BEFORE its start phase
// could ever run, and the supervisor log never shows a start line for it. The
// dispatcher then creates a replacement, which makes the next tick slower still
// (159 rollbacks in ~5 h on 07/12, 34 gate reviews bounced in a day).
//
// A create that no tick has examined cannot be dead: nothing has had the chance to
// start it. So the lease only starts counting at the first tick that saw it. A create
// that a tick examined and did not start (and the start budget did not defer: that case
// has its own hold, session_wake_budget_hold.go) still rolls back 10 min after that
// tick, as before.
//
// The table is in memory only. It is filled by the controller's own session snapshot
// load (CityRuntime.loadSessionBeadSnapshotWithPartial, which every tick and startup
// run before their reaper and reconcile pass), never by the predicate. Two
// consequences, both on purpose:
//   - A session no controller snapshot has registered (unit tests of the predicates, the
//     CLI) keeps the old CreatedAt-anchored behaviour exactly.
//   - A supervisor restart drops it, which only gives every pending create one more
//     lease window counted from the first snapshot of the new process.
//
// A supervisor runs one reconciler per city in this one process, so every entry
// remembers the city that registered it: a city's snapshot only drops its own
// entries. Entries are keyed by session bead ID and session_name, and dropped when
// the session is no longer a never-started pending create in that city's snapshot
// (started, rolled back, closed).

type pendingCreateSighting struct {
	cityPath string
	at       time.Time
}

var pendingCreateFirstSeen = struct {
	sync.Mutex
	at map[string]pendingCreateSighting
}{at: map[string]pendingCreateSighting{}}

// pendingCreateKey identifies one create across the cities of the process. It is
// "" for a session with no session_name, which is never tracked.
func pendingCreateKey(i sessionpkg.Info) string {
	name := strings.TrimSpace(i.SessionNameMetadata)
	if name == "" {
		return ""
	}
	return i.ID + "\x00" + name
}

func pendingCreateSeenClockNow(clk clock.Clock) time.Time {
	if clk != nil {
		return clk.Now()
	}
	return time.Now()
}

// isNeverStartedPendingCreate is the shape the lease applies to: a pending-create
// claim with no start attempt recorded yet.
func isNeverStartedPendingCreate(i sessionpkg.Info) bool {
	return !i.Closed && i.PendingCreateClaim && strings.TrimSpace(i.LastWokeAt) == ""
}

// notePendingCreatesSeenByTick records, once per create, the first tick that saw it,
// and forgets every session that is no longer a never-started pending create.
// CityRuntime calls it on each successful session snapshot load of its own, ahead of
// the tick's stuck-creating reaper and reconcile pass.
//
// sessions is the session snapshot of the city at cityPath. An empty snapshot
// changes nothing: it cannot tell "no creates left" from "the read came back empty", and pruning on it
// would send every still-pending create back to the CreatedAt anchor (the old, earlier
// rollback). Pruning is only for memory; a pruned entry that is registered again later
// just starts that create's lease later, never earlier.
func notePendingCreatesSeenByTick(cityPath string, sessions []sessionpkg.Info, clk clock.Clock) {
	if len(sessions) == 0 {
		return
	}
	now := pendingCreateSeenClockNow(clk)
	current := make(map[string]struct{}, len(sessions))
	for _, session := range sessions {
		if !isNeverStartedPendingCreate(session) {
			continue
		}
		key := pendingCreateKey(session)
		if key == "" {
			continue
		}
		current[key] = struct{}{}
	}
	pendingCreateFirstSeen.Lock()
	defer pendingCreateFirstSeen.Unlock()
	for key, sighting := range pendingCreateFirstSeen.at {
		if sighting.cityPath != cityPath {
			continue
		}
		if _, ok := current[key]; !ok {
			delete(pendingCreateFirstSeen.at, key)
		}
	}
	for key := range current {
		if _, ok := pendingCreateFirstSeen.at[key]; !ok {
			pendingCreateFirstSeen.at[key] = pendingCreateSighting{cityPath: cityPath, at: now}
		}
	}
}

// pendingCreateFirstSeenAt returns when a tick first examined session, or false when
// no tick has registered it (the lease then keeps its CreatedAt anchor).
func pendingCreateFirstSeenAt(i sessionpkg.Info) (time.Time, bool) {
	key := pendingCreateKey(i)
	if key == "" {
		return time.Time{}, false
	}
	pendingCreateFirstSeen.Lock()
	defer pendingCreateFirstSeen.Unlock()
	sighting, ok := pendingCreateFirstSeen.at[key]
	return sighting.at, ok
}
