package config

import (
	"strconv"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// A story being built stays open, unassigned and routed for the whole run, so
// the ready reader keeps returning it. The run shows only through a pointer on
// the story, and either of these makes it not pool demand:
//
//   - molecule_id: the molecule has an in_progress step (ga-i5bu7);
//   - pilot.sling_bead: the sling wrapper the worker claimed instead of the
//     story is in_progress (ga-voj3cw). A story that is its own task hook
//     (pointer == its id) is never looked up.
//
// Both lookups are single-store `bd list`, which answers [] for a closed or
// unknown id. Only a non-empty array hides a row. A lookup that cannot be
// verified (bd exits non-zero, or stdout is not one JSON array) also leaves the
// row offered, because a wasted claim is far cheaper than a story hidden from
// the pool, and writes one "pool-demand: could not read ..." line to stderr so
// it does not pass for "no live run". The production runners read stderr only
// when the query itself fails, so that line shows when the query is run by hand.
//
// On a federated city a molecule or wrapper in a relocated store is not seen. A
// graph.v2 attach stamps workflow_id rather than molecule_id and is not covered.
// A wrapper left in_progress by a dead session hides its story until it leaves
// in_progress.
//
// Only the gc.routed_to tier of the generated work and count queries applies
// this. The legacy run_target and ephemeral tiers do not, and neither does the
// controller's in-process demand loop, which would need a query per row.

// pilotSlingBeadMetadataKey is stamped by the city's dispatcher on the story it
// hands to the pool through a `gc sling` wrapper.
const pilotSlingBeadMetadataKey = "pilot.sling_bead"

// poolDemandLiveRunShell drops from the JSON array in $v the rows whose run is
// live. A jq failure while reading the rows themselves exits the query, as in
// poolDemandVetoShell.
//
// The `if` below is not a `case` on purpose: a case statement inside a
// while-read loop inside $() does not parse under bash 3.2 running as sh.
func poolDemandLiveRunShell(v string) string {
	sling := `((.metadata["` + pilotSlingBeadMetadataKey + `"] // "") | tostring)`
	molecule := `((.metadata["` + beadmeta.MoleculeIDMetadataKey + `"] // "") | tostring)`

	// One `bd list --id a,b,c` for every wrapper: the count form runs over the
	// whole population, and stale wrapper stamps are common.
	wrapperIDs := `[.[] | ` + sling + ` as $s | select($s != "" and $s != .id) | $s] | unique | join(",")`
	wrapperStories := `[.[] | ` + sling + ` as $s | select($s != "" and $s != .id) | .id] | join(",")`
	moleculeRows := `.[] | ` + molecule + ` as $m | select($m != "") | [.id, $m] | @tsv`
	// Both run under `jq -s`, so empty output and two documents are errors
	// instead of an empty answer.
	listedIDs := `if length == 1 and (.[0] | type == "array" and all(.[]; type == "object" and (.id | type == "string"))) ` +
		`then [.[0][].id] | join("\n") else error("unreadable") end`
	liveState := `if length == 1 and (.[0] | type == "array") ` +
		`then (if (.[0] | length) > 0 then "live" else "idle" end) else error("unreadable") end`
	drop := `($busy | split("\n")) as $b | ($wrappers | split("\n")) as $w | ` +
		`[.[] | select(.id as $i | ($b | index($i)) == null) | ` +
		`select(` + sling + ` as $s | $s == "" or $s == .id or ($w | index($s)) == null)]`

	// sids/rows: vazio → nothing to look up; falhou → the query exits non-zero.
	// bd list: vazio → no live run, the row stays; falhou/ilegível → the row stays, with a note.
	filter := `{ cands=$(cat); ` +
		`sids=$(printf "%s" "$cands" | jq -r ` + shellquote.Quote(wrapperIDs) + `) || exit $?; ` +
		`live_sids=""; ` +
		`if [ -n "$sids" ]; then ` +
		`if ! { out=$(bd list --id "$sids" --status in_progress --json --limit 0) && ` +
		`live_sids=$(printf "%s" "$out" | jq -rs ` + shellquote.Quote(listedIDs) + `); }; then ` +
		`live_sids=""; ` +
		`printf "pool-demand: could not read the sling wrappers %s - kept stories %s\n" "$sids" ` +
		`"$(printf "%s" "$cands" | jq -r ` + shellquote.Quote(wrapperStories) + `)" >&2; ` +
		`fi; fi; ` +
		`rows=$(printf "%s" "$cands" | jq -r ` + shellquote.Quote(moleculeRows) + `) || exit $?; ` +
		`busy=""; ` +
		`if [ -n "$rows" ]; then ` +
		`busy=$(printf "%s\n" "$rows" | while IFS="$(printf '\t')" read -r cid mid; do ` +
		`if out=$(bd list --parent "$mid" --status in_progress --json --limit 1 </dev/null) && ` +
		`live=$(printf "%s" "$out" | jq -rs ` + shellquote.Quote(liveState) + `); then ` +
		`if [ "$live" = "live" ]; then printf "%s\n" "$cid"; fi; ` +
		`else printf "pool-demand: could not read the children of molecule %s - %s kept\n" "$mid" "$cid" >&2; fi; ` +
		`done); fi; ` +
		`printf "%s" "$cands" | jq -c --arg busy "$busy" --arg wrappers "$live_sids" ` + shellquote.Quote(drop) + `; }`

	return v + `=$(printf "%s" "$` + v + `" | ` + filter + `) || exit $?; `
}

// poolDemandServeWindowShell re-ranks the rows in $v by least recent update
// inside each priority band, then keeps the served window (ga-w4k2z). A reclaim
// does not move created_at, so the reader's order would offer a bead that keeps
// being reclaimed ahead of its whole band every time. It never reorders across
// priorities, and a missing priority ranks as 2, as bd ranks it.
func poolDemandServeWindowShell(v string, limit int) string {
	rank := `sort_by([.priority // 2, .updated_at // .created_at // ""]) | .[:` + strconv.Itoa(limit) + `]`
	// vazio → nothing to serve, the tier falls through; falhou/ilegível → the query exits non-zero.
	return v + `=$(printf "%s" "$` + v + `" | ` + shellquote.Join([]string{"jq", "-c", rank}) + `) || exit $?; `
}
