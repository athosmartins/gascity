package main

// ga-cteherb: keep slow, non-start work off the reconciler tick's critical
// path, and give pending-create sessions a fast start lane.
//
// Under load the patrol tick took ~444 s (median) instead of the configured
// patrol_interval, and Go's ticker drops late ticks, so a session created
// between ticks waited for the next full tick before its first start.
//
//   (a) order dispatch and the slow half of config reload (parse, bead
//       lifecycle, formula resolution) run on their own single-flight
//       goroutines. The tick launches them and keeps going; a tick that
//       finds one still running skips the launch and logs it. Reload's fast
//       half (swapping cfg/sp/trackers/dispatcher) still runs on the
//       reconciler goroutine, on the first tick after preparation finishes.
//   (b) a fast start lane polls for never-started pending-create sessions
//       and starts them through the same executePlannedStartsTraced path the
//       tick uses, without waiting for the next full tick. Three things keep
//       the two lanes from starting the same session twice: a mutex shared
//       with the tick's start execution, a per-session in-flight claim that
//       both lanes take before a start and hold until its outcome is known,
//       and a filter that drops from the tick every session whose fast-lane
//       start was enqueued (in-flight stamp written) after the tick began.
//
// Both are enabled by run() only (tests that drive tick() directly keep the
// historical inline behavior) and can be turned off without a rebuild:
// GC_TICK_OFFPATH=0 disables (a), GC_FAST_START_LANE=0 disables (b).

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
)

// fastStartLaneInterval is how often the fast start lane looks for
// never-started pending creates. An idle pass is one in-memory session
// snapshot read.
var fastStartLaneInterval = 15 * time.Second

// fastStartLaneMinLeaseRemaining keeps the fast lane away from creates whose
// never-started lease is close to expiring: those are the tick's to start or
// roll back, and a fast-lane start racing a rollback decided on an older
// snapshot would only produce a stale async start.
const fastStartLaneMinLeaseRemaining = pendingCreateNeverStartedTimeout / 2

// fastStartLaneRetryBackoff keeps the lane from re-attempting a session it
// already tried to start (ga-cteherb review 2, L2): a create whose prepare
// keeps failing would otherwise be retried every pass, each attempt writing
// a new generation to the store. The tick still retries it on its own.
var fastStartLaneRetryBackoff = 2 * time.Minute

// fastStartLaneFSPressureHigh reports whether the tick would skip its body
// for FS pressure right now (ga-cteherb review 2, M2). Read-only: the skip
// counters belong to the tick goroutine.
var fastStartLaneFSPressureHigh = func(stderr io.Writer) bool {
	status, ok := currentFSPressureStatus(stderr)
	return ok && status.High
}

// fastStartLaunchMemory bounds how long a fast-lane launch is remembered for
// the tick-side duplicate filter.
const fastStartLaunchMemory = 30 * time.Minute

func tickOffPathEnabled() bool {
	return strings.TrimSpace(os.Getenv("GC_TICK_OFFPATH")) != "0"
}

func fastStartLaneEnabled() bool {
	return strings.TrimSpace(os.Getenv("GC_FAST_START_LANE")) != "0"
}

// ---------------------------------------------------------------------------
// (a) order dispatch off the tick
// ---------------------------------------------------------------------------

// launchOrderDispatch starts dispatchOrders on its own goroutine unless a
// previous off-path dispatch is still running (single-flight). It returns
// whether a dispatch was launched.
func (cr *CityRuntime) launchOrderDispatch(ctx context.Context, cityRoot string) bool {
	if ctx.Err() != nil {
		return false
	}
	if !cr.orderDispatchActive.CompareAndSwap(false, true) {
		fmt.Fprintf(cr.stderr, "%s: order dispatch: previous off-path dispatch still running; skipping launch this tick\n", cr.logPrefix) //nolint:errcheck // best-effort stderr
		return false
	}
	cr.orderDispatchWG.Add(1)
	go func() {
		defer cr.orderDispatchWG.Done()
		defer cr.orderDispatchActive.Store(false)
		started := time.Now()
		cr.safeTick(func() {
			cr.dispatchOrders(ctx, cityRoot)
		}, "orders-offpath")
		if elapsed := time.Since(started); elapsed >= 10*time.Second {
			fmt.Fprintf(cr.stderr, "%s: order dispatch: off-path dispatch finished elapsed=%s\n", cr.logPrefix, elapsed.Round(time.Millisecond)) //nolint:errcheck // best-effort stderr
		}
	}()
	return true
}

