package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ga-ica007: the rendered 1a / 1b / 1c texts delegate to the city's probe scripts
// (packs/town-deltas/assets/scripts/pool-probe-assigned.sh <1a|1b> and pool-probe.sh
// <target>) when they are readable, so "could not read" (`[]` + stderr + exit 3) is
// never flattened into "no work" (`[]`, exit 0, silence) by the engine's
// `2>/dev/null |` stages. The scripts live in the city repo and have their own
// selftests; here STAND-INS with the same contract (argv in, stdout/stderr/rc out)
// pin the engine's plumbing: that the right script is called with the right
// argument, that stdout / stderr / exit status pass through, that a tier that could
// not be read is not forgotten by the tiers after it, and that with no script the
// old text runs unchanged (the fake bd is called).
//
// Each case reports through files in the fake city, never through the exit status
// alone, so a query that exits 3 for the wrong reason cannot pass.

type cityProbeFixture struct {
	t       *testing.T
	root    string // GC_CITY_PATH
	bin     string // dir with the fake bd, first on PATH
	callLog string // one line per stub / bd call
}

// newCityProbeFixture builds a fake city. assigned / pool are the stub bodies for
// pool-probe-assigned.sh and pool-probe.sh ("" = do not create that script). A stub
// logs "<name> <argv>" and then runs its body, where $STEP_RC_1A, $STEP_OUT_1B ...
// come from the test's env so one body serves every case.
func newCityProbeFixture(t *testing.T, assigned, pool string) *cityProbeFixture {
	t.Helper()
	tmp := t.TempDir()
	f := &cityProbeFixture{t: t, root: filepath.Join(tmp, "city"), bin: filepath.Join(tmp, "bin"), callLog: filepath.Join(tmp, "calls.log")}
	scripts := filepath.Join(f.root, "packs", "town-deltas", "assets", "scripts")
	for _, d := range []string{scripts, f.bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, body string) {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The fake bd must never be called when a script answers: it records the call
	// and prints an empty list.
	write(filepath.Join(f.bin, "bd"), "#!/bin/sh\necho \"bd $*\" >> \"$CALL_LOG\"\nprintf '[]'\n")
	if assigned != "" {
		write(filepath.Join(scripts, "pool-probe-assigned.sh"), assigned)
	}
	if pool != "" {
		write(filepath.Join(scripts, "pool-probe.sh"), pool)
	}
	return f
}

// Stub bodies. `$1` is the step (1a|1b) or the target; the answer for that call comes from
// OUT_<key> / RC_<key> / ERR_<key> in the environment (key = 1A, 1B, POOL).
const (
	stubAssigned = `#!/bin/sh
k=$(printf '%s' "$1" | tr a-z A-Z)
echo "assigned $*" >> "$CALL_LOG"
eval "out=\${OUT_$k:-[]}; rc=\${RC_$k:-0}; err=\${ERR_$k:-}"
[ -n "$err" ] && echo "$err" >&2
printf '%s' "$out"
exit "$rc"
`
	stubPool = `#!/bin/sh
echo "pool $*" >> "$CALL_LOG"
[ -n "$ERR_POOL" ] && echo "$ERR_POOL" >&2
printf '%s' "${OUT_POOL:-[]}"
exit "${RC_POOL:-0}"
`
)

type cityProbeRun struct {
	stdout, stderr string
	rc             int
	calls          []string
}

func (f *cityProbeFixture) run(query string, env map[string]string) cityProbeRun {
	f.t.Helper()
	cmd := exec.Command("sh", "-c", query)
	cmd.Env = []string{"PATH=" + f.bin + ":" + os.Getenv("PATH"), "CALL_LOG=" + f.callLog}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var so, se strings.Builder
	cmd.Stdout, cmd.Stderr = &so, &se
	rc := 0
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			f.t.Fatalf("run query: %v", err)
		}
		rc = ee.ExitCode()
	}
	var calls []string
	if b, err := os.ReadFile(f.callLog); err == nil {
		calls = strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(calls) == 1 && calls[0] == "" {
			calls = nil
		}
	}
	return cityProbeRun{stdout: so.String(), stderr: se.String(), rc: rc, calls: calls}
}

func (r cityProbeRun) callsJoined() string { return strings.Join(r.calls, "|") }

func standardAgent() *Agent { return &Agent{Name: "dog", Dir: ""} }

