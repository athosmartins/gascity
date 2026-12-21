package config

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// Vetoes for routed pool demand beyond the dispatch holds. A bead carrying one
// is parked: no pool worker may be offered it and the controller must not count
// it as demand.
//
// Exact labels travel as bd --exclude-label flags (PoolDemandServeRules). The
// open-ended families cannot, because that flag is exact-match, so the generated
// work and count queries run them as a jq stage (poolDemandLabelFilterJQ) and
// the controller as PoolDemandServeRules.VetoesBead. Both read the lists below.
// The control dispatcher's serve-loop probe (cmd/gc) carries the flags only.
var (
	poolDemandVetoLabels = []string{
		"story:needs-human",
		"needs-human",
		"ctx:thin",
		"story:needs-approval",
		"story:epic",
		"needs:engine-window",
		pilotNoAutoDispatchLabel,
		"story:blocked",
		"delivery:partial",
		"scope:needs-review",
		"exec:manual",
		"needs-human-decision",
		"auto-refino:refining",
		"auto-refino:escalated",
		"refino:info-gap",
		"refino:policy-gap",
		"story:unrefined",
		"story:refinement-in-progress",
		"story:refino-review",
		"story:refino-escalado",
		"story:needs-device",
		"on-device",
		"phone-proxy",
		// A fix already under quality-gate review needs no second builder.
		// gate:needs-fix is deliberately absent: a builder is needed again.
		"gate:queued",
		"gate:reviewing",
	}

	// blocked: and blocked-reason: are listed separately on purpose: a bare
	// "blocked" prefix would sweep in unrelated labels such as blocked-by:.
	poolDemandVetoLabelPrefixes = []string{
		poolRefusedLabelPrefix,
		"pilot:refused-reason:",
		"pilot:text-veto",
		"blocked:",
		"blocked-reason:",
		"gate:needs-human",
	}

	// A next-action: label parks a bead unless it ends in one of these build
	// verbs, which mean "ready, that crew builds it". The match is on the end
	// of the label, so -reconstroi is covered by constroi.
	poolDemandBuildNextActionSuffixes = []string{"constroi", "corrige-gate", "corrige"}

	poolDemandEpicTitleRE = regexp.MustCompile(`(?i)` + poolDemandEpicTitlePattern)
)

const (
	poolDemandNextActionPrefix = "next-action:"
	// An epic is often only titled as one, with issue_type left as task.
	poolDemandEpicTitlePattern = `^(EPIC|ÉPICO)[:\s]`

	pilotHeldLabel       = "pilot:held"
	pilotHeldUntilPrefix = "pilot:held-until:"

	poolRefusedLabelPrefix   = "pool:refused"
	pilotNoAutoDispatchLabel = "pilot:no-auto-dispatch"
)

// VetoesBead reports whether a bead's title or labels park it out of pool
// demand. It is the Go mirror of poolDemandLabelFilterJQ.
//
// pilot:held-until:<epoch> stamps accumulate, so the latest one decides; a hold
// with no readable stamp stays a hold. pilot:held-count:* is a counter, not a
// hold. Dispatch holds compare case-insensitively, as the claim hook does; every
// other label compares exactly, as bd's --exclude-label does.
func (r PoolDemandServeRules) VetoesBead(title string, labels []string, now time.Time) bool {
	if poolDemandEpicTitleRE.MatchString(title) {
		return true
	}
	held := false
	stamped := false
	var latest float64
	for _, raw := range labels {
		label := strings.TrimSpace(raw)
		for _, excluded := range r.ExcludeLabels {
			if label == excluded || (slices.Contains(beadmeta.DispatchHoldLabels, excluded) && strings.EqualFold(label, excluded)) {
				return true
			}
		}
		for _, prefix := range poolDemandVetoLabelPrefixes {
			if strings.HasPrefix(label, prefix) {
				return true
			}
		}
		if strings.HasPrefix(label, poolDemandNextActionPrefix) && !hasBuildNextActionSuffix(label) {
			return true
		}
		if label == pilotHeldLabel {
			held = true
		}
		if rest, ok := strings.CutPrefix(label, pilotHeldUntilPrefix); ok {
			held = true
			if epoch, err := strconv.ParseFloat(rest, 64); err == nil && (!stamped || epoch > latest) {
				stamped, latest = true, epoch
			}
		}
	}
	return held && (!stamped || latest >= float64(now.Unix()))
}

func hasBuildNextActionSuffix(label string) bool {
	for _, suffix := range poolDemandBuildNextActionSuffixes {
		if strings.HasSuffix(label, suffix) {
			return true
		}
	}
	return false
}