// waitForOffPathOrderDispatch waits up to timeout for an in-flight off-path
// order dispatch. It returns false when the dispatch is still running.
func (cr *CityRuntime) waitForOffPathOrderDispatch(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		cr.orderDispatchWG.Wait()
		close(done)
	}()
	if timeout <= 0 {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// ---------------------------------------------------------------------------
// (a) config reload preparation off the tick
// ---------------------------------------------------------------------------

// launchReloadPrepare consumes the dirty flag and runs prepareReload on its
// own goroutine. At most one preparation exists at a time: the slot stays
// taken until the reconciler commits the prepared result.
func (cr *CityRuntime) launchReloadPrepare(dirty *atomic.Bool, lastProviderName, cityRoot string) bool {
	if dirty == nil || !dirty.Load() {
		return false
	}
	if !cr.reloadPrepActive.CompareAndSwap(false, true) {
		fmt.Fprintf(cr.stderr, "%s: config reload: previous preparation still in flight; tick continues on current config\n", cr.logPrefix) //nolint:errcheck // best-effort stderr
		return false
	}
	if !dirty.Swap(false) {
		cr.reloadPrepActive.Store(false)
		return false
	}
	source := reloadSourceWatch
	var manual *reloadRequest
	cr.reloadMu.Lock()
	if cr.activeReload != nil {
		source = reloadSourceManual
		manual = cr.activeReload
	}
	cr.reloadMu.Unlock()
	configRev := cr.configRev
	fmt.Fprintf(cr.stderr, "%s: config reload: preparing off the reconciler tick (source=%s)\n", cr.logPrefix, source) //nolint:errcheck // best-effort stderr
	go func() {
		started := time.Now()
		var prep *preparedReload
		panicked := cr.safeTick(func() {
			prep = cr.prepareReload(cityRoot, lastProviderName, configRev, source)
		}, "reload-prepare")
		if panicked || prep == nil {
			if manual == nil {
				// Same as an inline reload that panicked: keep the change
				// pending so the next tick retries it.
				dirty.Store(true)
				cr.reloadPrepActive.Store(false)
				return
			}
			prep = &preparedReload{
				source: source,
				failed: &reloadControlReply{
					Outcome: reloadOutcomeFailed,
					Error:   "Reload failed because config reload preparation panicked before completion.",
				},
			}
		}
		prep.manual = manual
		fmt.Fprintf(cr.stderr, "%s: config reload: preparation finished elapsed=%s; next tick applies it\n", cr.logPrefix, time.Since(started).Round(time.Millisecond)) //nolint:errcheck // best-effort stderr
		cr.reloadPrepMu.Lock()
		cr.reloadPrepReady = prep
		cr.reloadPrepMu.Unlock()
		select {
		case cr.pokeCh <- struct{}{}:
		default:
		}
	}()
	return true
}

// preparedReloadPending reports a finished preparation not yet committed.
func (cr *CityRuntime) preparedReloadPending() bool {
	cr.reloadPrepMu.Lock()
	defer cr.reloadPrepMu.Unlock()
	return cr.reloadPrepReady != nil
}

// takePreparedReload returns a finished preparation (and frees the
// single-flight slot), or nil when none is ready.
func (cr *CityRuntime) takePreparedReload() *preparedReload {
	cr.reloadPrepMu.Lock()
	defer cr.reloadPrepMu.Unlock()
	prep := cr.reloadPrepReady
	if prep != nil {
		cr.reloadPrepReady = nil
		cr.reloadPrepActive.Store(false)
	}
	return prep
}

// ---------------------------------------------------------------------------
// (b) fast start lane
// ---------------------------------------------------------------------------

type fastStartLane struct {
	// startMu is held by whichever lane is executing starts: the tick holds
	// it around executePlannedStartsTraced (via startLaneGuard), the fast
	// lane for its whole selection + execution.
	startMu sync.Mutex

	mu sync.Mutex
	// launched records when a fast-lane start was actually enqueued, i.e.
	// after its in-flight stamp (last_woke_at) was written. Starts that
	// were skipped or failed before that are never recorded.
	launched  map[string]time.Time
	tickBegan time.Time
	desired   *DesiredStateResult
	// claims holds every session either lane is starting right now, from
	// just before its start is prepared until its outcome is committed
	// (async) or the start is abandoned.
	claims map[string]struct{}
	// attempted records when the fast lane last took a start claim for a
	// session, successful or not (L2 backoff).
	attempted map[string]time.Time
}

func newFastStartLane() *fastStartLane {
	return &fastStartLane{
		launched:  make(map[string]time.Time),
		claims:    make(map[string]struct{}),
		attempted: make(map[string]time.Time),
	}
}

// recordAttempt notes a fast-lane start attempt for the retry backoff.
func (l *fastStartLane) recordAttempt(name string, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.attempted[name] = at
}

// recentlyAttempted reports whether the lane tried to start name within
// fastStartLaneRetryBackoff of now, pruning expired entries.
func (l *fastStartLane) recentlyAttempted(name string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for n, at := range l.attempted {
		if now.Sub(at) >= fastStartLaneRetryBackoff {
			delete(l.attempted, n)
		}
	}
	_, ok := l.attempted[name]
	return ok
}

// claim takes the in-flight start claim for name. It fails when the other
// lane (or an earlier start of this one) still owns the session's start.
func (l *fastStartLane) claim(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, held := l.claims[name]; held {
		return false
	}
	l.claims[name] = struct{}{}
	return true
}

func (l *fastStartLane) release(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.claims, name)
}

