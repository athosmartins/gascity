package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

// The rest of the suite must not depend on the nice of whoever runs it (the
// mini runs tests from nice-15 agent sessions). The nice-15 children of
// dolt_nice_guard_test.go keep the real reader.
func init() {
	if !inNicedChild() {
		managedDoltCallerNiceFn = func() (int, error) { return 0, nil }
	}
}

func stubCallerNice(t *testing.T, nice int, err error) {
	t.Helper()
	orig := managedDoltCallerNiceFn
	t.Cleanup(func() { managedDoltCallerNiceFn = orig })
	managedDoltCallerNiceFn = func() (int, error) { return nice, err }
}

func TestManagedDoltNiceBlocks(t *testing.T) {
	cases := []struct {
		name       string
		nice       int
		readErr    error
		override   string
		wantBlock  bool
		wantDetail string
	}{
		{name: "nice 0 may recover", nice: 0},
		{name: "negative nice may recover", nice: -5},
		{name: "nice 15 is refused", nice: 15, wantBlock: true, wantDetail: "nice 15"},
		{name: "nice 1 is refused", nice: 1, wantBlock: true, wantDetail: "nice 1"},
		{name: "unreadable is refused, and says so", readErr: errors.New("boom"), wantBlock: true, wantDetail: "could not read"},
		{name: "override 1 lets nice 15 through", nice: 15, override: "1"},
		{name: "override 1 with spaces", nice: 15, override: " 1 "},
		{name: "override beats an unreadable nice", readErr: errors.New("boom"), override: "1"},
		{name: "override true is not 1", nice: 15, override: "true", wantBlock: true, wantDetail: "nice 15"},
		{name: "override 0 is not 1", nice: 15, override: "0", wantBlock: true, wantDetail: "nice 15"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(managedDoltAllowNicedEnv, tc.override)
			stubCallerNice(t, tc.nice, tc.readErr)
			blocks, detail := managedDoltNiceBlocks()
			if blocks != tc.wantBlock {
				t.Fatalf("managedDoltNiceBlocks() blocks = %v (detail %q), want %v", blocks, detail, tc.wantBlock)
			}
			if tc.wantBlock && !strings.Contains(detail, tc.wantDetail) {
				t.Fatalf("detail = %q, want it to contain %q", detail, tc.wantDetail)
			}
			if !tc.wantBlock && detail != "" {
				t.Fatalf("detail = %q for an allowed process, want empty", detail)
			}
		})
	}
}

func TestManagedDoltNicedErrorNamesTheWayOut(t *testing.T) {
	err := managedDoltNicedError("this process runs at nice 15")
	if !errors.Is(err, errManagedDoltNiced) {
		t.Fatalf("error %v does not wrap errManagedDoltNiced", err)
	}
	for _, want := range []string{"nice 15", managedDoltAllowNicedEnv, "nice 0"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
}

// getpriority(2) is read through syscall.Getpriority, whose Linux flavour is
// biased (20-nice). Cross-check against ps, which is what the detectors use.
func TestReadOwnNiceMatchesPS(t *testing.T) {
	got, err := readOwnNice()
	if err != nil {
		t.Fatalf("readOwnNice(): %v", err)
	}
	out, err := exec.Command("ps", "-o", "ni=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		t.Skipf("ps -o ni=: %v", err)
	}
	want, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Skipf("ps printed %q: %v", out, err)
	}
	if got != want {
		t.Fatalf("readOwnNice() = %d, ps says %d", got, want)
	}
}

func nicedProviderScript(t *testing.T) (script, opsFile string) {
	t.Helper()
	dir := t.TempDir()
	opsFile = filepath.Join(dir, "ops.log")
	script = filepath.Join(dir, "provider.sh")
	body := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$1\" >> %q\nexit 0\n", opsFile)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, opsFile
}

func readOps(t *testing.T, opsFile string) []string {
	t.Helper()
	raw, err := os.ReadFile(opsFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read provider ops: %v", err)
	}
	return strings.Fields(string(raw))
}

