package sling

// ga-ucbjsp8: when the target's work_dir template does not expand, the refusal
// must say so instead of claiming that the target reads the city store.

import (
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
)

func TestValidateBuiltInRouteStoreReachableNamesUnexpandableWorkDir(t *testing.T) {
	target := config.Agent{Name: "wa-worker", WorkDir: "{{.Nope}}/myrig/crew", MaxActiveSessions: intPtr(1)}
	for _, storeRef := range []string{"city:test-city", "rig:myrig"} {
		deps, _, _ := crossStoreSlingDeps(t)
		deps.StoreRef = storeRef
		err := validateBuiltInRouteStoreReachable(deps, "RW-1", target)
		if err == nil {
			t.Errorf("%s: route to a target whose store is unknown must be refused", storeRef)
			continue
		}
		msg := err.Error()
		if !strings.Contains(msg, "expand work_dir") || strings.Contains(msg, "reads city:") {
			t.Errorf("%s: refusal = %q, want the template failure named and no city store claim", storeRef, msg)
		}
	}
}
