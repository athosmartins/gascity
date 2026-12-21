package main

import (
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// gateReviewerTemplateName is the template the quality gate spawns its
// independent reviewer sessions from.
const gateReviewerTemplateName = "gate-reviewer"

// Labels the quality-gate dispatcher puts on a reviewer's verdict bead. A review
// is in progress while such a bead is open and pending; the dispatcher
// terminalizes stragglers when its verdict timeout fires.
const (
	qualityGateVerdictTypeLabel = "type:quality-gate-verdict"
	qualityGateVerdictPending   = "verdict:pending"
)

// sessionIsGateReviewerTemplate reports whether the session was spawned from the
// gate-reviewer template, bare or qualified ("city/gate-reviewer").
func sessionIsGateReviewerTemplate(info sessionpkg.Info, cfg *config.City) bool {
	template := normalizedSessionTemplateInfo(info, cfg)
	if template == "" {
		template = strings.TrimSpace(info.Template)
	}
	if template == "" {
		template = strings.TrimSpace(info.CommonName)
	}
	return template[strings.LastIndex(template, "/")+1:] == gateReviewerTemplateName
}

// sessionIsReviewerDeliveringVerdict reports whether the session is a
// gate-reviewer while a pending verdict bead exists in a store it can reach.
//
// Verdict beads carry no assignee and no session link, so this cannot tell which
// reviewer owns which verdict: every gate-reviewer is protected while any
// verdict is pending. The dispatcher's verdict timeout bounds that.
//
// An error means the answer is unknown; the caller must not drain.
func sessionIsReviewerDeliveringVerdict(
	cityPath string,
	cfg *config.City,
	store beads.Store,
	rigStores map[string]beads.Store,
	info sessionpkg.Info,
) (bool, error) {
	if !sessionIsGateReviewerTemplate(info, cfg) {
		return false, nil
	}
	return assignedWorkExistsForSession(cityPath, cfg, store, rigStores, info, storeHasPendingVerdictBead)
}

// storeHasPendingVerdictBead reports whether the store holds an open verdict
// bead still labeled pending. Verdict beads are wisps, so both tiers are read.
func storeHasPendingVerdictBead(store beads.Store) (bool, error) {
	if store == nil {
		return false, nil
	}
	// vazio → no pending verdict here; falhou/ilegível → error, and the caller
	// does not drain.
	items, err := store.List(beads.ListQuery{
		Label:    qualityGateVerdictTypeLabel,
		TierMode: beads.TierBoth,
		Live:     true,
	})
	if err != nil {
		return false, err
	}
	for _, b := range items {
		if b.Status != "closed" && slices.Contains(b.Labels, qualityGateVerdictPending) {
			return true, nil
		}
	}
	return false, nil
}
