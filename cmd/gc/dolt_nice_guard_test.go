package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

// ga-j91tsls: a process that runs at nice > 0 must never stop or start the
// managed Dolt. Whatever Dolt it spawns is its child and inherits the nice, and
// a lowering back to 0 needs root (setpriority: Permission denied), so the
// server would stay slow for as long as it lives. 14/12 12:45: a `bd` call from
// a nice-15 agent session hit the reactive recovery, which stopped a 16 h Dolt
// and brought up three new ones, all nice 15, while the load was ~100.
//
// These tests use real nice, not a stub: each re-executes this test binary as
// a child that raises its own nice to 15 (permitted without root; it is how
// claude-lowprio.sh births every pool session) and drives the recovery doors
// from inside it. The assertions live in the child. The unit tests with a
// stubbed nice are in dolt_nice_guard_unit_test.go.

const (
	nicedChildEnv  = "GC_TEST_NICED_CHILD"
	nicedChildNice = 15
)

func inNicedChild() bool { return os.Getenv(nicedChildEnv) == "1" }

// runNicedChild re-runs the calling test (by name) in a child process.
func runNicedChild(t *testing.T, testName string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+testName+"$", "-test.count=1", "-test.timeout=120s")
	cmd.Env = append(os.Environ(), nicedChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed inside the nice-%d child: %v\n%s", testName, nicedChildNice, err, out)
	}
}

// becomeNiced lowers this (child) process to nice 15 and proves it through
// `ps`, which is independent of the code under test. Not niced => the test
// would pass for the wrong reason, so that is a failure, not a skip.
func becomeNiced(t *testing.T) {
	t.Helper()
	if err := syscall.Setpriority(syscall.PRIO_PROCESS, 0, nicedChildNice); err != nil {
		t.Fatalf("setpriority(%d): %v", nicedChildNice, err)
	}
	out, err := exec.Command("ps", "-o", "ni=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		t.Fatalf("ps -o ni=: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != strconv.Itoa(nicedChildNice) {
		t.Fatalf("child nice per ps = %q, want %d", got, nicedChildNice)
	}
}

// The funnel every provider recover goes through: the script must not run.
// A health probe from the same niced process still runs (read-only).
func TestNicedProcessDoesNotRunProviderRecover(t *testing.T) {
	if !inNicedChild() {
		runNicedChild(t, "TestNicedProcessDoesNotRunProviderRecover")
		return
	}
	becomeNiced(t)

	dir := t.TempDir()
	marker := filepath.Join(dir, "ops.log")
	script := filepath.Join(dir, "provider.sh")
	body := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$1\" >> %q\nexit 0\n", marker)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	err := runProviderOpWithEnv(script, os.Environ(), "recover")
	if got, readErr := os.ReadFile(marker); readErr == nil {
		t.Fatalf("provider recover ran from a nice-%d process (ops=%q): the Dolt it spawns inherits that nice", nicedChildNice, got)
	}
	if err == nil {
		t.Fatal("recover from a niced process returned nil: a refusal must be an error, never 'done'")
	}

	if err := runProviderOpWithEnv(script, os.Environ(), "health"); err != nil {
		t.Fatalf("health from a niced process: %v (only recover is refused)", err)
	}
	got, readErr := os.ReadFile(marker)
	if readErr != nil || strings.TrimSpace(string(got)) != "health" {
		t.Fatalf("provider ops = %q (read err %v), want exactly [health]", got, readErr)
	}
}

// Door 1: the reactive bd-failure retry. The caller is the agent session
// itself, so this is the path that produced the nice-15 Dolt on 14/12.
func TestNicedProcessBdRetryDoesNotRecoverButStillRetries(t *testing.T) {
	if !inNicedChild() {
		runNicedChild(t, "TestNicedProcessBdRetryDoesNotRecoverButStillRetries")
		return
	}
	becomeNiced(t)
	t.Setenv("GC_BEADS", "bd")

	origRunner := beadsExecCommandRunnerWithEnv
	origRecover := recoverManagedBDCommand
	t.Cleanup(func() {
		beadsExecCommandRunnerWithEnv = origRunner
		recoverManagedBDCommand = origRecover
	})
	var recoverCalls, runCalls int32
	recoverManagedBDCommand = func(string) error {
		atomic.AddInt32(&recoverCalls, 1)
		return nil
	}
	beadsExecCommandRunnerWithEnv = func(map[string]string) beads.CommandRunner {
		return func(string, string, ...string) ([]byte, error) {
			atomic.AddInt32(&runCalls, 1)
			return nil, fmt.Errorf("connection refused")
		}
	}

	cityPath, _ := holdTestCity(t)
	runner := bdCommandRunnerWithManagedRetry(cityPath, func(string) map[string]string {
		return map[string]string{"GC_DOLT_PORT": "3307"}
	})
	if _, err := runner(t.TempDir(), "bd", "list", "--json"); err == nil {
		t.Fatal("runner returned nil error although every bd attempt failed")
	}
	if got := atomic.LoadInt32(&recoverCalls); got != 0 {
		t.Fatalf("recoverManagedBDCommand called %d times from a nice-%d process, want 0", got, nicedChildNice)
	}
	if got := atomic.LoadInt32(&runCalls); got != 2 {
		t.Fatalf("bd ran %d times, want 2 (the plain retry still happens, it just does not recover)", got)
	}
}

// Door 2: the env-setup / controller-tick path (healthBeadsProvider). Run from
// a niced process it must leave the recover to a nice-0 actor, and must not
// spend the cooldown stamp a real recovery will need.
func TestNicedProcessHealthBeadsProviderDoesNotRecover(t *testing.T) {
	if !inNicedChild() {
		runNicedChild(t, "TestNicedProcessHealthBeadsProviderDoesNotRecover")
		return
	}
	becomeNiced(t)

	cityPath, _ := holdTestCity(t)
	writeMinimalCityToml(t, cityPath)
	opsFile := writeBreakerAwarePreflightFakes(t, cityPath, "unhealthy")
	cityKey := normalizePathForCompare(cityPath)
	t.Cleanup(func() { lastBeadsProviderRecover.Delete(cityKey) })

	if err := healthBeadsProvider(cityPath); err == nil {
		t.Fatal("healthBeadsProvider() = nil although the provider is unhealthy and the recover was refused")
	}
	ops, readErr := os.ReadFile(opsFile)
	if readErr != nil {
		t.Fatalf("read provider ops: %v", readErr)
	}
	if got := strings.Fields(strings.TrimSpace(string(ops))); len(got) != 1 || got[0] != "health" {
		t.Fatalf("provider ops = %v, want only [health] (recover must not run from a nice-%d process)", got, nicedChildNice)
	}
	if _, loaded := lastBeadsProviderRecover.Load(cityKey); loaded {
		t.Fatal("a refused recover stamped lastBeadsProviderRecover: the cooldown would block the nice-0 recovery")
	}
}