// poolDemandLabelFilterJQ renders the jq command that drops parked rows from a
// reader's JSON array and, when limit > 0, keeps the first limit survivors. The
// slice comes after the filter: slicing first lets a head of parked rows hide
// the work behind it.
func poolDemandLabelFilterJQ(limit int) string {
	rules := PoolDemandServeRulesForQuery()
	var conds []string
	for _, label := range rules.ExcludeLabels {
		conds = append(conds, `. == `+strconv.Quote(label))
	}
	for _, prefix := range poolDemandVetoLabelPrefixes {
		conds = append(conds, `startswith(`+strconv.Quote(prefix)+`)`)
	}
	conds = append(conds, `(startswith(`+strconv.Quote(poolDemandNextActionPrefix)+`) and (test(`+
		strconv.Quote(`(`+strings.Join(poolDemandBuildNextActionSuffixes, "|")+`)$`)+`) | not))`)

	filter := `[.[]` +
		` | select(((.title // "") | test(` + strconv.Quote(poolDemandEpicTitlePattern) + `; "i")) | not)` +
		` | select(([ (.labels // [])[] | select(` + strings.Join(conds, " or ") + `) ] | length) == 0)` +
		` | ` + pilotHoldSelectJQ() +
		`]`
	if limit > 0 {
		filter += ` | .[:` + strconv.Itoa(limit) + `]`
	}
	return shellquote.Join([]string{"jq", "-c", filter})
}

// pilotHoldSelectJQ renders the jq select() that keeps a row unless it carries a
// live Pilot hold. Same reading as VetoesBead: the latest readable
// pilot:held-until: stamp decides, and a hold with none stays a hold.
func pilotHoldSelectJQ() string {
	held := `. == ` + strconv.Quote(pilotHeldLabel) + ` or startswith(` + strconv.Quote(pilotHeldUntilPrefix) + `)`
	return `select((([ (.labels // [])[] | select(` + held + `) ] | length) == 0) or ` +
		`([ (.labels // [])[] | select(startswith(` + strconv.Quote(pilotHeldUntilPrefix) + `)) | ltrimstr(` + strconv.Quote(pilotHeldUntilPrefix) + `) | tonumber? ] | length > 0 and max < (now | floor)))`
}

// assignedVetoSelectJQ renders the narrow veto of the assignee-scoped tiers
// ("may this session resume or start the bead already assigned to it?"): a
// worker's refusal (pool:refused*), a live Pilot hold, and the standing
// pilot:no-auto-dispatch reservation.
//
// The other pool vetoes (the exact park labels, blocked:, blocked-reason:,
// next-action:, gate:needs-human, pilot:refused-reason:, pilot:text-veto and the
// EPIC title) mean "no NEW claimant" and must stay out: a session that parks its
// own bead would otherwise stop seeing it and claim a second one (ga-hiz5d).
func assignedVetoSelectJQ() string {
	return `select(([ (.labels // [])[] | select(startswith(` + strconv.Quote(poolRefusedLabelPrefix) + `) or . == ` +
		strconv.Quote(pilotNoAutoDispatchLabel) + `) ] | length) == 0) | ` + pilotHoldSelectJQ()
}

// assignedVetoShell drops the vetoed rows from $r and keeps the first limit
// survivors. The reader must be unbounded: slicing before the filter lets a
// vetoed head hide the work behind it.
//
// Unlike poolDemandVetoShell it does not exit on a jq failure. These tiers keep
// the stock crash-recovery contract: output jq cannot read as an array is passed
// on unchanged, so a log-prefixed bd stdout never drops a session's own claim.
func assignedVetoShell(limit int) string {
	filter := `if type == "array" then [.[] | ` + assignedVetoSelectJQ() + `] | .[:` + strconv.Itoa(limit) + `] ` +
		`else error("not an array") end`
	// vazio → $r becomes [] (or stays empty) and the tier falls through; falhou/ilegível → $r keeps the reader's bytes.
	return `r_kept=$(printf "%s" "$r" | ` + shellquote.Join([]string{"jq", "-c", filter}) + ` 2>/dev/null) && r="$r_kept"; `
}

// poolDemandVetoShell assigns dst the unparked rows of $src. A jq failure exits
// the query with jq's status: passing the rows through would hand out parked
// work, and an empty result would read as "no work".
func poolDemandVetoShell(dst, src string, limit int) string {
	// vazio → jq prints nothing and the tier falls through; falhou/ilegível → the query exits non-zero.
	return dst + `=$(printf "%s" "$` + src + `" | ` + poolDemandLabelFilterJQ(limit) + `) || exit $?; `
}
