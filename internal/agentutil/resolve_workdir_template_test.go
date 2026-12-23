package agentutil

// ga-ucbjsp8: the cross-store route guard must classify a dir-less agent by the
// directory the engine would actually give it (work_dir templates expanded, with
// the configured city name), not by matching the raw work_dir string against the
// rig roots.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
)

func TestAgentReachesWorkflowStoreDirLessAgentWithTemplatedWorkDir(t *testing.T) {
	// The city name comes from [workspace] name, which differs from the city
	// directory's basename: guessing it from the path would miss the rig.
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Rigs: []config.Rig{
			{Name: "whatsapp_automation", Path: "/c/whatsapp_automation", Prefix: "wa"},
			{Name: "named-after-city", Path: "/c/rigs-test-city", Prefix: "nc"},
			{Name: "named-after-agent", Path: "/c/wa-worker", Prefix: "na"},
		},
	}
	cases := []struct{ name, workDir, wantRig string }{
		{"CityRoot", "{{.CityRoot}}/whatsapp_automation/crew/worker", "whatsapp_automation"},
		{"CityName", "{{.CityRoot}}/rigs-{{.CityName}}/crew/x", "named-after-city"},
		{"AgentBase", "{{.AgentBase}}/crew/x", "named-after-agent"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := &config.Agent{Name: "wa-worker", WorkDir: tc.workDir}
			want := "rig:" + tc.wantRig
			if !AgentReachesWorkflowStore(want, agent, "/c", cfg) {
				t.Errorf("work_dir %q: agent must reach %s", tc.workDir, want)
			}
			if AgentReachesWorkflowStore("city:test-city", agent, "/c", cfg) {
				t.Errorf("work_dir %q: agent must not be classified city-scoped", tc.workDir)
			}
			if got := AgentReachableStoreLabel(agent, "/c", "test-city", cfg); got != want {
				t.Errorf("work_dir %q: label = %q, want %q", tc.workDir, got, want)
			}
		})
	}
}

// A work_dir template that does not expand leaves the agent's store unknown (the
// session could not start either): the guard must refuse every store and must
// not claim the agent reads one.
func TestAgentReachesWorkflowStoreDirLessAgentWithUnexpandableWorkDir(t *testing.T) {
	cfg := &config.City{
		Rigs: []config.Rig{{Name: "whatsapp_automation", Path: "/c/whatsapp_automation", Prefix: "wa"}},
	}
	for _, workDir := range []string{
		"{{.Nope}}/whatsapp_automation/crew/worker",   // execution error: no such field
		"{{.CityRoot/whatsapp_automation/crew/worker", // parse error: unclosed action
	} {
		agent := &config.Agent{Name: "wa-worker", WorkDir: workDir}
		for _, storeRef := range []string{"city:test-city", "rig:whatsapp_automation"} {
			if AgentReachesWorkflowStore(storeRef, agent, "/c", cfg) {
				t.Errorf("work_dir %q: agent must not be said to reach %s", workDir, storeRef)
			}
		}
		got := AgentReachableStoreLabel(agent, "/c", "test-city", cfg)
		if strings.HasPrefix(got, "city:") || strings.HasPrefix(got, "rig:") {
			t.Errorf("work_dir %q: label = %q claims a store", workDir, got)
		}
	}
}

// Nested rigs spelled through different aliases: the deepest root by real path
// wins, not the longest configured string.
func TestAgentReachesWorkflowStoreNestedRigsPicksDeepestRealPath(t *testing.T) {
	dir := t.TempDir()
	outer := filepath.Join(dir, "outer")
	inner := filepath.Join(outer, "inner")
	workDir := filepath.Join(inner, "crew")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "a-much-longer-spelling-of-the-outer-rig-root")
	if err := os.Symlink(outer, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	cfg := &config.City{
		Rigs: []config.Rig{{Name: "outer", Path: alias}, {Name: "inner", Path: inner}},
	}
	agent := &config.Agent{Name: "worker", WorkDir: workDir}
	if !AgentReachesWorkflowStore("rig:inner", agent, dir, cfg) {
		t.Errorf("label = %q, want rig:inner", AgentReachableStoreLabel(agent, dir, "test-city", cfg))
	}
}
