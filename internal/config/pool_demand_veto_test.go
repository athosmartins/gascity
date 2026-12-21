package config

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// runPoolDemandVetoFilter runs the rendered jq stage over a reader payload.
func runPoolDemandVetoFilter(t *testing.T, input string, limit int) string {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available; the pool-demand veto is a jq stage")
	}
	cmd := exec.Command("sh", "-c", poolDemandLabelFilterJQ(limit))
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("run poolDemandLabelFilterJQ: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func requireVetoFilter(t *testing.T, input string, absent, present []string) {
	t.Helper()
	got := runPoolDemandVetoFilter(t, input, 0)
	for _, id := range absent {
		if strings.Contains(got, `"`+id+`"`) {
			t.Errorf("filter output = %s, must not contain parked id %s", got, id)
		}
	}
	for _, id := range present {
		if !strings.Contains(got, `"`+id+`"`) {
			t.Errorf("filter output = %s, missing id %s (over-matched)", got, id)
		}
	}
}

func requireExcludeLabelArgs(t *testing.T, labels ...string) {
	t.Helper()
	got := PoolDemandServeRulesForQuery().ShellArgs()
	for _, label := range labels {
		if want := `--exclude-label "` + label + `"`; !strings.Contains(got, want) {
			t.Errorf("ShellArgs() = %q, missing %q", got, want)
		}
	}
}

func TestPoolDemandLabelFilterJQExcludesTextVeto(t *testing.T) {
	requireVetoFilter(t,
		`[{"id":"engine","labels":["pilot:text-veto:engine-rebuild-text-pattern"]},{"id":"athos","labels":["area:infra","pilot:text-veto:athos-decide-phrase-text-pattern"]},{"id":"lookalike","labels":["story:text-veto-mentioned"]},{"id":"clean","labels":["area:infra"]}]`,
		[]string{"engine", "athos"}, []string{"lookalike", "clean"})
}

func TestPoolDemandLabelFilterJQExcludesNextActionParkUnlessBuildVerb(t *testing.T) {
	requireVetoFilter(t,
		`[{"id":"bare-mayor","labels":["next-action:mayor"]},{"id":"athos-oracle","labels":["next-action:athos+oracle"]},{"id":"athos-decide","labels":["next-action:athos-decide"]},{"id":"constroi","labels":["next-action:wa-crew-constroi"]},{"id":"reconstroi","labels":["next-action:wa-crew-reconstroi"]},{"id":"corrige-gate","labels":["next-action:wa-crew-corrige-gate"]},{"id":"corrige","labels":["next-action:wa-crew-corrige"]},{"id":"lookalike","labels":["story:next-action-mentioned"]}]`,
		[]string{"bare-mayor", "athos-oracle", "athos-decide"},
		[]string{"constroi", "reconstroi", "corrige-gate", "corrige", "lookalike"})
}

func TestPoolDemandLabelFilterJQExcludesParkLabels(t *testing.T) {
	requireVetoFilter(t,
		`[{"id":"blocked-hyphen","labels":["blocked-reason:decision/feasibility"]},{"id":"blocked","labels":["blocked:external-quota"]},{"id":"refused-reason","labels":["pilot:refused-reason:oracle-named-executor"]},{"id":"pool-refused","labels":["pool:refused:engine-rebuild-required"]},{"id":"gate-bare","labels":["gate:needs-human"]},{"id":"gate-suffixed","labels":["gate:needs-human:technical"]},{"id":"blocked-by","labels":["blocked-by:wa-10srb"]},{"id":"needs-fix","labels":["gate:needs-fix"]},{"id":"null-labels","labels":null}]`,
		[]string{"blocked-hyphen", "blocked", "refused-reason", "pool-refused", "gate-bare", "gate-suffixed"},
		[]string{"blocked-by", "needs-fix", "null-labels"})
}

// A hold stamp that cannot be read keeps the bead held: an unreadable expiry is
// not an expired one, and it must not fail the filter for every other row.
func TestPoolDemandVetoUnreadableHoldStampStaysHeld(t *testing.T) {
	requireVetoFilter(t,
		`[{"id":"garbled","labels":["pilot:held-until:soon"]},{"id":"clean","labels":[]}]`,
		[]string{"garbled"}, []string{"clean"})
}

func TestBdReadyPoolDemandExcludeLabelArgsIncludesEngineWindowAndParkLabels(t *testing.T) {
	requireExcludeLabelArgs(t, "needs:engine-window", "pilot:no-auto-dispatch", "story:blocked")
}

func TestBdReadyPoolDemandExcludeLabelArgsIncludesActiveGateReviewLabels(t *testing.T) {
	requireExcludeLabelArgs(t, "gate:queued", "gate:reviewing")
	if got := PoolDemandServeRulesForQuery().ShellArgs(); strings.Contains(got, "gate:needs-fix") {
		t.Errorf("ShellArgs() = %q, gate:needs-fix means a builder is needed again", got)
	}
}