func (l *fastStartLane) claimed(name string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, held := l.claims[name]
	return held
}

// lockForReloadCommit is taken by the tick around committing a prepared
// reload: it waits for a fast-lane pass that is executing starts and drops
// the published desired state (built from the pre-reload config) until the
// committing tick republishes it. No fast-lane start straddles the swap.
func (l *fastStartLane) lockForReloadCommit() func() {
	if l == nil {
		return func() {}
	}
	l.startMu.Lock()
	l.mu.Lock()
	l.desired = nil
	l.mu.Unlock()
	return l.startMu.Unlock
}

// markTickBegan records the start of a reconciler tick. Every snapshot the
// tick uses for start decisions is taken after this instant.
func (l *fastStartLane) markTickBegan(now time.Time) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tickBegan = now
	for name, at := range l.launched {
		if now.Sub(at) > fastStartLaunchMemory {
			delete(l.launched, name)
		}
	}
}

// publishDesired stores a private copy of the tick's refreshed desired
// state so the fast lane can derive template params without rebuilding
// demand.
func (l *fastStartLane) publishDesired(result DesiredStateResult) {
	if l == nil {
		return
	}
	cp := result
	cp.State = cloneDesiredState(result.State)
	cp.BaseState = cloneDesiredState(result.BaseState)
	cp.PoolScaleCheckPartialTemplates = maps.Clone(result.PoolScaleCheckPartialTemplates)
	cp.NamedScaleCheckPartialTemplates = maps.Clone(result.NamedScaleCheckPartialTemplates)
	l.mu.Lock()
	l.desired = &cp
	l.mu.Unlock()
}

func (l *fastStartLane) desiredSnapshot() (DesiredStateResult, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.desired == nil {
		return DesiredStateResult{}, false
	}
	cp := *l.desired
	cp.State = cloneDesiredState(l.desired.State)
	cp.BaseState = cloneDesiredState(l.desired.BaseState)
	return cp, true
}

func (l *fastStartLane) recordLaunched(names []string, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, name := range names {
		l.launched[name] = at
	}
}

