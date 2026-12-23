package session

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
)

// ga-8iup13o (ported to v1.5.3 under ga-9m8pn3b): `gc session list` asked the
// runtime about every non-closed session, one after the other. The transport
// derivation ended with an `m.sp.IsRunning(name)` whose result was thrown away
// (both branches returned "", false): one ssh round trip per remote session on
// the exec/hybrid provider, for nothing.

// newProbeListBead creates a session bead without transport metadata.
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

func startProbeSession(t *testing.T, sp runtime.Provider, name string) {
	t.Helper()
	if err := sp.Start(context.Background(), name, runtime.Config{}); err != nil {
		t.Fatalf("start fake runtime session %s: %v", name, err)
	}
}

func listProbeSessions(t *testing.T, mgr *Manager) map[string]Info {
	t.Helper()
	infos, err := mgr.List("", "")
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}
	byName := make(map[string]Info, len(infos))
	for _, info := range infos {
		byName[info.SessionName] = info
	}
	return byName
}

func TestListDoesNotProbeRuntimeForInactiveSessions(t *testing.T) {
	store := beads.NewMemStore()
	sp := runtime.NewFake()
	mgr := NewManagerWithOptions(store, sp)

	asleep := []string{"probe-asleep-1", "probe-asleep-2", "probe-asleep-3"}
	for _, name := range asleep {
		newProbeListBead(t, store, name, "asleep")
	}
	newProbeListBead(t, store, "probe-active-alive", "active")
	newProbeListBead(t, store, "probe-active-stale", "active")
	startProbeSession(t, sp, "probe-active-alive")

	got := listProbeSessions(t, mgr)

	for _, name := range asleep {
		if got[name].State != StateAsleep {
			t.Errorf("%s state = %q, want asleep", name, got[name].State)
		}
		if n := sp.CountCalls("IsRunning", name); n != 0 {
			t.Errorf("%s: IsRunning called %d times for a session that is not active, want 0", name, n)
		}
	}
	if got["probe-active-alive"].State != StateActive {
		t.Errorf("probe-active-alive state = %q, want active", got["probe-active-alive"].State)
	}
	if got["probe-active-stale"].State != StateAsleep {
		t.Errorf("probe-active-stale state = %q, want asleep (bead says active, runtime is gone)", got["probe-active-stale"].State)
	}
	// An active bead needs exactly one liveness answer.
	for _, name := range []string{"probe-active-alive", "probe-active-stale"} {
		if n := sp.CountCalls("IsRunning", name); n != 1 {
			t.Errorf("%s: IsRunning called %d times, want exactly 1", name, n)
		}
	}
}

func TestTransportForBeadDoesNotProbeRuntime(t *testing.T) {
	store := beads.NewMemStore()
	sp := runtime.NewFake()
	mgr := NewManagerWithOptions(store, sp)
	b := newProbeListBead(t, store, "probe-transport", "active")

	transport, verified := mgr.transportForBead(b, "probe-transport")

	if transport != "" || verified {
		t.Errorf("transportForBead = (%q, %v), want (\"\", false)", transport, verified)
	}
	if n := sp.CountCalls("IsRunning", "probe-transport"); n != 0 {
		t.Errorf("IsRunning called %d times, want 0 (the answer is discarded)", n)
	}
}

// overlapProvider records how many GetLastActivity calls are in flight at once
// and holds each caller until a second one arrives (or the wait lapses), so a
// serial listing can never observe an overlap while a concurrent one always
// does, without depending on wall-clock measurements.
type overlapProvider struct {
	*runtime.Fake

	mu          sync.Mutex
	inflight    int
	maxInflight int
	met         chan struct{}
	metOnce     sync.Once
	wait        time.Duration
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

func TestListProbesActiveSessionsConcurrentlyWithinBound(t *testing.T) {
	store := beads.NewMemStore()
	sp := &overlapProvider{Fake: runtime.NewFake(), met: make(chan struct{}), wait: 500 * time.Millisecond}
	mgr := NewManagerWithOptions(store, sp)

	const sessions = 24
	for i := 0; i < sessions; i++ {
		name := fmt.Sprintf("conc-%02d", i)
		newProbeListBead(t, store, name, "active")
		startProbeSession(t, sp, name)
	}

	if got := listProbeSessions(t, mgr); len(got) != sessions {
		t.Fatalf("listed %d sessions, want %d", len(got), sessions)
	}
	if got := sp.observedMax(); got < 2 {
		t.Fatalf("max concurrent runtime probes = %d, want >= 2: asking about one session after the other costs N x latency", got)
	}
	if got := sp.observedMax(); got > 8 {
		t.Fatalf("max concurrent runtime probes = %d, want <= 8: the fan-out must stay bounded", got)
	}
}

func TestListFromInfosKeepsFeedOrderAndStates(t *testing.T) {
	store := beads.NewMemStore()
	sp := runtime.NewFake()
	mgr := NewManagerWithOptions(store, sp)

	want := map[string]State{}
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("order-%02d", i)
		state := "asleep"
		want[name] = StateAsleep
		switch i % 3 {
		case 0:
			state = "active"
			startProbeSession(t, sp, name)
			want[name] = StateActive
		case 1:
			state = "active" // bead says active, runtime is gone
		}
		newProbeListBead(t, store, name, state)
	}
	feed, err := mgr.PersistedStore().ListAll(ListAllOptions{Sort: beads.SortCreatedDesc})
	if err != nil {
		t.Fatalf("list feed: %v", err)
	}
	ids := make([]string, len(feed))
	for i, info := range feed {
		ids[i] = info.ID
	}

	result := mgr.ListFromInfos(feed, "", "")

	if len(result) != len(ids) {
		t.Fatalf("listed %d sessions, want %d", len(result), len(ids))
	}
	for i, info := range result {
		if info.ID != ids[i] {
			t.Fatalf("position %d: got session %s, want %s", i, info.ID, ids[i])
		}
		if info.State != want[info.SessionName] {
			t.Errorf("%s state = %q, want %q", info.SessionName, info.State, want[info.SessionName])
		}
	}
}

type panicProvider struct{ *runtime.Fake }

func (p panicProvider) GetLastActivity(string) (time.Time, error) { panic("probe boom") }

// A panic inside a probe must reach the caller's goroutine, where HTTP handlers
// and the CLI can recover it, as it did when the loop was serial.
func TestListReraisesProbePanicOnCaller(t *testing.T) {
	store := beads.NewMemStore()
	sp := panicProvider{runtime.NewFake()}
	mgr := NewManagerWithOptions(store, sp)
	for _, name := range []string{"boom-a", "boom-b", "boom-c"} {
		newProbeListBead(t, store, name, "active")
		startProbeSession(t, sp, name)
	}

	defer func() {
		if r := recover(); r != "probe boom" {
			t.Fatalf("recovered %v, want \"probe boom\"", r)
		}
	}()
	_, _ = mgr.List("", "")
	t.Fatal("List returned, want panic")
}