func TestBdReadyPoolDemandExcludeLabelArgsIncludesStoryEpic(t *testing.T) {
	requireExcludeLabelArgs(t, "story:epic")
}

func TestBdReadyPoolDemandExcludeLabelArgsIncludesManualExecutionAndRefinoStageLabels(t *testing.T) {
	requireExcludeLabelArgs(t,
		"exec:manual", "needs-human-decision", "auto-refino:refining", "auto-refino:escalated",
		"refino:info-gap", "refino:policy-gap", "story:unrefined", "story:refinement-in-progress",
		"story:refino-review", "story:refino-escalado", "story:needs-device", "on-device", "phone-proxy")
}

func TestBdReadyPoolDemandExcludeLabelArgsIncludesDeliveryPartialScopeReview(t *testing.T) {
	requireExcludeLabelArgs(t, "delivery:partial", "scope:needs-review")
}

// routedOnlyBd answers the routed pool tier with payload and everything else
// with an empty array.
func routedOnlyBd(payload string) string {
	return `#!/bin/sh
case "$*" in
  *"--metadata-field gc.routed_to=hello-world/worker"*) printf '%s' '` + payload + `' ;;
  *) printf '[]' ;;
esac
`
}

func routedPoolWorkQueryOutput(t *testing.T, payload string) string {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available; the pool-demand veto is a jq stage")
	}
	agent := Agent{Name: "worker", Dir: "hello-world"}
	return strings.TrimSpace(runEffectiveWorkQuery(t, agent, map[string]string{"GC_SESSION_ORIGIN": "ephemeral"}, routedOnlyBd(payload)))
}

func TestEffectiveWorkQueryRoutedPoolExcludesEpicTitledBead(t *testing.T) {
	for _, title := range []string{"EPIC: migrar crew", "ÉPICO: migração v55", "épico cobertura"} {
		if got := routedPoolWorkQueryOutput(t, `[{"id":"mismatch","issue_type":"task","title":"`+title+`"}]`); got != "[]" {
			t.Errorf("EffectiveWorkQuery() served a task titled %q: %q", title, got)
		}
	}
}

func TestEffectiveWorkQueryRoutedPoolTitleFilterDoesNotOvermatch(t *testing.T) {
	got := routedPoolWorkQueryOutput(t, `[{"id":"safe-task","issue_type":"task","title":"Pool probe EPIC: exclusion checks type only"}]`)
	if !strings.Contains(got, "safe-task") {
		t.Fatalf("EffectiveWorkQuery() dropped a title that only mentions epic mid-sentence: %q", got)
	}
}

func TestEffectiveRoutedPoolQueryExcludesManualExecutionBead(t *testing.T) {
	got := routedPoolWorkQueryOutput(t, `[{"id":"manual","labels":["exec:manual"]},{"id":"free","labels":[]}]`)
	if strings.Contains(got, "manual") || !strings.Contains(got, "free") {
		t.Fatalf("EffectiveWorkQuery() = %q, want only the free bead", got)
	}
}

// The filter runs over the whole population and only then slices: a head of
// parked rows longer than the served window must not hide the work behind it.
func TestPoolDemandVetoFiltersBeforeSlicing(t *testing.T) {
	rows := make([]string, 0, 26)
	for i := range 25 {
		rows = append(rows, fmt.Sprintf(`{"id":"parked-%d","labels":["next-action:mayor"]}`, i))
	}
	rows = append(rows, `{"id":"behind","labels":[]}`)
	got := routedPoolWorkQueryOutput(t, "["+strings.Join(rows, ",")+"]")
	if !strings.Contains(got, "behind") {
		t.Fatalf("EffectiveWorkQuery() = %q, want the bead behind 25 parked rows", got)
	}
}

// A reader payload jq cannot filter must fail the query: neither unfiltered
// rows nor an empty "no work" answer.
func TestPoolDemandVetoFailureIsLoud(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available; the pool-demand veto is a jq stage")
	}
	cmd := exec.Command("sh", "-c", `r='not json'; `+poolDemandVetoShell("r", "r", 20)+`printf "[]"`)
	out, err := cmd.Output()
	if err == nil {
		t.Fatalf("shell succeeded with output %q, want a non-zero exit", out)
	}
	if len(out) != 0 {
		t.Errorf("output = %q, want none", out)
	}
}

