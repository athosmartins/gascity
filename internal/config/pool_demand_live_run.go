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
// unknown id. Only a non-empty array hides a row: a failing bd, an error object
// or unreadable output leaves the row offered, because a wasted claim is far
// cheaper than a story hidden from the pool. On a federated city a molecule or
// wrapper in a relocated store is therefore not seen. A wrapper left
// in_progress by a dead session hides its story until it leaves in_progress.
//
// Only the gc.routed_to tier of the generated work and count queries applies
// this. The legacy run_target and ephemeral tiers do not, and neither does the
// controller's in-process demand loop, which would need a query per row.

// pilotSlingBeadMetadataKey is stamped by the city's dispatcher on the story it
// hands to the pool through a `gc sling` wrapper.
const pilotSlingBeadMetadataKey = "pilot.sling_bead"

// poolDemandLiveRunShell drops from the JSON array in $v the rows whose run is
// live. A jq failure on the rows themselves exits the query, as in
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
	moleculeRows := `.[] | ` + molecule + ` as $m | select($m != "") | [.id, $m] | @tsv`
	listedIDs := `if type == "array" then (.[] | objects | .id // empty) else empty end`
	nonEmpty := `if type == "array" and length > 0 then "live" else empty end`
	drop := `($busy | split("\n")) as $b | ($wrappers | split("\n")) as $w | ` +
		`[.[] | select(.id as $i | ($b | index($i)) == null) | ` +
		`select(` + sling + ` as $s | $s == "" or $s == .id or ($w | index($s)) == null)]`

	// vazio → no pointer or no live run, the row stays; falhou/ilegível → the row stays.
	filter := `{ cands=$(cat); ` +
		`sids=$(printf "%s" "$cands" | jq -r ` + shellquote.Quote(wrapperIDs) + `); ` +
		`live_sids=""; ` +
		`if [ -n "$sids" ]; then live_sids=$(bd list --id "$sids" --status in_progress --json --limit 0 | jq -r ` + shellquote.Quote(listedIDs) + `); fi; ` +
		`busy=$(printf "%s" "$cands" | jq -r ` + shellquote.Quote(moleculeRows) + ` | while IFS="$(printf '\t')" read -r cid mid; do ` +
		`live=$(bd list --parent "$mid" --status in_progress --json --limit 1 </dev/null | jq -r ` + shellquote.Quote(nonEmpty) + `); ` +
		`if [ -n "$live" ]; then printf "%s\n" "$cid"; fi; ` +
		`done); ` +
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