const sessionEnv = "GC_SESSION_NAME"

func TestCityProbeDelegation_AssignedQueriesCallTheScriptAndPassItsAnswerThrough(t *testing.T) {
	cases := []struct {
		name  string
		query func(a *Agent) string
		step  string
		key   string
	}{
		{"1a", func(a *Agent) string { return a.EffectiveAssignedInProgressQuery() }, "1a", "1A"},
		{"1b", func(a *Agent) string { return a.EffectiveAssignedReadyQuery() }, "1b", "1B"},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/could-not-read-is-not-no-work", func(t *testing.T) {
			f := newCityProbeFixture(t, stubAssigned, stubPool)
			got := f.run(tc.query(standardAgent()), map[string]string{
				"GC_CITY_PATH": f.root, sessionEnv: "dog-1",
				"RC_" + tc.key: "3", "ERR_" + tc.key: "pool-probe-assigned: could not read: ephemeral@dog-1",
			})
			if got.rc != 3 {
				t.Fatalf("exit = %d, want 3 (the script's 'could not read'); stdout=%q stderr=%q", got.rc, got.stdout, got.stderr)
			}
			if !strings.Contains(got.stderr, "could not read: ephemeral@dog-1") {
				t.Errorf("the script's stderr line did not reach the caller: %q", got.stderr)
			}
			if got.stdout != "[]" {
				t.Errorf("stdout = %q, want []", got.stdout)
			}
			if want := "assigned " + tc.step; got.callsJoined() != want {
				t.Errorf("calls = %q, want exactly %q (and the fake bd must not run)", got.callsJoined(), want)
			}
		})
		t.Run(tc.name+"/a-bead-passes-through", func(t *testing.T) {
			f := newCityProbeFixture(t, stubAssigned, stubPool)
			got := f.run(tc.query(standardAgent()), map[string]string{
				"GC_CITY_PATH": f.root, sessionEnv: "dog-1", "OUT_" + tc.key: `[{"id":"ga-1"}]`,
			})
			if got.rc != 0 || got.stdout != `[{"id":"ga-1"}]` {
				t.Errorf("rc=%d stdout=%q, want 0 and the bead", got.rc, got.stdout)
			}
		})
		t.Run(tc.name+"/falls-back-to-the-old-text-without-the-script", func(t *testing.T) {
			f := newCityProbeFixture(t, "", "")
			got := f.run(tc.query(standardAgent()), map[string]string{"GC_CITY_PATH": f.root, sessionEnv: "dog-1"})
			if got.rc != 0 || got.stdout != "[]" {
				t.Errorf("rc=%d stdout=%q, want the old text's [] / 0", got.rc, got.stdout)
			}
			if len(got.calls) == 0 || !strings.HasPrefix(got.calls[0], "bd ") {
				t.Errorf("calls = %q, want the fake bd to run (the old text)", got.callsJoined())
			}
		})
		t.Run(tc.name+"/no-city-env-falls-back", func(t *testing.T) {
			f := newCityProbeFixture(t, stubAssigned, stubPool)
			got := f.run(tc.query(standardAgent()), map[string]string{sessionEnv: "dog-1"})
			for _, c := range got.calls {
				if strings.HasPrefix(c, "assigned ") || strings.HasPrefix(c, "pool ") {
					t.Fatalf("a script ran with neither GC_CITY_PATH nor GC_CITY set: %q", got.callsJoined())
				}
			}
		})
		t.Run(tc.name+"/GC_CITY-is-the-second-choice", func(t *testing.T) {
			f := newCityProbeFixture(t, stubAssigned, stubPool)
			got := f.run(tc.query(standardAgent()), map[string]string{"GC_CITY": f.root, sessionEnv: "dog-1"})
			if want := "assigned " + tc.step; got.callsJoined() != want {
				t.Errorf("calls = %q, want %q", got.callsJoined(), want)
			}
		})
	}
}

func TestCityProbeDelegation_PoolQueryCallsPoolProbeWithTheTarget(t *testing.T) {
	f := newCityProbeFixture(t, stubAssigned, stubPool)
	a := standardAgent()
	got := f.run(a.EffectiveRoutedPoolQuery(), map[string]string{
		"GC_CITY_PATH": f.root, "RC_POOL": "3", "ERR_POOL": "pool-probe: tier(s) 1 unreadable",
	})
	if got.rc != 3 || got.stdout != "[]" || !strings.Contains(got.stderr, "tier(s) 1 unreadable") {
		t.Fatalf("rc=%d stdout=%q stderr=%q, want 3 / [] / the script's line", got.rc, got.stdout, got.stderr)
	}
	if want := "pool " + a.poolDemandTarget(); got.callsJoined() != want {
		t.Errorf("calls = %q, want %q", got.callsJoined(), want)
	}
}