// Only recover is gated: start/stop/health keep their meaning (they have their
// own doors, and a read-only health probe must work from every session).
func TestRunProviderOpGatesOnlyRecover(t *testing.T) {
	t.Setenv(managedDoltAllowNicedEnv, "")
	script, opsFile := nicedProviderScript(t)

	stubCallerNice(t, 15, nil)
	err := runProviderOpWithEnv(script, os.Environ(), "recover")
	if !errors.Is(err, errManagedDoltNiced) {
		t.Fatalf("recover at nice 15: err = %v, want errManagedDoltNiced", err)
	}
	for _, op := range []string{"health", "start", "stop"} {
		if err := runProviderOpWithEnv(script, os.Environ(), op); err != nil {
			t.Fatalf("%s at nice 15: %v (only recover is gated)", op, err)
		}
	}
	if got := readOps(t, opsFile); strings.Join(got, ",") != "health,start,stop" {
		t.Fatalf("provider ops at nice 15 = %v, want [health start stop]", got)
	}

	stubCallerNice(t, 0, nil)
	if err := runProviderOpWithEnv(script, os.Environ(), "recover"); err != nil {
		t.Fatalf("recover at nice 0: %v", err)
	}
	t.Setenv(managedDoltAllowNicedEnv, "1")
	stubCallerNice(t, 15, nil)
	if err := runProviderOpWithEnv(script, os.Environ(), "recover"); err != nil {
		t.Fatalf("recover at nice 15 with %s=1: %v", managedDoltAllowNicedEnv, err)
	}
	if got := readOps(t, opsFile); strings.Join(got, ",") != "health,start,stop,recover,recover" {
		t.Fatalf("provider ops = %v, want the two permitted recovers at the end", got)
	}
}

func TestHealthBeadsProviderRefusesRecoverWhenNiced(t *testing.T) {
	t.Setenv(managedDoltAllowNicedEnv, "")
	cityPath, _ := holdTestCity(t)
	writeMinimalCityToml(t, cityPath)
	opsFile := writeBreakerAwarePreflightFakes(t, cityPath, "unhealthy")
	cityKey := normalizePathForCompare(cityPath)
	t.Cleanup(func() { lastBeadsProviderRecover.Delete(cityKey) })

	stubCallerNice(t, 15, nil)
	err := healthBeadsProvider(cityPath)
	if !errors.Is(err, errManagedDoltNiced) {
		t.Fatalf("healthBeadsProvider() error = %v, want errManagedDoltNiced", err)
	}
	if !strings.Contains(err.Error(), "unhealthy") {
		t.Fatalf("error %q hides the underlying health failure", err)
	}
	if got := readOps(t, opsFile); strings.Join(got, ",") != "health" {
		t.Fatalf("provider ops = %v, want only [health]", got)
	}
	if _, loaded := lastBeadsProviderRecover.Load(cityKey); loaded {
		t.Fatal("a refused recover stamped lastBeadsProviderRecover: the cooldown would block the nice-0 recovery")
	}

	// The nice-0 actor that comes next recovers at once.
	stubCallerNice(t, 0, nil)
	_ = healthBeadsProvider(cityPath)
	got := readOps(t, opsFile)
	if _, r := countOps(got, "health", "recover"); r != 1 {
		t.Fatalf("provider ops = %v, want exactly one recover at nice 0", got)
	}
}

// The refused attempt must not spend the cooldown stamp of
// recoverManagedBDCommandAllowed: the nice-0 recovery that follows would be
// denied for 30 s, in the middle of the outage.
func TestBdRetryNicedRefusalSpendsNoCooldown(t *testing.T) {
	t.Setenv("GC_BEADS", "bd")
	t.Setenv(managedDoltAllowNicedEnv, "")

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

	stubCallerNice(t, 15, nil)
	_, _ = runner(t.TempDir(), "bd", "list", "--json")
	if got := atomic.LoadInt32(&recoverCalls); got != 0 {
		t.Fatalf("recover called %d times at nice 15, want 0", got)
	}
	if got := atomic.LoadInt32(&runCalls); got != 2 {
		t.Fatalf("bd ran %d times at nice 15, want 2 (the plain retry still happens)", got)
	}

	stubCallerNice(t, 0, nil)
	_, _ = runner(t.TempDir(), "bd", "list", "--json")
	if got := atomic.LoadInt32(&recoverCalls); got != 1 {
		t.Fatalf("recover called %d times at nice 0 right after the refusal, want 1 (the refusal must not spend the cooldown)", got)
	}
}
