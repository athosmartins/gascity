package session

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
)

// ga-8iup13o: `gc session list` (no --state) took 35-79 s with ~65 sessions
// while `--state active` took 3,5 s. The default listing runs infoFromBead on
// every non-closed bead, and transportForBead used to end with an
// `m.sp.IsRunning(name)` whose result was thrown away (both branches returned
// "", false). On the hybrid/exec provider that is one ssh round trip per remote
// session; on tmux it is a StateCache lookup that re-fetches the whole process
// table when the 2 s TTL has lapsed. A session that is not marked active has
// nothing to ask the runtime.

// newProbeListBead creates a session bead without transport metadata, the
// shape every bead in the production fleet has.
func newProbeListBead(t *testing.T, store beads.Store, name, state string) beads.Bead {
	t.Helper()
	b, err := store.Create(beads.Bead{
		Title:  name,
		Type:   BeadType,
		Labels: []string{LabelSession},
		Metadata: map[string]string{
			"template":     "helper",
			"state":        state,
			"session_name": name,
		},
	})
	if err != nil {
		t.Fatalf("create session bead %s: %v", name, err)
	}
	return b
}

func TestListFullFromBeadsDoesNotProbeRuntimeForInactiveSessions(t *testing.T) {
	store := beads.NewMemStore()
	sp := runtime.NewFake()
	mgr := NewManager(store, sp)

	asleep := []beads.Bead{
		newProbeListBead(t, store, "probe-asleep-1", "asleep"),
		newProbeListBead(t, store, "probe-asleep-2", "asleep"),
		newProbeListBead(t, store, "probe-asleep-3", "asleep"),
	}
	alive := newProbeListBead(t, store, "probe-active-alive", "active")
	stale := newProbeListBead(t, store, "probe-active-stale", "active")
	if err := sp.Start(context.Background(), "probe-active-alive", runtime.Config{}); err != nil {
		t.Fatalf("start fake runtime session: %v", err)
	}

	all := append(append([]beads.Bead{}, asleep...), alive, stale)
	result := mgr.ListFullFromBeads(all, "", "")

	states := make(map[string]State, len(result.Sessions))
	for _, info := range result.Sessions {
		states[info.SessionName] = info.State
	}
	for _, b := range asleep {
		name := b.Metadata["session_name"]
		if got := states[name]; got != StateAsleep {
			t.Errorf("%s state = %q, want asleep", name, got)
		}
		if n := sp.CountCalls("IsRunning", name); n != 0 {
			t.Errorf("%s: IsRunning called %d times for a session that is not active, want 0 (the answer is discarded; on exec/hybrid each call is a round trip)", name, n)
		}
	}
	if got := states["probe-active-alive"]; got != StateActive {
		t.Errorf("probe-active-alive state = %q, want active", got)
	}
	if got := states["probe-active-stale"]; got != StateAsleep {
		t.Errorf("probe-active-stale state = %q, want asleep (bead says active, runtime is gone)", got)
	}
	// An active bead needs exactly one liveness answer: the one that decides
	// whether the bead's "active" is still true.
	for _, name := range []string{"probe-active-alive", "probe-active-stale"} {
		if n := sp.CountCalls("IsRunning", name); n != 1 {
			t.Errorf("%s: IsRunning called %d times, want exactly 1", name, n)
		}
	}
}

// overlapProvider records how many GetLastActivity calls are in flight at once
// and holds each caller until a second one arrives (or the wait lapses), so a
// serial listing can never observe an overlap while a concurrent one always
// does — no sleep-and-measure timing, which a loaded host would make flaky.
type overlapProvider struct {
	*runtime.Fake

	mu          sync.Mutex
	inflight    int
	maxInflight int
	met         chan struct{}
	metOnce     sync.Once
	wait        time.Duration
}

func newOverlapProvider(wait time.Duration) *overlapProvider {
	return &overlapProvider{Fake: runtime.NewFake(), met: make(chan struct{}), wait: wait}
}

func (p *overlapProvider) GetLastActivity(name string) (time.Time, error) {
	p.mu.Lock()
	p.inflight++
	if p.inflight > p.maxInflight {
		p.maxInflight = p.inflight
	}
	if p.inflight >= 2 {
		p.metOnce.Do(func() { close(p.met) })
	}
	p.mu.Unlock()

	select {
	case <-p.met:
	case <-time.After(p.wait):
	}

	p.mu.Lock()
	p.inflight--
	p.mu.Unlock()
	return p.Fake.GetLastActivity(name)
}

func (p *overlapProvider) observedMax() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.maxInflight
}

func TestListFullFromBeadsProbesActiveSessionsConcurrently(t *testing.T) {
	store := beads.NewMemStore()
	sp := newOverlapProvider(500 * time.Millisecond)
	mgr := NewManager(store, sp)

	var all []beads.Bead
	for _, name := range []string{"conc-a", "conc-b", "conc-c"} {
		all = append(all, newProbeListBead(t, store, name, "active"))
		if err := sp.Start(context.Background(), name, runtime.Config{}); err != nil {
			t.Fatalf("start fake runtime session %s: %v", name, err)
		}
	}

	result := mgr.ListFullFromBeads(all, "", "")
	if len(result.Sessions) != len(all) {
		t.Fatalf("listed %d sessions, want %d", len(result.Sessions), len(all))
	}
	if got := sp.observedMax(); got < 2 {
		t.Fatalf("max concurrent runtime probes = %d, want >= 2: the listing asks the runtime about each active session one after the other, so a slow provider (ssh, loaded tmux) costs N x latency", got)
	}
}

func TestListFullFromBeadsKeepsBeadOrderAndStates(t *testing.T) {
	store := beads.NewMemStore()
	sp := runtime.NewFake()
	mgr := NewManager(store, sp)

	var all []beads.Bead
	want := map[string]State{}
	for i := 0; i < 40; i++ {
		name := "order-" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		state := "asleep"
		switch i % 3 {
		case 0:
			state = "active"
			if err := sp.Start(context.Background(), name, runtime.Config{}); err != nil {
				t.Fatalf("start fake runtime session %s: %v", name, err)
			}
			want[name] = StateActive
		case 1:
			state = "active" // bead says active, runtime is gone
			want[name] = StateAsleep
		default:
			want[name] = StateAsleep
		}
		all = append(all, newProbeListBead(t, store, name, state))
	}

	result := mgr.ListFullFromBeads(all, "", "")
	if len(result.Sessions) != len(all) {
		t.Fatalf("listed %d sessions, want %d", len(result.Sessions), len(all))
	}
	for i, info := range result.Sessions {
		if info.ID != all[i].ID {
			t.Fatalf("position %d: got session %s, want %s (listing must keep the order of the beads it was given)", i, info.ID, all[i].ID)
		}
		if info.State != want[info.SessionName] {
			t.Errorf("%s state = %q, want %q", info.SessionName, info.State, want[info.SessionName])
		}
	}
	if len(result.Beads) != len(all) {
		t.Errorf("result.Beads has %d entries, want the %d beads passed in", len(result.Beads), len(all))
	}
}
