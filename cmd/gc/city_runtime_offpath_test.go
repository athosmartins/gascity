package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
)

// ga-cteherb (a): with off-path tick work enabled, a slow order dispatch
// must not hold the reconciler tick, and a tick that finds the previous
// dispatch still running must not launch a second one.
func TestOffPathTickDoesNotWaitForSlowOrderDispatch(t *testing.T) {
	store := beads.NewMemStore()
	release := make(chan struct{})
	entered := make(chan struct{}, 4)
	od := &recordingOrderDispatcher{
		onDispatch: func(context.Context, string, time.Time) {
			entered <- struct{}{}
			<-release
		},
	}
	demandBuilds := atomic.Int32{}
	cr := &CityRuntime{
		cityName:            "test-city",
		cityPath:            t.TempDir(),
		cfg:                 &config.City{Workspace: config.Workspace{Name: "test-city"}},
		sp:                  runtime.NewFake(),
		standaloneCityStore: store,
		od:                  od,
		offPathTickWork:     true,
		stdout:              io.Discard,
		stderr:              io.Discard,
	}
	cr.buildFnWithSessionBeads = func(*config.City, runtime.Provider, beads.Store, map[string]beads.Store, *sessionBeadSnapshot, *sessionReconcilerTraceCycle) DesiredStateResult {
		demandBuilds.Add(1)
		return DesiredStateResult{State: map[string]TemplateParams{}}
	}
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		cr.orderDispatchWG.Wait()
	})

	runTickWithin := func(label string) {
		t.Helper()
		var dirty atomic.Bool
		var lastProviderName string
		var prevPoolRunning map[string]bool
		done := make(chan struct{})
		go func() {
			defer close(done)
			cr.tick(context.Background(), &dirty, &lastProviderName, cr.cityPath, &prevPoolRunning, "patrol")
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: tick blocked on the in-flight order dispatch", label)
		}
	}

	runTickWithin("first tick")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("order dispatch was never launched")
	}
	if demandBuilds.Load() != 1 {
		t.Fatalf("demand builds = %d, want 1 (tick must reach the session phases)", demandBuilds.Load())
	}

	runTickWithin("second tick")
	if got := od.calls.Load(); got != 1 {
		t.Fatalf("dispatch calls while first still running = %d, want 1 (single-flight)", got)
	}

	close(release)
	cr.orderDispatchWG.Wait()
	runTickWithin("third tick")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("order dispatch was not relaunched after the previous one finished")
	}
	if got := od.calls.Load(); got != 2 {
		t.Fatalf("dispatch calls = %d, want 2", got)
	}
}

