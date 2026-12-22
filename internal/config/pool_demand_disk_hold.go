package config

// ga-z1drlu7: with the free disk under the new-work floor (5 GB, the city's
// disk-headroom-lib.sh) the routed pool tier offers NO NEW STORY and the count
// form counts none. Without it the claude-headless template the engine
// synthesizes per rig (no work_query and no scale_check of the city's own)
// started a session for the same story three times in one afternoon with the
// mini at 1.3-4.7 GB free; a builder started on a disk that low is what filled
// it on 17/10 and took Dolt down.
//
// THREE states, read from the lib in a child bash (`disk_headroom_state`, which
// prints exactly ok | low | unknown), never two:
//
//   - ok      -> the array passes through untouched.
//   - low     -> the array loses its NEW STORIES (DISK_HOLD_NEW_STORIES_JQ, the
//     one definition, owned by the lib: a story type with none of the formula
//     marks gc.kind / gc.step_ref / gc.pool_demand). Formula work, and any shape
//     the lib does not positively recognize as a story, still flows: it is what
//     gets the city out of a low-disk hole.
//   - anything else (lib not readable, child failed, printed a banner, df
//     unreadable, "unknown") -> the array passes through untouched and a WARN
//     says so: FAIL OPEN, a df hiccup must not starve the pool. Same decision as
//     the city's scripts/pool-probe.sh.
//
// Low but the hold text is empty or jq cannot apply it -> `[]` (INERT: nothing is
// offered and nothing is counted): "could not tell what is safe to hand out",
// never "go ahead" and never a crash of the query.
//
// Only the routed pool tier and the pool demand call it. Assigned work (crash
// recovery, pre-assigned beads) is never held. The two legacy tiers (the
// gc.run_target migration rows, which are gc.kind=workflow by construction, and
// the ephemeral wisps) are not held either, exactly as in pool-probe.sh.
//
// The lib is found at $DISK_HEADROOM_LIB, else under $GC_CITY_PATH (then
// $GC_CITY), and is read in a CHILD bash: a POSIX sh exits when `.` cannot open
// its file, and the lib is bash. A line is appended to $DISK_HOLD_LOG (else
// <city>/.gc/logs/disk-hold.log) whenever the disk is not ok; best effort,
// because a full disk is exactly when that write fails.

// diskHoldFunctionScript defines the shell function disk_hold (stdin: a JSON
// array of beads; stdout: the array the pool may hand out). Every branch returns
// 0.
func diskHoldFunctionScript() string {
	return `disk_hold() { ` +
		`dh_in=$(cat); ` +
		`case "$dh_in" in ""|"[]") printf "%s" "$dh_in"; return 0;; esac; ` +
		`dh_lib="${DISK_HEADROOM_LIB:-}"; dh_root="${GC_CITY_PATH:-}"; [ -n "$dh_root" ] || dh_root="${GC_CITY:-}"; ` +
		`if [ -z "$dh_lib" ] && [ -n "$dh_root" ]; then dh_lib="$dh_root/packs/town-deltas/assets/scripts/disk-headroom-lib.sh"; fi; ` +
		`dh_log="${DISK_HOLD_LOG:-}"; if [ -z "$dh_log" ] && [ -n "$dh_root" ]; then dh_log="$dh_root/.gc/logs/disk-hold.log"; fi; ` +
		// empty (no lib path / not readable) and failed/unreadable (child failed, banner,
		// df unreadable): dh_state is not exactly ok|low, so it lands in the fail-open arm.
		`dh_state=""; if [ -r "$dh_lib" ]; then dh_state=$(bash -c '. "$1" && disk_headroom_state' dh "$dh_lib"); fi; ` +
		`case "$dh_state" in ` +
		`ok) printf "%s" "$dh_in"; return 0;; ` +
		`low) ;; ` +
		`*) echo "disk-hold WARN: free disk unreadable (lib=${dh_lib:-unset}); new stories not held back (fail-open)" >&2; ` +
		`[ -n "$dh_log" ] && [ -d "${dh_log%/*}" ] && printf "%s disk-hold[%s]: free disk unreadable (lib=%s) - fail-open\n" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "${target:-?}" "${dh_lib:-unset}" >> "$dh_log" || true; ` +
		`printf "%s" "$dh_in"; return 0;; ` +
		`esac; ` +
		// low: the story definition comes from the lib (empty or failed read -> the inert arm below).
		`dh_jq=$(bash -c '. "$1" && printf "%s" "$DISK_HOLD_NEW_STORIES_JQ"' dh "$dh_lib"); ` +
		`if [ -n "$dh_jq" ] && dh_out=$(printf "%s" "$dh_in" | jq -c "$dh_jq") && [ -n "$dh_out" ]; then ` +
		`[ -n "$dh_log" ] && [ -d "${dh_log%/*}" ] && printf "%s disk-hold[%s]: free disk under the floor - hold applied: new stories held back\n" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "${target:-?}" >> "$dh_log" || true; ` +
		`printf "%s" "$dh_out"; return 0; fi; ` +
		`echo "disk-hold WARN: free disk under the floor but the hold could not be applied (lib=$dh_lib or jq); offering nothing" >&2; ` +
		`[ -n "$dh_log" ] && [ -d "${dh_log%/*}" ] && printf "%s disk-hold[%s]: free disk under the floor - hold could not be applied, offering nothing\n" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "${target:-?}" >> "$dh_log" || true; ` +
		`printf "[]"; ` +
		`}; `
}

// poolDemandDiskHoldShell passes the rows in $v through disk_hold. The script
// that uses it must have emitted diskHoldFunctionScript first.
func poolDemandDiskHoldShell(v string) string {
	// empty -> disk_hold returns it as is; failed -> the query exits non-zero.
	return v + `=$(printf "%s" "$` + v + `" | disk_hold) || exit $?; `
}

// DiskHoldFilterScript is the disk hold as a stand-alone `sh -c` command: a JSON
// array of beads on stdin, the array the pool may count on stdout. The
// controller's in-process demand loop runs it so that it holds back exactly what
// the worker's query refuses to hand out.
func DiskHoldFilterScript() string {
	return diskHoldFunctionScript() + `disk_hold`
}
