package config

import "strings"

// ga-ica007: the rendered 1a/1b/1c texts run `bd ... 2>/dev/null | jq ... 2>/dev/null`
// at their stages, so a bd that fails, or an answer jq refuses (ONE raw 0x08 byte in
// a string is enough: jq rejects the whole document), can come out as `[]` with exit 0
// and nothing on stderr — "could not read" and "queue is empty" are the same answer,
// and a worker that reads `[]` as "no work" drains while a bead waits. The city
// versions the same probes as scripts that keep the three states apart (answer / `[]` /
// could not read = `[]` + a line on stderr + exit 3):
// packs/town-deltas/assets/scripts/pool-probe-assigned.sh (<1a|1b>) and pool-probe.sh
// (<target>). The rendered text DELEGATES to them when they are readable and falls
// back to the engine's own text when they are not (no city, an older checkout).
//
// The engine's text runs alone, whatever is on disk, for:
//   - every agent but the city-scope dog (see cityProbeDelegationAgent);
//   - the legacy control-dispatcher branch (two targets, the scripts take one);
//   - bd 1.0.5 ready semantics (the scripts carry the ephemeral tier it drops);
//   - a federated city (the scripts read one store, so they would be blind to the
//     relocated coordination class).
//
// Two cases fall back at run time, because the scripts do not know about them:
//   - a named session asking for its own target (namedSelfTargetAdmit): pool-probe.sh
//     answers nothing to any non-ephemeral origin;
//   - an assigned graph.v2 workflow anchor at 1a: the engine's text serves the
//     anchor's ready work ahead of the anchor itself.
//
// The scripts are looked up at $GC_CITY_PATH, else $GC_CITY; first one set wins.
const cityProbeScriptsRel = "packs/town-deltas/assets/scripts"

func cityProbeScriptsLookupShell() string {
	return `ga_root="${GC_CITY_PATH:-}"; [ -n "$ga_root" ] || ga_root="${GC_CITY:-}"; ` +
		`ga_dir="$ga_root/` + cityProbeScriptsRel + `"; `
}

// cityAssignedProbeDelegationScript is the prefix of the assigned-in-progress (step
// "1a") and assigned-ready (step "1b") queries: `exec` hands stdout, stderr and the
// exit status to the script untouched (exit 3 = could not read, never `[]`/0).
func cityAssignedProbeDelegationScript(step string) string {
	return cityProbeScriptsLookupShell() +
		// empty/unreadable (no city, no script) -> the engine's text after this runs.
		`if [ -n "$ga_root" ] && [ -r "$ga_dir/pool-probe-assigned.sh" ]; then ` +
		`exec sh "$ga_dir/pool-probe-assigned.sh" ` + step + `; fi; `
}

// cityPoolProbeDelegationScript is the prefix of the routed-pool-only query (Step 1c,
// $1 = the pool target): the script's stdout, stderr and exit status pass through.
func cityPoolProbeDelegationScript() string {
	return cityProbeScriptsLookupShell() +
		`ga_self=""; case "$GC_SESSION_ORIGIN" in ephemeral|"") ;; *) ` + namedSelfTargetAdmit + ` && ga_self=1 ;; esac; ` +
		// empty/unreadable (no city, no script) -> the engine's text after this runs.
		`if [ -z "$ga_self" ] && [ -n "$ga_root" ] && [ -r "$ga_dir/pool-probe.sh" ]; then ` +
		`exec sh "$ga_dir/pool-probe.sh" "$1"; fi; `
}

// cityWorkQueryDelegationScript is the prefix of the full work query (1a, then 1b,
// then 1c with $1 = the pool target), same order and same first-answer-wins as the
// text it fronts. A tier that could not be read is remembered: if no later tier
// finds a bead the query ends with the SCRIPT's non-zero status, so the caller sees
// an error, not "no work". 1a/1b run only when a session identity exists, as in the
// text. ga_old=1 hands the query to the engine's text after this prefix.
func cityWorkQueryDelegationScript() string {
	return cityProbeScriptsLookupShell() +
		`if [ -n "$ga_root" ] && [ -r "$ga_dir/pool-probe-assigned.sh" ] && [ -r "$ga_dir/pool-probe.sh" ]; then ` +
		`ga_bad=0; ga_old=""; ` +
		`if [ -n "$GC_SESSION_ID$GC_SESSION_NAME$GC_ALIAS" ]; then ` +
		`for ga_st in 1a 1b; do ` +
		// empty (`[]`) -> next tier; failed/unreadable (non-zero) -> kept in ga_bad.
		`ga_r=$(sh "$ga_dir/pool-probe-assigned.sh" "$ga_st"); ga_rc=$?; ` +
		`if [ -n "$ga_r" ] && [ "$ga_r" != "[]" ]; then ` +
		// jq failed/unreadable here -> not seen as an anchor: the script's answer is served.
		`if [ "$ga_st" = 1a ] && printf "%s" "$ga_r" | jq -e 'any(.[]; ` + graphWorkflowAnchorJQPredicate() + `)' >/dev/null 2>&1; then ga_old=1; break; fi; ` +
		`printf "%s" "$ga_r"; exit 0; fi; ` +
		`[ "$ga_rc" -eq 0 ] || ga_bad=$ga_rc; ` +
		`done; ` +
		`fi; ` +
		`case "$GC_SESSION_ORIGIN" in ephemeral|"") ;; ` +
		`*) if ` + namedSelfTargetAdmit + `; then ga_old=1; elif [ -z "$ga_old" ]; then exit "$ga_bad"; fi ;; ` +
		`esac; ` +
		`if [ -z "$ga_old" ]; then ` +
		// empty (`[]`, rc 0) -> "no work"; failed/unreadable -> `[]` with the script's status.
		`ga_r=$(sh "$ga_dir/pool-probe.sh" "$1"); ga_rc=$?; ` +
		`if [ -n "$ga_r" ] && [ "$ga_r" != "[]" ]; then printf "%s" "$ga_r"; exit 0; fi; ` +
		`[ "$ga_rc" -eq 0 ] || ga_bad=$ga_rc; ` +
		`printf "[]"; exit "$ga_bad"; ` +
		`fi; ` +
		`fi; `
}

// cityProbeDelegationAgent is the ONE agent whose rendered texts delegate. The
// scripts are the dog pool's probes: pool-probe.sh carries the dog pool's own filters
// and both scripts are selftested against the dog's texts only. Delegating for every
// agent would hand those filters to crews, reviewers, polecats and the wa/ps workers;
// widening it is a follow-up, pool by pool, after a measure.
const cityProbeDelegationAgent = "dog"

// isCityProbeDelegationAgent reports whether a is the city-scope dog or one of its
// pool instances (which carry their own Name and the template in PoolName).
func isCityProbeDelegationAgent(a *Agent) bool {
	if a.Dir != "" {
		return false
	}
	if a.Name == cityProbeDelegationAgent {
		return true
	}
	pool := a.PoolName
	return !strings.Contains(pool, "/") && pool[strings.LastIndex(pool, ".")+1:] == cityProbeDelegationAgent
}

// workQueryCityDelegation returns prefix, or "" when the engine's text must run alone
// (see the block comment above).
func workQueryCityDelegation(a *Agent, topo QueryTopology, prefix string) string {
	if topo.includeEphemeralReady() || topo.FederatedReady || !isCityProbeDelegationAgent(a) ||
		legacyWorkflowControlQualifiedName(a.poolDemandTarget()) != "" {
		return ""
	}
	return prefix
}