// ga-cteherb (a): the slow half of a config reload (here: a bead lifecycle
// that blocks) runs off the tick. Ticks keep completing on the old config;
// the first tick after preparation finishes commits it and answers the
// manual reload.
func TestOffPathReloadPreparationDoesNotBlockTick(t *testing.T) {
	cityPath := t.TempDir()
	tomlPath := filepath.Join(cityPath, "city.toml")
	writeCityRuntimeConfig(t, tomlPath, "fake")
	cfg, configRev := loadCityRuntimeControllerConfig(t, cityPath)

	sp := runtime.NewFake()
	var stdout bytes.Buffer
	dirty := &atomic.Bool{}
	cr := newTestCityRuntime(t, CityRuntimeParams{
		CityPath:    cityPath,
		CityName:    "test-city",
		TomlPath:    tomlPath,
		ConfigRev:   configRev,
		ConfigDirty: dirty,
		Cfg:         cfg,
		SP:          sp,
		BuildFn: func(*config.City, runtime.Provider, beads.Store) DesiredStateResult {
			return DesiredStateResult{State: map[string]TemplateParams{}}
		},
		Dops:   newDrainOps(sp),
		Rec:    events.Discard,
		Stdout: &stdout,
		Stderr: io.Discard,
		PokeCh: make(chan struct{}, 1),
	})
	cr.od = nil
	cr.offPathTickWork = true

	lifecycleEntered := atomic.Int32{}
	releaseLifecycle := make(chan struct{})
	prev := cityRuntimeStartBeadsLifecycle
	cityRuntimeStartBeadsLifecycle = func(string, string, *config.City, io.Writer) error {
		lifecycleEntered.Add(1)
		<-releaseLifecycle
		return nil
	}
	t.Cleanup(func() {
		select {
		case <-releaseLifecycle:
		default:
			close(releaseLifecycle)
		}
		cityRuntimeStartBeadsLifecycle = prev
	})

	data := []byte("[workspace]\nname = \"test-city\"\n\n[beads]\nprovider = \"file\"\n\n[session]\nprovider = \"fake\"\n\n[daemon]\nshutdown_timeout = \"1s\"\n")
	if err := os.WriteFile(tomlPath, data, 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	doneCh := make(chan reloadControlReply, 1)
	cr.activeReload = &reloadRequest{doneCh: doneCh}
	dirty.Store(true)
	oldCfg := cr.cfg

	lastProviderName := "fake"
	var prevPoolRunning map[string]bool
	runTickWithin := func(label string) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			cr.tick(context.Background(), dirty, &lastProviderName, cityPath, &prevPoolRunning, "patrol")
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: tick blocked on config reload preparation", label)
		}
	}

	runTickWithin("tick launching preparation")
	deadline := time.Now().Add(5 * time.Second)
	for lifecycleEntered.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if lifecycleEntered.Load() != 1 {
		t.Fatalf("lifecycle entered %d times, want 1", lifecycleEntered.Load())
	}
	if cr.cfg != oldCfg {
		t.Fatal("config swapped before preparation finished")
	}

	dirty.Store(true) // another change arrives while preparing
	runTickWithin("tick during preparation")
	if lifecycleEntered.Load() != 1 {
		t.Fatalf("lifecycle entered %d times while a preparation was in flight, want 1 (single-flight)", lifecycleEntered.Load())
	}
	select {
	case reply := <-doneCh:
		t.Fatalf("manual reload replied before its config was applied: %+v", reply)
	default:
	}

	close(releaseLifecycle)
	select {
	case <-cr.pokeCh:
	case <-time.After(10 * time.Second):
		t.Fatal("finished preparation did not poke the reconciler")
	}

	runTickWithin("tick committing preparation")
	if cr.cfg == oldCfg {
		t.Fatal("prepared config was not committed")
	}
	if got := cr.cfg.Daemon.ShutdownTimeout; got != "1s" {
		t.Fatalf("committed shutdown_timeout = %q, want 1s", got)
	}
	select {
	case reply := <-doneCh:
		if reply.Outcome != reloadOutcomeApplied {
			t.Fatalf("reply.Outcome = %q, want %q (err=%s)", reply.Outcome, reloadOutcomeApplied, reply.Error)
		}
	default:
		t.Fatal("manual reload did not reply after the committing tick")
	}
	if cr.activeReload != nil {
		t.Fatal("activeReload was not cleared")
	}
	if !strings.Contains(stdout.String(), "Config reloaded:") {
		t.Fatalf("stdout = %q, want reload success message", stdout.String())
	}
	// The change that arrived mid-preparation is prepared next (launched by
	// the committing tick itself). The file is unchanged since the commit,
	// so that preparation resolves to the same revision.
	deadline = time.Now().Add(10 * time.Second)
	var next *preparedReload
	for next == nil && time.Now().Before(deadline) {
		next = cr.takePreparedReload()
		if next == nil {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if next == nil {
		t.Fatal("pending change was not re-prepared after the commit")
	}
	if !next.sameRevision || next.failed != nil {
		t.Fatalf("re-preparation = %+v, want same-revision no-op", next)
	}
	// The committing tick launched an order dispatch for the rebuilt
	// dispatcher; let it finish before the temp city is removed.
	cr.orderDispatchWG.Wait()
}

func newFastLaneTestRuntime(t *testing.T, sp runtime.Provider, store beads.Store) *CityRuntime {
	t.Helper()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "worker"}},
	}
	cr := &CityRuntime{
		cityName:            "test-city",
		cityPath:            t.TempDir(),
		cfg:                 cfg,
		sp:                  sp,
		standaloneCityStore: store,
		sessionDrains:       newDrainTracker(),
		asyncStartLimiter:   newAsyncStartLimiter(4),
		fastStart:           newFastStartLane(),
		rec:                 events.Discard,
		stdout:              io.Discard,
		stderr:              io.Discard,
		// No managed Dolt in this fixture: the lane's Dolt preflight mirror
		// (review 2, M2) would otherwise see a temp city as owning an
		// unpublished managed Dolt and skip every pass.
		managedDoltOwned: func(string) (bool, error) { return false, nil },
	}
	t.Cleanup(func() { cr.asyncStarts.wait(5 * time.Second) })
	return cr
}