// startLaneGuard coordinates a start execution with the other start lane:
// enter serializes executions, filter drops candidates the caller's
// snapshot is stale for, claim/release bracket each candidate's start
// (released when the async start's outcome is committed, or at once when the
// start is abandoned), and enqueued reports a start that really launched.
type startLaneGuard interface {
	enter() func()
	filter(candidates []startCandidate, stderr io.Writer) []startCandidate
	claim(name string) bool
	release(name string)
	enqueued(name string)
}

func withStartLaneGuard(guard startLaneGuard) startExecutionOption {
	return func(opts *startExecutionOptions) {
		opts.laneGuard = guard
	}
}

type tickStartLaneGuard struct{ lane *fastStartLane }

func (g tickStartLaneGuard) claim(name string) bool { return g.lane.claim(name) }
func (g tickStartLaneGuard) release(name string)    { g.lane.release(name) }
func (g tickStartLaneGuard) enqueued(string)        {}

// fastLaneStartGuard is the fast lane's side: the pass already holds
// startMu, so enter and filter are no-ops; enqueued records the launch for
// the tick-side filter only once the start really went out.
type fastLaneStartGuard struct{ lane *fastStartLane }

func (g fastLaneStartGuard) enter() func() { return func() {} }
func (g fastLaneStartGuard) filter(candidates []startCandidate, _ io.Writer) []startCandidate {
	return candidates
}
func (g fastLaneStartGuard) claim(name string) bool {
	if !g.lane.claim(name) {
		return false
	}
	g.lane.recordAttempt(name, time.Now())
	return true
}
func (g fastLaneStartGuard) release(name string) { g.lane.release(name) }
func (g fastLaneStartGuard) enqueued(name string) {
	g.lane.recordLaunched([]string{name}, time.Now())
}

func (g tickStartLaneGuard) enter() func() {
	g.lane.startMu.Lock()
	return g.lane.startMu.Unlock
}

func (g tickStartLaneGuard) filter(candidates []startCandidate, stderr io.Writer) []startCandidate {
	g.lane.mu.Lock()
	since := g.lane.tickBegan
	launched := make(map[string]time.Time, len(g.lane.launched))
	for name, at := range g.lane.launched {
		launched[name] = at
	}
	g.lane.mu.Unlock()
	if len(launched) == 0 {
		return candidates
	}
	kept := candidates[:0:0]
	for _, candidate := range candidates {
		if at, ok := launched[candidate.name()]; ok && !at.Before(since) {
			fmt.Fprintf(stderr, "session reconciler: skipping start of %s: fast start lane launched it at %s, after this tick's snapshot\n", candidate.name(), at.UTC().Format(time.RFC3339)) //nolint:errcheck // best-effort stderr
			continue
		}
		kept = append(kept, candidate)
	}
	return kept
}

// fastStartLaneEligible returns the sessions the fast lane may start: open,
// never-started pending creates (pending_create_claim=true, no last_woke_at)
// in start-pending/creating state, not failed, not quarantined, and with at
// least fastStartLaneMinLeaseRemaining of their never-started lease left.
// Anything else — retries after a failed start, lease-expired creates,
// restarts — stays with the full tick.
func fastStartLaneEligible(sessions []beads.Bead, cfg *config.City, clk clock.Clock, startupTimeout time.Duration) []beads.Bead {
	now := clk.Now()
	var out []beads.Bead
	for _, session := range sessions {
		if !isNeverStartedPendingCreate(session) {
			continue
		}
		if !pendingCreateQueuedOrCreatingState(session.Metadata["state"]) {
			continue
		}
		if strings.TrimSpace(session.Metadata["session_name"]) == "" {
			continue
		}
		if isFailedCreateSessionBead(session) || sessionIsQuarantined(session, clk) {
			continue
		}
		if pendingCreateStartInFlight(session, clk, startupTimeout) {
			continue
		}
		if !pendingCreateSessionStillLeased(session, cfg, clk) {
			continue
		}
		// Same lease anchor as pendingCreateNeverStartedLeaseExpired.
		anchor := session.CreatedAt
		if started, ok := parseRFC3339Metadata(session.Metadata["pending_create_started_at"]); ok {
			anchor = started
		}
		if seen, ok := pendingCreateFirstSeenAt(session); ok && seen.After(anchor) {
			anchor = seen
		}
		if anchor.IsZero() || anchor.Add(pendingCreateNeverStartedTimeout).Sub(now) < fastStartLaneMinLeaseRemaining {
			continue
		}
		out = append(out, session)
	}
	return out
}

