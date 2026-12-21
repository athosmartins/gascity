package config

import (
	"fmt"
	"strings"
	"testing"
)

// TestEffectiveAssignedReadyQuerySurfacesParkedOwnBead (ga-hiz5d): a park
// label or EPIC title means "no new claimant", so it must not hide a bead from
// the session it is already assigned to. Guards against reusing the pool-demand
// filter on this tier.
func TestEffectiveAssignedReadyQuerySurfacesParkedOwnBead(t *testing.T) {
	a := Agent{Name: "worker", Dir: "hello-world"}
	got := a.EffectiveAssignedReadyQuery()

	cases := []struct {
		name   string
		labels string
	}{
		{"blocked-reason (Sua vez park marker)", `["blocked-reason:decision"]`},
		{"blocked (generic external block)", `["blocked:external-quota-motherduck"]`},
		{"gate:needs-human", `["gate:needs-human"]`},
		{"pilot:text-veto", `["pilot:text-veto:athos-decide-phrase-text-pattern"]`},
		{"pilot:refused-reason (distinct from pool:refused)", `["pilot:refused-reason:oracle-named-executor"]`},
		{"EPIC-titled own wisp", `[]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			title := "own-parked-bead"
			if tc.name == "EPIC-titled own wisp" {
				title = "EPIC: own-parked-bead"
			}
			bdScript := fmt.Sprintf(`#!/bin/sh
set -eu
case "$*" in
  "ready --assignee=worker-bead --json "*) printf '[{"id":"own-parked-bead","title":"%s","labels":%s}]' ;;
  *) printf '[]' ;;
esac
`, title, tc.labels)
			out := runShellWithFakeBd(t, got, map[string]string{
				"GC_SESSION_ID": "worker-bead",
			}, bdScript)
			if !strings.Contains(out, `"own-parked-bead"`) {
				t.Fatalf("EffectiveAssignedReadyQuery() output = %q, want the session's own ready bead surfaced despite %s (ga-hiz5d: a park/veto label or EPIC-title heuristic must never hide MY OWN already-claimed work)", out, tc.name)
			}
		})
	}
}

// TestEffectiveAssignedInProgressQuerySurfacesParkedOwnBead (ga-hiz5d) is the
// in_progress mirror of the test above: a session that stops seeing its own
// parked bead goes on to claim a second one.
func TestEffectiveAssignedInProgressQuerySurfacesParkedOwnBead(t *testing.T) {
	a := Agent{Name: "worker", Dir: "hello-world"}
	got := a.EffectiveAssignedInProgressQuery()

	cases := []struct {
		name   string
		labels string
	}{
		{"blocked-reason (Sua vez park marker)", `["blocked-reason:decision"]`},
		{"blocked (generic external block)", `["blocked:external-quota-motherduck"]`},
		{"gate:needs-human", `["gate:needs-human"]`},
		{"pilot:text-veto", `["pilot:text-veto:athos-decide-phrase-text-pattern"]`},
		{"pilot:refused-reason (distinct from pool:refused)", `["pilot:refused-reason:oracle-named-executor"]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bdScript := fmt.Sprintf(`#!/bin/sh
set -eu
case "$*" in
  "list --status in_progress --assignee=worker-bead --json "*) printf '[{"id":"own-parked-bead","labels":%s}]' ;;
  "query --json ephemeral=true AND status=in_progress --limit=0") printf '[]' ;;
  *) printf '[]' ;;
esac
`, tc.labels)
			out := runShellWithFakeBd(t, got, map[string]string{
				"GC_SESSION_ID": "worker-bead",
			}, bdScript)
			if !strings.Contains(out, `"own-parked-bead"`) {
				t.Fatalf("EffectiveAssignedInProgressQuery() output = %q, want the session's own in-progress bead surfaced despite %s (ga-hiz5d: a park/veto label must never hide MY OWN already-claimed work)", out, tc.name)
			}
		})
	}
}