func createNeverStartedPendingCreate(t *testing.T, store beads.Store, name string) beads.Bead {
	t.Helper()
	session, err := store.Create(beads.Bead{
		Title:  name,
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: creatingMeta(map[string]string{
			"session_name":              name,
			"template":                  "worker",
			"generation":                "1",
			"continuation_epoch":        "1",
			"instance_token":            "tok-" + name,
			"pending_create_claim":      "true",
			"pending_create_started_at": time.Now().UTC().Format(time.RFC3339),
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

// ga-cteherb (b): a never-started pending create is started by the fast
// lane without any reconciler tick running, through the same async start
// path the tick uses.
func TestFastStartLaneStartsPendingCreateWithoutTick(t *testing.T) {
	store := beads.NewMemStore()
	sp := newGatedStartProvider()
	cr := newFastLaneTestRuntime(t, sp, store)
	t.Cleanup(func() { sp.release("worker-1") })
	session := createNeverStartedPendingCreate(t, store, "worker-1")
	tp := TemplateParams{Command: "worker", SessionName: "worker-1", TemplateName: "worker"}
	cr.fastStart.publishDesired(DesiredStateResult{State: map[string]TemplateParams{"worker-1": tp}})

	if got := cr.fastStartLanePass(context.Background()); got != 1 {
		t.Fatalf("fast lane enqueued %d start(s), want 1", got)
	}
	sp.waitForStarts(t, 1)
	inFlight, err := store.Get(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if inFlight.Metadata["last_woke_at"] == "" {
		t.Fatal("fast lane start did not stamp last_woke_at (in-flight lease) before launching")
	}

	// A second pass while the start is in flight must not start it again.
	if got := cr.fastStartLanePass(context.Background()); got != 0 {
		t.Fatalf("second fast lane pass enqueued %d start(s), want 0", got)
	}
}

// The fast lane leaves alone what the tick owns: no published desired
// state yet, retries (last_woke_at set) and creates near lease expiry.
func TestFastStartLaneSkipsWhatTheTickOwns(t *testing.T) {
	store := beads.NewMemStore()
	sp := newGatedStartProvider()
	cr := newFastLaneTestRuntime(t, sp, store)
	createNeverStartedPendingCreate(t, store, "worker-1")
	tp := TemplateParams{Command: "worker", SessionName: "worker-1", TemplateName: "worker"}

	if got := cr.fastStartLanePass(context.Background()); got != 0 {
		t.Fatalf("fast lane started %d before any tick published desired state, want 0", got)
	}

	cr.fastStart.publishDesired(DesiredStateResult{State: map[string]TemplateParams{"worker-1": tp}})
	clk := clock.Real{}
	old := beads.Bead{
		Status: "open",
		Metadata: map[string]string{
			"session_name":              "worker-2",
			"state":                     "creating",
			"pending_create_claim":      "true",
			"pending_create_started_at": time.Now().Add(-8 * time.Minute).UTC().Format(time.RFC3339),
		},
	}
	retry := beads.Bead{
		Status: "open",
		Metadata: map[string]string{
			"session_name":         "worker-3",
			"state":                "creating",
			"pending_create_claim": "true",
			"last_woke_at":         time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		},
	}
	if got := fastStartLaneEligible([]beads.Bead{old, retry}, cr.cfg, clk, time.Minute); len(got) != 0 {
		t.Fatalf("eligible = %v, want none (near-expiry create and retry belong to the tick)", got)
	}
}

// ga-cteherb (b): the tick's start execution drops a candidate the fast
// lane launched after the tick began, so the two lanes never start the
// same session twice.
func TestTickStartLaneGuardDropsFastLaneLaunches(t *testing.T) {
	store := beads.NewMemStore()
	sp := newGatedStartProvider()
	cr := newFastLaneTestRuntime(t, sp, store)
	t.Cleanup(func() {
		sp.release("worker-1")
		sp.release("worker-2")
	})
	s1 := createNeverStartedPendingCreate(t, store, "worker-1")
	s2 := createNeverStartedPendingCreate(t, store, "worker-2")
	tp1 := TemplateParams{Command: "worker", SessionName: "worker-1", TemplateName: "worker"}
	tp2 := TemplateParams{Command: "worker", SessionName: "worker-2", TemplateName: "worker"}
	desired := map[string]TemplateParams{"worker-1": tp1, "worker-2": tp2}

	cr.fastStart.markTickBegan(time.Now().Add(-time.Second))
	cr.fastStart.recordLaunched([]string{"worker-1"}, time.Now())

	woken := executePlannedStartsTraced(
		context.Background(),
		[]startCandidate{{session: &s1, tp: tp1, order: 0}, {session: &s2, tp: tp2, order: 1}},
		cr.cfg, desired, sp, store, "test-city", "",
		clock.Real{}, events.Discard, time.Minute, ioDiscard{}, ioDiscard{}, nil,
		withAsyncStartExecution(),
		withAsyncStartLimiter(cr.asyncStartLimiter),
		withAsyncStartTracker(&cr.asyncStarts),
		cr.startLaneGuardOption(),
	)
	if woken != 1 {
		t.Fatalf("woken = %d, want 1 (worker-1 belongs to the fast lane)", woken)
	}
	if names := sp.waitForStarts(t, 1); len(names) != 1 || names[0] != "worker-2" {
		t.Fatalf("started = %v, want [worker-2]", names)
	}
}