// runFastStartLane polls for never-started pending creates until ctx ends.
func (cr *CityRuntime) runFastStartLane(ctx context.Context) {
	ticker := time.NewTicker(fastStartLaneInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		cr.safeTick(func() {
			cr.fastStartLanePass(ctx)
		}, "fast-start-lane")
	}
}

// fastStartLanePass starts eligible pending creates through the tick's own
// start path (executePlannedStartsTraced, async, sharing the runtime's
// async limiter and tracker). Returns the number of starts enqueued.
func (cr *CityRuntime) fastStartLanePass(ctx context.Context) int {
	lane := cr.fastStart
	if lane == nil || ctx.Err() != nil || cr.sessionDrains == nil {
		return 0
	}
	// A prepared reload waiting for commit means the current cfg is about
	// to be replaced: leave starts to the committing tick.
	if cr.preparedReloadPending() {
		return 0
	}
	// M2: skip whenever the tick would skip its starts or repair Dolt first.
	if fastStartLaneFSPressureHigh(cr.stderr) || cr.managedDoltUnpublishedForLane() {
		return 0
	}
	cr.serviceStateMu.RLock()
	cfg, sp := cr.cfg, cr.sp
	cr.serviceStateMu.RUnlock()
	if cfg == nil || sp == nil || citySuspended(cfg) {
		return 0
	}
	store := cr.cityBeadStore()
	if store == nil {
		return 0
	}
	base, ok := lane.desiredSnapshot()
	if !ok {
		return 0 // no tick has published desired state yet
	}
	clk := clock.Real{}
	startupTimeout := cfg.Session.StartupTimeoutDuration()
	// Read the store directly, not through cr.loadSessionBeadSnapshot: that
	// one registers pending creates as seen by a tick, which starts their
	// never-started lease clock (ga-h2y6rsc). Only ticks may do that, or the
	// lane would shorten the lease a create gets from the tick.
	snapshot, err := loadSessionBeadSnapshot(store)
	if err != nil || snapshot == nil || !lane.anyActionable(fastStartLaneEligible(snapshot.Open(), cfg, clk, startupTimeout), cfg) {
		return 0 // nothing the lane would start: skip the costly desired-state refresh
	}
	desired := refreshDesiredStateWithSessionBeads(base, cr.cityName, cr.cityPath, cfg, sp, store, snapshot, cr.stderr)
	if ctx.Err() != nil {
		return 0
	}
	if !lane.startMu.TryLock() {
		return 0 // the tick is executing starts right now; it covers them or the next pass does
	}
	defer lane.startMu.Unlock()
	// A reload committed (or became ready) while we refreshed: cfg and the
	// desired state are pre-reload. Commit holds startMu, so once this
	// check passes no commit can interleave with the execution below.
	cr.serviceStateMu.RLock()
	cfgNow := cr.cfg
	cr.serviceStateMu.RUnlock()
	if cfgNow != cfg || cr.preparedReloadPending() {
		return 0
	}
	// Re-read after taking the lock: a tick start execution that just
	// finished wrote last_woke_at / in-flight leases we must honor.
	snapshot, err = loadSessionBeadSnapshot(store)
	if err != nil || snapshot == nil {
		return 0
	}
	phSnap := loadProviderHealthSnapshot(cr.cityPath)
	var candidates []startCandidate
	var names []string
	for _, session := range fastStartLaneEligible(snapshot.Open(), cfg, clk, startupTimeout) {
		name := strings.TrimSpace(session.Metadata["session_name"])
		if lane.claimed(name) {
			continue // the tick's async start of it is still in flight
		}
		if lane.recentlyAttempted(name, time.Now()) {
			continue // L2: the lane already tried it; the tick retries
		}
		tp, ok := desired.State[name]
		if !ok {
			continue
		}
		if isControlDispatcherTemplate(cfg, tp.TemplateName) || isControlDispatcherTemplate(cfg, session.Metadata["template"]) {
			continue // M1: controlDispatcherTick reconciles these outside the lane claim
		}
		if agent := findAgentByTemplate(cfg, tp.TemplateName); agent != nil && agent.Suspended {
			continue
		}
		if tp.ResolvedProvider != nil {
			if healthy, present := phSnap.check(tp.ResolvedProvider.Name); present && !healthy {
				continue
			}
		}
		if running, _ := observeRuntimeProviderLiveness(sp, name, tp.Hints.ProcessNames); running || sessionLivenessUncertain(sp) {
			continue // a runtime (or an unknown) exists: the tick owns it
		}
		bead := session
		bead.Metadata = maps.Clone(session.Metadata)
		candidates = append(candidates, startCandidate{session: &bead, tp: tp, order: len(candidates)})
		names = append(names, name)
	}
	if len(candidates) == 0 {
		return 0
	}
	limiter := cr.asyncStartLimiter
	if limiter == nil {
		return 0
	}
	sort.Strings(names)
	// Launches are recorded per session by fastLaneStartGuard.enqueued, only
	// for starts that really went out (in-flight stamp written).
	fmt.Fprintf(cr.stderr, "%s: fast start lane: starting %d pending-create session(s) ahead of the next tick: %s\n", cr.logPrefix, len(candidates), strings.Join(names, ", ")) //nolint:errcheck // best-effort stderr
	return executePlannedStartsTraced(
		ctx, candidates, cfg, desired.State, sp, store, cr.cityName, cr.cityPath,
		clk, cr.rec, startupTimeout, cr.stdout, cr.stderr, nil,
		withAsyncStartExecution(),
		withAsyncStartFollowUp(cr.requestAsyncStartFollowUpTick),
		withAsyncStartLimiter(limiter),
		withAsyncStartTracker(&cr.asyncStarts),
		withStartLaneGuard(fastLaneStartGuard{lane: lane}),
	)
}