// TestEffectiveAssignedInProgressQuerySkipsNoAutoDispatchBead (ga-ljoz23): a
// reserved bead on a reusable pool alias must not be resumed by each new session
// that takes the alias (ga-vjlwso: 8 sessions in about 4.5h).
func TestEffectiveAssignedInProgressQuerySkipsNoAutoDispatchBead(t *testing.T) {
	a := Agent{Name: "worker", Dir: "hello-world"}
	got := a.EffectiveAssignedInProgressQuery()

	out := runShellWithFakeBd(t, got, map[string]string{
		"GC_SESSION_ID": "worker-bead",
	}, `#!/bin/sh
set -eu
case "$*" in
  "list --status in_progress --assignee=worker-bead --json "*) printf '[{"id":"ga-vjlwso","labels":["pilot:no-auto-dispatch"]}]' ;;
  "query --json ephemeral=true AND status=in_progress --limit=0") printf '[]' ;;
  *) printf '[]' ;;
esac
`)
	if strings.TrimSpace(out) != `[]` {
		t.Fatalf("EffectiveAssignedInProgressQuery() output = %q, want [] (pilot:no-auto-dispatch bead must not be re-offered as resumable work — ga-vjlwso babysitting churn)", out)
	}
}

// TestEffectiveAssignedReadyQuerySkipsNoAutoDispatchBead (ga-ljoz23) is the
// assigned-ready mirror of the test above.
func TestEffectiveAssignedReadyQuerySkipsNoAutoDispatchBead(t *testing.T) {
	a := Agent{Name: "worker", Dir: "hello-world"}
	got := a.EffectiveAssignedReadyQuery()

	out := runShellWithFakeBd(t, got, map[string]string{
		"GC_SESSION_ID": "worker-bead",
	}, `#!/bin/sh
set -eu
case "$*" in
  "ready --assignee=worker-bead --json "*) printf '[{"id":"ga-vjlwso","labels":["pilot:no-auto-dispatch"]}]' ;;
  *) printf '[]' ;;
esac
`)
	if strings.TrimSpace(out) != `[]` {
		t.Fatalf("EffectiveAssignedReadyQuery() output = %q, want [] (pilot:no-auto-dispatch bead must not be re-offered as resumable work — ga-vjlwso babysitting churn)", out)
	}
}

// TestEffectiveAssignedReadyQuerySkipsPoolRefusedBead (ga-ox2yw): a bead the
// assignee refused must not come back to the same slot once reclaim reopens it
// (ga-mww6n: 3 times in one day).
func TestEffectiveAssignedReadyQuerySkipsPoolRefusedBead(t *testing.T) {
	a := Agent{Name: "worker", Dir: "hello-world"}
	got := a.EffectiveAssignedReadyQuery()

	out := runShellWithFakeBd(t, got, map[string]string{
		"GC_SESSION_ID": "worker-bead",
	}, `#!/bin/sh
set -eu
case "$*" in
  "ready --assignee=worker-bead --json "*) printf '[{"id":"ga-mww6n","labels":["pool:refused:engine-rebuild-required"]}]' ;;
  *) printf '[]' ;;
esac
`)
	if strings.TrimSpace(out) != `[]` {
		t.Fatalf("EffectiveAssignedReadyQuery() output = %q, want [] (pool:refused bead must not be re-offered)", out)
	}
}