// The full work query runs 1a, 1b, 1c in that order, the first bead wins, and a tier
// that could not be read is remembered: with nothing found anywhere the query ends in
// the script's non-zero status (stdout []), never in the 0 the old text gave.
func TestCityProbeDelegation_FullQueryKeepsAnUnreadableTierInMind(t *testing.T) {
	a := standardAgent()
	target := a.poolDemandTarget()
	base := func(f *cityProbeFixture) map[string]string {
		return map[string]string{"GC_CITY_PATH": f.root, sessionEnv: "dog-1"}
	}
	type tc struct {
		name       string
		env        map[string]string
		wantRC     int
		wantStdout string
		wantCalls  string
	}
	cases := []tc{
		{"all-empty", map[string]string{}, 0, "[]", "assigned 1a|assigned 1b|pool " + target},
		{"1a-found-stops-there", map[string]string{"OUT_1A": `[{"id":"a"}]`}, 0, `[{"id":"a"}]`, "assigned 1a"},
		{"1b-found-after-1a-empty", map[string]string{"OUT_1B": `[{"id":"b"}]`}, 0, `[{"id":"b"}]`, "assigned 1a|assigned 1b"},
		{"1c-found", map[string]string{"OUT_POOL": `[{"id":"c"}]`}, 0, `[{"id":"c"}]`, "assigned 1a|assigned 1b|pool " + target},
		{"1a-unreadable-nothing-else-found", map[string]string{"RC_1A": "3", "ERR_1A": "1a unreadable"}, 3, "[]", "assigned 1a|assigned 1b|pool " + target},
		{"1b-unreadable-nothing-else-found", map[string]string{"RC_1B": "3", "ERR_1B": "1b unreadable"}, 3, "[]", "assigned 1a|assigned 1b|pool " + target},
		{"1c-unreadable", map[string]string{"RC_POOL": "3", "ERR_POOL": "1c unreadable"}, 3, "[]", "assigned 1a|assigned 1b|pool " + target},
		{"1a-unreadable-but-1c-finds", map[string]string{"RC_1A": "3", "OUT_POOL": `[{"id":"c"}]`}, 0, `[{"id":"c"}]`, "assigned 1a|assigned 1b|pool " + target},
		{"no-identity-skips-1a-1b-like-the-text", map[string]string{sessionEnv: ""}, 0, "[]", "pool " + target},
		{"non-ephemeral-origin-stops-before-1c-but-keeps-the-error", map[string]string{"GC_SESSION_ORIGIN": "named", "RC_1A": "3"}, 3, "", "assigned 1a|assigned 1b"},
		{"non-ephemeral-origin-clean-is-silent-0", map[string]string{"GC_SESSION_ORIGIN": "named"}, 0, "", "assigned 1a|assigned 1b"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newCityProbeFixture(t, stubAssigned, stubPool)
			env := base(f)
			for k, v := range c.env {
				env[k] = v
			}
			got := f.run(a.EffectiveWorkQuery(), env)
			if got.rc != c.wantRC || got.stdout != c.wantStdout || got.callsJoined() != c.wantCalls {
				t.Errorf("rc=%d stdout=%q calls=%q; want rc=%d stdout=%q calls=%q (stderr=%q)",
					got.rc, got.stdout, got.callsJoined(), c.wantRC, c.wantStdout, c.wantCalls, got.stderr)
			}
			if strings.Contains(got.callsJoined(), "bd ") {
				t.Errorf("the fake bd ran although the scripts answered: %q", got.callsJoined())
			}
		})
	}
}