func TestPoolDemandHeldCountNotTreatedAsVeto(t *testing.T) {
	future := time.Now().Add(time.Hour).Unix()
	past := time.Now().Add(-time.Hour).Unix()
	cases := []struct {
		name    string
		labels  string
		visible bool
	}{
		{"held-count only", `["pilot:held-count:ga-jazy9:3","story:approved"]`, true},
		{"bare held, no stamp", `["pilot:held"]`, false},
		{"held until the future", fmt.Sprintf(`["pilot:held","pilot:held-until:%d"]`, future), false},
		{"held until the past", fmt.Sprintf(`["pilot:held","pilot:held-until:%d"]`, past), true},
		{"latest stamp wins", fmt.Sprintf(`["pilot:held-until:%d","pilot:held-until:%d"]`, past, future), false},
		{"stamp without bare held", fmt.Sprintf(`["pilot:held-until:%d"]`, future), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := routedPoolWorkQueryOutput(t, `[{"id":"bead-1","labels":`+tc.labels+`}]`)
			if visible := got != "" && got != "[]"; visible != tc.visible {
				t.Errorf("EffectiveWorkQuery() = %q, want visible=%v", got, tc.visible)
			}
		})
	}
}

// The jq stage and the Go predicate are two renderings of one rule set. This
// runs both over one corpus and requires the same verdict row by row.
func TestPoolDemandVetoMirrorsWorkerProbe(t *testing.T) {
	future := time.Now().Add(time.Hour).Unix()
	past := time.Now().Add(-time.Hour).Unix()
	rules := PoolDemandServeRulesForQuery()
	labelSets := [][]string{
		nil,
		{"lane:small"},
		{"next-action:mayor"},
		{"next-action:x-constroi"},
		{"next-action:x-reconstroi"},
		{"next-action:x-corrige"},
		{"next-action:x-corrige-gate"},
		{"story:next-action-mentioned"},
		{"blocked-by:x"},
		{"gate:needs-fix"},
		{"pilot:held-count:x:1"},
		{"pilot:held"},
		{"pilot:held-until:nope"},
		{fmt.Sprintf("pilot:held-until:%d", future)},
		{fmt.Sprintf("pilot:held-until:%d", past)},
		{"pilot:held", fmt.Sprintf("pilot:held-until:%d", past)},
	}
	for _, label := range rules.ExcludeLabels {
		labelSets = append(labelSets, []string{label}, []string{label + "-x"})
	}
	for _, prefix := range poolDemandVetoLabelPrefixes {
		labelSets = append(labelSets, []string{prefix + "x"}, []string{"not-" + prefix})
	}
	titles := []string{"plain", "EPIC: a", "epic a", "ÉPICO: a", "épico a", "Epic-level", "bug: EPIC: a", "EPICENTER"}

	check := func(title string, labels []string) {
		quoted := make([]string, len(labels))
		for i, label := range labels {
			quoted[i] = fmt.Sprintf("%q", label)
		}
		row := fmt.Sprintf(`[{"id":"row","title":%q,"labels":[%s]}]`, title, strings.Join(quoted, ","))
		served := runPoolDemandVetoFilter(t, row, 0) != "[]"
		if counted := !rules.VetoesBead(title, labels, time.Now()); counted != served {
			t.Errorf("title=%q labels=%v: controller counts=%v, probe serves=%v", title, labels, counted, served)
		}
	}
	for _, labels := range labelSets {
		check("plain", labels)
	}
	for _, title := range titles {
		check(title, nil)
	}
}

func TestPoolDemandLegacyTiersFilterPoolRefused(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available; legacy tiers exercise a jq pipeline")
	}
	agent := Agent{Name: "worker", Dir: "hello-world"}
	for name, script := range map[string]string{
		"migration tier": `#!/bin/sh
case "$*" in
  *"--metadata-field gc.run_target=hello-world/worker"*) printf '[{"id":"legacy","metadata":{"gc.routed_to":""},"labels":["pool:refused:engine-rebuild-required"]}]' ;;
  *) printf '[]' ;;
esac
`,
		"ephemeral tier": `#!/bin/sh
case "$*" in
  *"ephemeral=true AND status=open"*) printf '[{"id":"eph","assignee":"","issue_type":"task","metadata":{"gc.routed_to":"hello-world/worker"},"labels":["pool:refused:engine-rebuild-required"]}]' ;;
  *) printf '[]' ;;
esac
`,
	} {
		t.Run(name, func(t *testing.T) {
			if got := strings.TrimSpace(runEffectiveWorkQuery(t, agent, nil, script)); got != "[]" {
				t.Errorf("EffectiveWorkQuery() = %q, want []", got)
			}
			if got := strings.TrimSpace(runShellWithFakeBd(t, agent.EffectivePoolDemandQuery(), nil, script)); got != "0" {
				t.Errorf("EffectivePoolDemandQuery() = %q, want 0", got)
			}
		})
	}
}
