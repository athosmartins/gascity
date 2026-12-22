package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

const demandDiskStubLib = `DISK_HOLD_NEW_STORIES_JQ='map(select((.metadata["gc.step_ref"] // "") != ""))'
disk_headroom_state() { case "$DISK_FREE_OVERRIDE_MB" in ''|*[!0-9]*) printf unknown; return 0;; esac
  if [ "$DISK_FREE_OVERRIDE_MB" -lt 5120 ]; then printf low; else printf ok; fi; }
`

// ga-z1drlu7: the controller's in-process count honors the same disk floor as the
// worker's query, or it keeps starting sessions for a story that query withholds.
func TestDefaultScaleDemandHonorsDiskHold(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}
	const template = "hello-world/worker"
	cases := []struct {
		name, lib, free, workQuery string
		want                       int
		wantStderr, wantLog        string
	}{
		{name: "low disk holds the new story", lib: demandDiskStubLib, free: "2000", want: 1, wantLog: "new stories held back"},
		{name: "enough disk counts both", lib: demandDiskStubLib, free: "9000", want: 2},
		{name: "unreadable disk counts both and warns", lib: demandDiskStubLib, free: "x", want: 2, wantStderr: "fail-open"},
		{name: "no lib in the city counts both, silently", free: "2000", want: 2},
		{name: "custom work_query is left alone", lib: demandDiskStubLib, free: "2000", workQuery: "echo []", want: 2},
		{name: "lib that exits counts both and warns", lib: "exit 7\n", free: "2000", want: 2, wantStderr: "fail-open"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			city := t.TempDir()
			t.Setenv("DISK_HEADROOM_LIB", "")
			t.Setenv("DISK_HOLD_LOG", filepath.Join(city, "disk-hold.log"))
			t.Setenv("DISK_FREE_OVERRIDE_MB", tc.free)
			if tc.lib != "" {
				dir := filepath.Join(city, "packs", "town-deltas", "assets", "scripts")
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.WriteFile(filepath.Join(dir, "disk-headroom-lib.sh"), []byte(tc.lib), 0o644); err != nil {
					t.Fatalf("write lib: %v", err)
				}
			}
			cfg := &config.City{
				Workspace: config.Workspace{Name: "test-city"},
				Agents:    []config.Agent{{Name: "worker", Dir: "hello-world", WorkQuery: tc.workQuery}},
			}
			store := beads.NewMemStore()
			create := func(b beads.Bead) string {
				created, err := store.Create(b)
				if err != nil {
					t.Fatalf("create: %v", err)
				}
				return created.ID
			}
			story := create(beads.Bead{Title: "new story", Type: "task", Status: "open", Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey: template,
			}})
			step := create(beads.Bead{Title: "formula step", Type: "task", Status: "open", Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey: template, "gc.step_ref": "mol-x.step-1",
			}})

			var stderr bytes.Buffer
			cache := newReadyDemandCache()
			cache.diskHold = newDemandDiskHold(city, &stderr)
			counts, demand, _, errs := defaultScaleCheckCountsAndDemand(cfg, []defaultScaleCheckTarget{{
				template: template, storeKey: "rig:hello-world", store: store,
			}}, cache)
			if len(errs) != 0 {
				t.Fatalf("errs = %v", errs)
			}
			if got := counts[template]; got != tc.want {
				t.Fatalf("count = %d, want %d\nstderr: %s", got, tc.want, stderr.String())
			}
			if tc.want == 1 {
				if got := demand[template].WorkBeadIDs; !reflect.DeepEqual(got, []string{step}) {
					t.Fatalf("WorkBeadIDs = %v, want [%s] (held story %s)", got, step, story)
				}
			}
			if tc.wantStderr == "" && stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want none", stderr.String())
			}
			if logged, _ := os.ReadFile(filepath.Join(city, "disk-hold.log")); !strings.Contains(string(logged), tc.wantLog) {
				t.Fatalf("disk-hold.log = %q, want it to contain %q", logged, tc.wantLog)
			}
			if !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Fatalf("stderr = %q, want it to contain %q", stderr.String(), tc.wantStderr)
			}
		})
	}
}