// Where the city scripts know less than the engine's text, the text answers.
func TestCityProbeDelegation_FullQueryFallsBackWhereTheScriptsDoNotKnow(t *testing.T) {
	a := standardAgent()
	target := a.poolDemandTarget()
	anchor := `[{"id":"ga-wf","metadata":{"gc.kind":"workflow","gc.formula_contract":"graph.v2"}}]`
	cases := []struct {
		name, scriptsCalled string
		env                 map[string]string
	}{
		{"graph-anchor-at-1a", "assigned 1a", map[string]string{"OUT_1A": anchor}},
		{"named-session-asking-for-itself", "assigned 1a|assigned 1b", map[string]string{"GC_SESSION_ORIGIN": "named", "GC_ALIAS": target}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newCityProbeFixture(t, stubAssigned, stubPool)
			env := map[string]string{"GC_CITY_PATH": f.root, sessionEnv: "dog-1"}
			for k, v := range c.env {
				env[k] = v
			}
			got := f.run(a.EffectiveWorkQuery(), env)
			var scripts []string
			bdRan := false
			for _, call := range got.calls {
				if strings.HasPrefix(call, "bd ") {
					bdRan = true
				} else {
					scripts = append(scripts, call)
				}
			}
			if got.rc != 0 || strings.Join(scripts, "|") != c.scriptsCalled || !bdRan {
				t.Errorf("rc=%d calls=%q stderr=%q; want rc 0, scripts %q, then the engine's bd reads", got.rc, got.callsJoined(), got.stderr, c.scriptsCalled)
			}
			if strings.Contains(got.stdout, "ga-wf") {
				t.Errorf("stdout = %q: the script's anchor was served instead of the engine's text", got.stdout)
			}
		})
	}
	t.Run("routed-pool-query-named-self-target", func(t *testing.T) {
		f := newCityProbeFixture(t, stubAssigned, stubPool)
		got := f.run(a.EffectiveRoutedPoolQuery(), map[string]string{"GC_CITY_PATH": f.root, "GC_SESSION_ORIGIN": "named", "GC_ALIAS": target})
		if got.rc != 0 || len(got.calls) == 0 || !strings.HasPrefix(got.calls[0], "bd ") {
			t.Errorf("rc=%d calls=%q, want the engine's bd reads", got.rc, got.callsJoined())
		}
	})
}

func TestCityProbeDelegation_FullQueryNeedsBothScripts(t *testing.T) {
	// Only one of the two present: the whole query is the old text, never a half-delegated mix.
	for _, only := range []string{"assigned", "pool"} {
		a, p := stubAssigned, stubPool
		if only == "assigned" {
			p = ""
		} else {
			a = ""
		}
		f := newCityProbeFixture(t, a, p)
		got := f.run(standardAgent().EffectiveWorkQuery(), map[string]string{"GC_CITY_PATH": f.root, sessionEnv: "dog-1"})
		for _, c := range got.calls {
			if strings.HasPrefix(c, "assigned ") || strings.HasPrefix(c, "pool ") {
				t.Errorf("only %s present, but a script ran: %q", only, got.callsJoined())
			}
		}
		if len(got.calls) == 0 {
			t.Errorf("only %s present: the old text should have run the fake bd", only)
		}
	}
}

// Cases that must keep the old text on purpose (see city_probe_delegation.go): the
// legacy control-dispatcher branch (two targets), bd 1.0.5 and federated ready.
func TestCityProbeDelegation_DoesNotDelegateWhereTheScriptsDoNotFit(t *testing.T) {
	control := &Agent{Name: ControlDispatcherAgentName}
	queries := map[string]string{
		"control-dispatcher/work":        control.EffectiveWorkQueryFor(QueryTopology{}),
		"control-dispatcher/in-progress": control.EffectiveAssignedInProgressQueryFor(QueryTopology{}),
		"control-dispatcher/ready":       control.EffectiveAssignedReadyQueryFor(QueryTopology{}),
		"control-dispatcher/pool":        control.EffectiveRoutedPoolQueryFor(QueryTopology{}),
	}
	for name, q := range queries {
		if strings.Contains(q, "pool-probe") {
			t.Errorf("%s: delegates to a city script; the legacy control branch must keep the old text", name)
		}
	}
}

var bd105Topology = QueryTopology{Beads: BeadsConfig{BDCompatibility: BeadsBDCompatibility105}}

func TestCityProbeDelegation_FederatedCityKeepsTheOldText(t *testing.T) {
	a, topo := standardAgent(), QueryTopology{FederatedReady: true}
	for name, q := range map[string]string{
		"work": a.EffectiveWorkQueryFor(topo), "in-progress": a.EffectiveAssignedInProgressQueryFor(topo),
		"ready": a.EffectiveAssignedReadyQueryFor(topo), "pool": a.EffectiveRoutedPoolQueryFor(topo),
	} {
		if strings.Contains(q, "pool-probe") {
			t.Errorf("%s: a federated city must not delegate to single-store scripts", name)
		}
	}
}

