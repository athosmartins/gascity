package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/orders"
)

// cronNeverRunOrder is an exec cron order with no tracking history at all —
// the shape of every freshly added cron order (ga-yv7t1z9).
func cronNeverRunOrder(schedule string) []orders.Order {
	return []orders.Order{{
		Name:     "never-ran-cron",
		Trigger:  "cron",
		Schedule: schedule,
		Exec:     "$ORDER_DIR/scripts/run.sh",
		Source:   "/city/orders/never-ran-cron.toml",
	}}
}

// fakeClockStore stamps every bead's CreatedAt with a settable test clock.
// MemStore stamps wall-clock time, which would make tracking beads look like
// they were created in the real present rather than at the simulated tick —
// and checkCron compares lastRun with the simulated `now`.
type fakeClockStore struct {
	beads.Store

	clock     time.Time
	createdAt map[string]time.Time
}

func newFakeClockStore() *fakeClockStore {
	return &fakeClockStore{Store: beads.NewMemStore(), createdAt: map[string]time.Time{}}
}

func (s *fakeClockStore) stamp(b beads.Bead) beads.Bead {
	if at, ok := s.createdAt[b.ID]; ok {
		b.CreatedAt = at
	}
	return b
}

func (s *fakeClockStore) Create(b beads.Bead) (beads.Bead, error) {
	created, err := s.Store.Create(b)
	if err != nil {
		return beads.Bead{}, err
	}
	s.createdAt[created.ID] = s.clock
	return s.stamp(created), nil
}

func (s *fakeClockStore) Get(id string) (beads.Bead, error) {
	b, err := s.Store.Get(id)
	return s.stamp(b), err
}

func (s *fakeClockStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	out, err := s.Store.List(q)
	for i := range out {
		out[i] = s.stamp(out[i])
	}
	return out, err
}

func (s *fakeClockStore) ListOpen(status ...string) ([]beads.Bead, error) {
	out, err := s.Store.ListOpen(status...)
	for i := range out {
		out[i] = s.stamp(out[i])
	}
	return out, err
}

// tick runs one dispatcher evaluation at the simulated instant `at`.
func (s *fakeClockStore) tick(t *testing.T, ad orderDispatcher, cityPath string, at time.Time) {
	t.Helper()
	s.clock = at
	ad.dispatch(context.Background(), cityPath, at)
	ad.drain(context.Background())
}

// TestOrderDispatchCronNeverRunCatchesUpMissedMinute reproduces ga-yv7t1z9.
// The controller tick under load lands every 20+ minutes, so the exact
// scheduled minute is almost never evaluated. A cron order WITH history gets
// catch-up; one that never ran must get it too for every occurrence that
// falls AFTER the dispatcher first evaluated it. Before the fix the order
// stayed "schedule not matched" forever (checkCron skips catch-up when
// lastRun is zero) and never fired.
func TestOrderDispatchCronNeverRunCatchesUpMissedMinute(t *testing.T) {
	store := newFakeClockStore()
	var rec memRecorder
	var runs atomic.Int32
	fakeExec := func(_ context.Context, _, _ string, _ []string) ([]byte, error) {
		runs.Add(1)
		return []byte("ok\n"), nil
	}
	ad := buildOrderDispatcherFromListExec(cronNeverRunOrder("30 13 * * *"), store, nil, fakeExec, &rec)
	if ad == nil {
		t.Fatal("expected non-nil dispatcher")
	}
	cityPath := t.TempDir()

	// First evaluation, 10 minutes BEFORE the scheduled minute: nothing due.
	store.tick(t, ad, cityPath, time.Date(2026, 12, 9, 13, 20, 0, 0, time.UTC))
	if got := runs.Load(); got != 0 {
		t.Fatalf("runs after 13:20 tick = %d, want 0 (13:30 not reached yet)", got)
	}

	// The next tick only arrives at 13:45 — the 13:30 minute was never
	// evaluated. The occurrence is after the first evaluation, so it is due.
	store.tick(t, ad, cityPath, time.Date(2026, 12, 9, 13, 45, 0, 0, time.UTC))
	if got := runs.Load(); got != 1 {
		t.Fatalf("runs after 13:45 tick = %d, want 1 (missed 13:30 occurrence must be caught up)", got)
	}

	// The tracking bead is now the history: the same occurrence must not fire twice.
	store.tick(t, ad, cityPath, time.Date(2026, 12, 9, 14, 5, 0, 0, time.UTC))
	if got := runs.Load(); got != 1 {
		t.Fatalf("runs after 14:05 tick = %d, want 1 (13:30 already fired, next is tomorrow)", got)
	}
}

// TestOrderDispatchCronNeverRunDoesNotBackfillBeforeFirstEvaluation guards
// the intent of the original "never back-filling history" comment: an
// occurrence that was scheduled BEFORE the dispatcher ever saw the order must
// stay unfired, otherwise adding a cron order late in the day would fire it
// at once.
func TestOrderDispatchCronNeverRunDoesNotBackfillBeforeFirstEvaluation(t *testing.T) {
	store := newFakeClockStore()
	var rec memRecorder
	var runs atomic.Int32
	fakeExec := func(_ context.Context, _, _ string, _ []string) ([]byte, error) {
		runs.Add(1)
		return []byte("ok\n"), nil
	}
	ad := buildOrderDispatcherFromListExec(cronNeverRunOrder("30 13 * * *"), store, nil, fakeExec, &rec)
	if ad == nil {
		t.Fatal("expected non-nil dispatcher")
	}
	cityPath := t.TempDir()

	// First sighting is 15 minutes AFTER today's 13:30: that slot is history.
	store.tick(t, ad, cityPath, time.Date(2026, 12, 9, 13, 45, 0, 0, time.UTC))
	store.tick(t, ad, cityPath, time.Date(2026, 12, 9, 14, 10, 0, 0, time.UTC))
	if got := runs.Load(); got != 0 {
		t.Fatalf("runs = %d, want 0 (13:30 predates the first evaluation; no back-fill)", got)
	}
}

// TestOrderDispatchCronNeverRunFiresOnExactMatchOnFirstEvaluation keeps the
// pre-existing exact-minute path intact: first evaluation landing on the
// scheduled minute fires exactly once.
func TestOrderDispatchCronNeverRunFiresOnExactMatchOnFirstEvaluation(t *testing.T) {
	store := newFakeClockStore()
	var rec memRecorder
	var runs atomic.Int32
	fakeExec := func(_ context.Context, _, _ string, _ []string) ([]byte, error) {
		runs.Add(1)
		return []byte("ok\n"), nil
	}
	ad := buildOrderDispatcherFromListExec(cronNeverRunOrder("30 13 * * *"), store, nil, fakeExec, &rec)
	if ad == nil {
		t.Fatal("expected non-nil dispatcher")
	}
	cityPath := t.TempDir()

	store.tick(t, ad, cityPath, time.Date(2026, 12, 9, 13, 30, 20, 0, time.UTC))
	if got := runs.Load(); got != 1 {
		t.Fatalf("runs after exact-minute first tick = %d, want 1", got)
	}
	store.tick(t, ad, cityPath, time.Date(2026, 12, 9, 13, 30, 50, 0, time.UTC))
	if got := runs.Load(); got != 1 {
		t.Fatalf("runs after second tick in the same minute = %d, want 1 (already run this minute)", got)
	}
}