// anyActionable reports whether some eligible session is not claimed, not
// inside the L2 backoff and not a control-dispatcher session (M1).
func (l *fastStartLane) anyActionable(eligible []beads.Bead, cfg *config.City) bool {
	now := time.Now()
	for _, session := range eligible {
		name := strings.TrimSpace(session.Metadata["session_name"])
		if l.claimed(name) || l.recentlyAttempted(name, now) || isControlDispatcherTemplate(cfg, session.Metadata["template"]) {
			continue
		}
		return true
	}
	return false
}

// isControlDispatcherTemplate reports whether template names a configured
// control-dispatcher agent (city or rig scoped).
func isControlDispatcherTemplate(cfg *config.City, template string) bool {
	template = strings.TrimSpace(template)
	if template == "" {
		return false
	}
	if agent := findAgentByTemplate(cfg, template); agent != nil {
		return agent.Name == config.ControlDispatcherAgentName
	}
	return template == config.ControlDispatcherAgentName
}

// managedDoltUnpublishedForLane mirrors the tick's managed-Dolt preflight
// (ensureManagedDoltPublishedForRuntime) read-only: when the city owns a
// managed Dolt that has no published port, the tick repairs it before any
// start, so the lane leaves starts to the tick. It never runs the repair.
func (cr *CityRuntime) managedDoltUnpublishedForLane() bool {
	if !cityUsesBdStoreContract(cr.cityPath) {
		return false
	}
	ownedFn := cr.managedDoltOwned
	if ownedFn == nil {
		ownedFn = managedDoltLifecycleOwned
	}
	owned, err := ownedFn(cr.cityPath)
	if err != nil || !owned {
		return false // same as the tick: preflight error or unmanaged → starts proceed
	}
	portFn := cr.managedDoltPort
	if portFn == nil {
		portFn = currentResolvableManagedDoltPort
	}
	return portFn(cr.cityPath) == ""
}

// startLaneGuardOption returns the tick-side guard option, or nil when the
// fast start lane is disabled.
func (cr *CityRuntime) startLaneGuardOption() startExecutionOption {
	if cr.fastStart == nil {
		return nil
	}
	return withStartLaneGuard(tickStartLaneGuard{lane: cr.fastStart})
}