func TestCityProbeDelegation_Bd105SemanticsKeepTheOldText(t *testing.T) {
	a := standardAgent()
	for name, q := range map[string]string{
		"work":        a.EffectiveWorkQueryFor(bd105Topology),
		"in-progress": a.EffectiveAssignedInProgressQueryFor(bd105Topology),
		"ready":       a.EffectiveAssignedReadyQueryFor(bd105Topology),
		"pool":        a.EffectiveRoutedPoolQueryFor(bd105Topology),
	} {
		if strings.Contains(q, "pool-probe") {
			t.Errorf("%s: delegates to a city script under includeEphemeralReady; the scripts carry the ephemeral tier it drops", name)
		}
	}
	for name, q := range map[string]string{
		"work":        a.EffectiveWorkQuery(),
		"in-progress": a.EffectiveAssignedInProgressQueryFor(QueryTopology{}),
		"ready":       a.EffectiveAssignedReadyQueryFor(QueryTopology{}),
		"pool":        a.EffectiveRoutedPoolQueryFor(QueryTopology{}),
	} {
		if !strings.Contains(q, "pool-probe") {
			t.Errorf("%s: default semantics should delegate", name)
		}
	}
}

// The scripts are the dog pool's probes (their own filters, selftested against the dog's
// texts only), so every other agent keeps the old text: a crew, a reviewer, a polecat, the
// wa/ps workers, dog-remote, and a "dog" that lives inside a rig.
func TestCityProbeDelegation_OnlyTheDogDelegates(t *testing.T) {
	others := []*Agent{
		{Name: "wa-worker"}, {Name: "ps-worker"}, {Name: "claude"}, {Name: "gate-reviewer"},
		{Name: "dog-remote"}, {Name: "mayor"}, {Name: "polecat", Dir: "rig"}, {Name: "refinery", Dir: "rig"},
		{Name: "dog", Dir: "rig"}, {Name: "polecat-1", PoolName: "rig/dog", Dir: "rig"}, {Name: "x-1", PoolName: "hotdog"},
	}
	for _, a := range others {
		for name, q := range map[string]string{
			"work":        a.EffectiveWorkQuery(),
			"in-progress": a.EffectiveAssignedInProgressQueryFor(QueryTopology{}),
			"ready":       a.EffectiveAssignedReadyQueryFor(QueryTopology{}),
			"pool":        a.EffectiveRoutedPoolQueryFor(QueryTopology{}),
		} {
			if strings.Contains(q, "pool-probe") || strings.Contains(q, "ga_root=") {
				t.Errorf("%s/%s: delegates to the dog's city script; only the city-scope dog may", a.QualifiedName(), name)
			}
		}
	}
	for _, inst := range []*Agent{{Name: "dog-3", PoolName: "gastown.dog", BindingName: "gastown"}, {Name: "dog-2", PoolName: "dog"}} {
		if q := inst.EffectiveWorkQuery(); !strings.Contains(q, "pool-probe") {
			t.Errorf("%s: a pool instance of the dog should delegate", inst.Name)
		}
	}
	dog := standardAgent()
	for name, q := range map[string]string{
		"work":        dog.EffectiveWorkQueryFor(QueryTopology{}),
		"in-progress": dog.EffectiveAssignedInProgressQueryFor(QueryTopology{}),
		"ready":       dog.EffectiveAssignedReadyQueryFor(QueryTopology{}),
		"pool":        dog.EffectiveRoutedPoolQueryFor(QueryTopology{}),
	} {
		if !strings.Contains(q, "pool-probe") {
			t.Errorf("dog/%s: should delegate", name)
		}
	}
}

func TestCityProbeDelegation_CustomWorkQueryIsReturnedUnchanged(t *testing.T) {
	a := &Agent{Name: "x", WorkQuery: "echo custom"}
	for name, q := range map[string]string{
		"work": a.EffectiveWorkQuery(), "in-progress": a.EffectiveAssignedInProgressQuery(),
		"ready": a.EffectiveAssignedReadyQuery(), "pool": a.EffectiveRoutedPoolQuery(),
	} {
		if q != "echo custom" {
			t.Errorf("%s = %q, want the custom query untouched", name, q)
		}
	}
}
