package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ga-j91tsls: the automatic recovery paths (the two doors below, and the
// "recover" provider op) refuse to run from a process at nice > 0. An explicit
// `gc dolt start` or `gc dolt restart` from a niced shell is not gated here.
//
// Whatever Dolt such a process spawns is its child and inherits the nice, and
// lowering it back needs root (setpriority: Permission denied), so the server
// stays slow for as long as it lives. Every agent session is born at nice 15
// (claude-lowprio.sh, ga-rj7b1a), and a `bd`/`gc` call inside one reaches the
// managed-Dolt recovery by two doors: the reactive bd-failure retry
// (bdCommandRunnerWithManagedRetryErr) and the env-setup health check
// (healthBeadsProvider). 14/12 12:45: one of them stopped a healthy-but-saturated
// 16 h Dolt and brought up three replacements, all nice 15, with the load at ~100.
//
// The recovery is not lost: the controller tick, the launchd jobs and the city
// watchdogs run at nice 0 and walk the same recover/start doors, so a niced
// caller leaves it to them (the plain bd retry still happens).
//
// Three states, never collapsed (the destructive default under doubt is inert):
//   - nice <= 0, or the override set: recovery allowed;
//   - nice > 0:                       refused;
//   - nice unreadable:                refused, with a message that says so.

// managedDoltAllowNicedEnv is the escape hatch for the day no nice-0 actor is
// alive to recover the Dolt: set it to exactly "1" in the shell that runs the
// recovery. Anything else (empty, "true", "0") leaves the guard on.
const managedDoltAllowNicedEnv = "GC_MANAGED_DOLT_ALLOW_NICED"

// errManagedDoltNiced is the error a refused lifecycle action returns.
var errManagedDoltNiced = errors.New("managed dolt recovery refused from a low-priority process")

// managedDoltCallerNiceFn reads the nice value of this process. Stubbable for
// tests.
var managedDoltCallerNiceFn = readOwnNice

// readOwnNice returns the nice of this process through getpriority(2).
func readOwnNice() (int, error) {
	raw, err := syscall.Getpriority(syscall.PRIO_PROCESS, 0)
	if err != nil {
		return 0, err
	}
	if runtime.GOOS == "linux" {
		// The raw Linux syscall returns 20-nice (1..40) so that the result is
		// never negative; the BSDs, macOS included, return the nice itself.
		return 20 - raw, nil
	}
	return raw, nil
}

// managedDoltNiceBlocks reports whether this process must not recover or start
// the managed Dolt, and says why. detail is empty when it may.
func managedDoltNiceBlocks() (blocks bool, detail string) {
	if strings.TrimSpace(os.Getenv(managedDoltAllowNicedEnv)) == "1" {
		return false, ""
	}
	nice, err := managedDoltCallerNiceFn()
	if err != nil {
		return true, fmt.Sprintf("could not read the nice of this process (%v)", err)
	}
	if nice > 0 {
		return true, fmt.Sprintf("this process runs at nice %d", nice)
	}
	return false, ""
}

// managedDoltNiceRefusesRecovery is managedDoltNiceBlocks for the call sites
// that skip the recovery silently (the plain bd retry still runs).
func managedDoltNiceRefusesRecovery() bool {
	blocks, _ := managedDoltNiceBlocks()
	return blocks
}

// managedDoltNicedError is the error a refused recovery returns.
func managedDoltNicedError(detail string) error {
	return fmt.Errorf("%w: %s; a Dolt started here would inherit that priority and cannot be lowered back without root. "+
		"The controller tick and the launchd guards (nice 0) recover it; to override from a deliberate shell set %s=1",
		errManagedDoltNiced, detail, managedDoltAllowNicedEnv)
}

// managedDoltNicedNoticeInterval limits how often a repeated, expected refusal
// is written to stderr. A long-lived process refused on every tick (a niced
// supervisor) must say so, but not on every tick.
var managedDoltNicedNoticeInterval = 10 * time.Minute

var managedDoltNicedNoticeMu sync.Mutex
var managedDoltNicedNoticeLast time.Time

// noteManagedDoltNiced writes the refusal at most once per
// managedDoltNicedNoticeInterval in this process.
func noteManagedDoltNiced(stderr io.Writer, err error) {
	managedDoltNicedNoticeMu.Lock()
	defer managedDoltNicedNoticeMu.Unlock()
	now := time.Now()
	if !managedDoltNicedNoticeLast.IsZero() && now.Sub(managedDoltNicedNoticeLast) < managedDoltNicedNoticeInterval {
		return
	}
	managedDoltNicedNoticeLast = now
	fmt.Fprintf(stderr, "gc: %v\n", err) //nolint:errcheck // best-effort notice
}