// TestEffectiveAssignedTiersServeTheRowBehindAVetoedHead: the filter runs on the
// whole population, so a vetoed first row does not hide the one behind it.
func TestEffectiveAssignedTiersServeTheRowBehindAVetoedHead(t *testing.T) {
	a := Agent{Name: "worker", Dir: "hello-world"}
	queries := map[string]struct{ query, read string }{
		"ready":       {a.EffectiveAssignedReadyQuery(), "ready --assignee=worker-bead --json "},
		"in_progress": {a.EffectiveAssignedInProgressQuery(), "list --status in_progress --assignee=worker-bead --json "},
	}
	for name, q := range queries {
		for _, veto := range []string{"pool:refused:x", "pilot:held", "pilot:held-until:9999999999", "pilot:no-auto-dispatch"} {
			t.Run(name+"/"+veto, func(t *testing.T) {
				bdScript := fmt.Sprintf(`#!/bin/sh
case "$*" in
  "%s"*) printf '[{"id":"vetoed-head","labels":["%s"]},{"id":"real-work"}]' ;;
  *) printf '[]' ;;
esac
`, q.read, veto)
				out := runShellWithFakeBd(t, q.query, map[string]string{"GC_SESSION_ID": "worker-bead"}, bdScript)
				if !strings.Contains(out, `"real-work"`) || strings.Contains(out, "vetoed-head") {
					t.Fatalf("output = %q, want only real-work behind the %s head", out, veto)
				}
			})
		}
	}
}

// TestEffectiveAssignedReadyQueryServesExpiredHold: an elapsed
// pilot:held-until: stamp is no longer a hold.
func TestEffectiveAssignedReadyQueryServesExpiredHold(t *testing.T) {
	a := Agent{Name: "worker", Dir: "hello-world"}
	out := runShellWithFakeBd(t, a.EffectiveAssignedReadyQuery(), map[string]string{"GC_SESSION_ID": "worker-bead"}, `#!/bin/sh
case "$*" in
  "ready --assignee=worker-bead --json "*) printf '[{"id":"expired-hold","labels":["pilot:held-until:1"]}]' ;;
  *) printf '[]' ;;
esac
`)
	if !strings.Contains(out, `"expired-hold"`) {
		t.Fatalf("output = %q, want the bead whose hold elapsed", out)
	}
}

// TestEffectiveAssignedReadyQueryServesUnreadableOutputUnchanged: output jq
// cannot read is passed on, never turned into "no work".
func TestEffectiveAssignedReadyQueryServesUnreadableOutputUnchanged(t *testing.T) {
	a := Agent{Name: "worker", Dir: "hello-world"}
	const blob = "warning: store not initialized"
	out := runShellWithFakeBd(t, a.EffectiveAssignedReadyQuery(), map[string]string{"GC_SESSION_ID": "worker-bead"}, `#!/bin/sh
case "$*" in
  "ready --assignee=worker-bead --json "*) printf '%s' '`+blob+`' ;;
  *) printf '[]' ;;
esac
`)
	if out != blob {
		t.Fatalf("output = %q, want the reader's bytes %q", out, blob)
	}
}

// TestEffectiveAssignedTiersSkipVetoedEphemeralWisp covers the wisp probes,
// which filter inside their own jq selection.
func TestEffectiveAssignedTiersSkipVetoedEphemeralWisp(t *testing.T) {
	a := Agent{Name: "worker", Dir: "hello-world"}
	queries := map[string]struct{ query, status string }{
		"ready":       {a.EffectiveAssignedReadyQuery(), "open"},
		"in_progress": {a.EffectiveAssignedInProgressQuery(), "in_progress"},
	}
	for name, q := range queries {
		t.Run(name, func(t *testing.T) {
			bdScript := fmt.Sprintf(`#!/bin/sh
case "$*" in
  "query --json ephemeral=true AND status=%s --limit=0") printf '[{"id":"a-refused-wisp","assignee":"worker-bead","labels":["pool:refused:x"]},{"id":"real-wisp","assignee":"worker-bead"}]' ;;
  *) printf '[]' ;;
esac
`, q.status)
			out := runShellWithFakeBd(t, q.query, map[string]string{"GC_SESSION_ID": "worker-bead"}, bdScript)
			if !strings.Contains(out, `"real-wisp"`) || strings.Contains(out, "a-refused-wisp") {
				t.Fatalf("output = %q, want only real-wisp", out)
			}
		})
	}
}
