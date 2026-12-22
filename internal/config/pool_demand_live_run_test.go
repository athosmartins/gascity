package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// liveRunBd fakes bd for the live-run stage of the routed pool tier: arms are
// the case arms answering the liveness lookups, rows the routed reader payload.
func liveRunBd(rows, arms string) string {
	return `#!/bin/sh
case "$*" in
` + arms + `
  *"--metadata-field gc.routed_to=hello-world/worker"*) printf '%s' '` + rows + `' ;;
  *) printf '[]' ;;
esac
`
}

const (
	liveStepArm = `  *"list --parent mol-live --status in_progress --json"*) cat >/dev/null; printf '[{"id":"step-live"}]' ;;`
	liveWrapArm = `  *"list --id"*) printf '[{"id":"wrap-live"}]' ;;`
)

func liveRunWorkQuery(t *testing.T, env map[string]string, bd string) string {
	t.Helper()
	requireJQ(t)
	full := map[string]string{"GC_SESSION_ORIGIN": "ephemeral"}
	for k, v := range env {
		full[k] = v
	}
	agent := Agent{Name: "worker", Dir: "hello-world"}
	return strings.TrimSpace(runEffectiveWorkQuery(t, agent, full, bd))
}

func liveRunCount(t *testing.T, bd string) string {
	t.Helper()
	requireJQ(t)
	agent := Agent{Name: "worker", Dir: "hello-world"}
	return strings.TrimSpace(runShellWithFakeBd(t, agent.EffectivePoolDemandQuery(), nil, bd))
}

// liveRunCapture runs a generated query and returns both streams and the exit
// status. extra holds further fake executables placed ahead of the real ones.
func liveRunCapture(t *testing.T, command, bd string, extra map[string]string) (stdout, stderr string, exit int) {
	t.Helper()
	requireJQ(t)
	tmp := t.TempDir()
	files := map[string]string{"bd": bd}
	for name, script := range extra {
		files[name] = script
	}
	for name, script := range files {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(script), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	stdout, stderr, exit = runShellCommandCapture(t, command, []string{"PATH=" + tmp + ":" + os.Getenv("PATH"), "GC_SESSION_ORIGIN=ephemeral"})
	return strings.TrimSpace(stdout), stderr, exit
}

func liveRunAgent() *Agent { return &Agent{Name: "worker", Dir: "hello-world"} }

// requireNotes checks the "could not read" lines a query wrote: one per lookup
// it could not verify, each naming what it kept.
func requireNotes(t *testing.T, stderr string, want ...string) {
	t.Helper()
	var notes []string
	for _, line := range strings.Split(stderr, "\n") {
		if strings.HasPrefix(line, "pool-demand: could not read") {
			notes = append(notes, line)
		}
	}
	if len(notes) != len(want) {
		t.Fatalf("notes = %q (stderr %q), want %d", notes, stderr, len(want))
	}
	for i := range want {
		if notes[i] != want[i] {
			t.Errorf("note %d = %q, want %q", i, notes[i], want[i])
		}
	}
}

func requireServed(t *testing.T, got string, absent, present []string) {
	t.Helper()
	for _, id := range absent {
		if strings.Contains(got, `"id":"`+id+`"`) {
			t.Errorf("served = %s, must not offer %s", got, id)
		}
	}
	for _, id := range present {
		if !strings.Contains(got, `"id":"`+id+`"`) {
			t.Errorf("served = %s, missing %s", got, id)
		}
	}
}

// During a molecule run the story stays open and unassigned while only its step
// is in_progress, so the story must not be offered to a second worker. The fake
// bd drains its stdin, so a lookup sharing the loop's input would lose rows.
func TestEffectiveWorkQueryRoutedQueueExcludesStoryWithLiveMoleculeStep(t *testing.T) {
	got := liveRunWorkQuery(t, nil, liveRunBd(
		`[{"id":"story-a","metadata":{"molecule_id":"mol-live"}},{"id":"story-b","metadata":{"molecule_id":"mol-live"}},{"id":"story-plain"}]`,
		liveStepArm))
	requireServed(t, got, []string{"story-a", "story-b"}, []string{"story-plain"})
}

func TestEffectiveWorkQueryRoutedQueueKeepsStoryWithoutLiveMoleculeStep(t *testing.T) {
	for name, reply := range map[string]string{
		"closed or unknown molecule": `printf '[]'`,
		"pretty-printed empty array": `printf '[\n]\n'`,
	} {
		t.Run(name, func(t *testing.T) {
			got, stderr, exit := liveRunCapture(t, liveRunAgent().EffectiveWorkQuery(), liveRunBd(
				`[{"id":"story","metadata":{"molecule_id":"mol-x"}},{"id":"story-plain","metadata":{}}]`,
				`  *"list --parent"*) `+reply+` ;;`), nil)
			if exit != 0 {
				t.Fatalf("exit = %d: %s", exit, stderr)
			}
			requireServed(t, got, nil, []string{"story", "story-plain"})
			requireNotes(t, stderr)
		})
	}
}

// A lookup that cannot be read keeps the story offered, but must not look like a
// verified "no live run".
func TestEffectiveWorkQueryRoutedQueueNotesUnreadableMoleculeLookup(t *testing.T) {
	for name, reply := range map[string]string{
		"error object on stdout": `printf '{"error":"boom"}'`,
		"non-zero exit":          `printf 'database is locked\n' >&2; exit 1`,
		"non-zero exit with []":  `printf '[]'; exit 1`,
		"empty stdout":           `exit 0`,
		"not json":               `printf '[oops]'`,
		"two documents":          `printf '[] []'`,
	} {
		t.Run(name, func(t *testing.T) {
			got, stderr, exit := liveRunCapture(t, liveRunAgent().EffectiveWorkQuery(), liveRunBd(
				`[{"id":"story","metadata":{"molecule_id":"mol-x"}},{"id":"story-plain","metadata":{}}]`,
				`  *"list --parent"*) `+reply+` ;;`), nil)
			if exit != 0 {
				t.Fatalf("exit = %d: %s", exit, stderr)
			}
			requireServed(t, got, nil, []string{"story", "story-plain"})
			requireNotes(t, stderr, "pool-demand: could not read the children of molecule mol-x - story kept")
		})
	}
}

// The Pilot hands a story to the pool through a sling wrapper and stamps the
// story with pilot.sling_bead. The worker claims the wrapper, not the story.
func TestEffectiveWorkQueryRoutedQueueExcludesStoryWithLiveSlingWrapper(t *testing.T) {
	got := liveRunWorkQuery(t, nil, liveRunBd(
		`[{"id":"story-slung","metadata":{"pilot.sling_bead":"wrap-live"}},{"id":"story-plain","metadata":{}}]`,
		liveWrapArm))
	requireServed(t, got, []string{"story-slung"}, []string{"story-plain"})
}

// A dead wrapper is the story's way back to the pool.
func TestEffectiveWorkQueryRoutedQueueKeepsStoryWithoutLiveSlingWrapper(t *testing.T) {
	got, stderr, exit := liveRunCapture(t, liveRunAgent().EffectiveWorkQuery(), liveRunBd(
		`[{"id":"story-slung","metadata":{"pilot.sling_bead":"wrap-x"}}]`,
		`  *"list --id"*) printf '[]' ;;`), nil)
	if exit != 0 {
		t.Fatalf("exit = %d: %s", exit, stderr)
	}
	requireServed(t, got, nil, []string{"story-slung"})
	requireNotes(t, stderr)
}

// An unreadable wrapper lookup must not hide the story either, and says which
// stories went unverified.
func TestEffectiveWorkQueryRoutedQueueNotesUnreadableSlingLookup(t *testing.T) {
	for name, reply := range map[string]string{
		"error object on stdout": `printf '{"error":"boom"}'`,
		"non-zero exit":          `printf 'database is locked\n' >&2; exit 1`,
		"non-zero exit with []":  `printf '[]'; exit 1`,
		"empty stdout":           `exit 0`,
		"not json":               `printf '[oops]'`,
		"rows without an id":     `printf '[1]'`,
	} {
		t.Run(name, func(t *testing.T) {
			got, stderr, exit := liveRunCapture(t, liveRunAgent().EffectiveWorkQuery(), liveRunBd(
				`[{"id":"s1","metadata":{"pilot.sling_bead":"w1"}},{"id":"s2","metadata":{"pilot.sling_bead":"w2"}}]`,
				`  *"list --id"*) `+reply+` ;;`), nil)
			if exit != 0 {
				t.Fatalf("exit = %d: %s", exit, stderr)
			}
			requireServed(t, got, nil, []string{"s1", "s2"})
			requireNotes(t, stderr, "pool-demand: could not read the sling wrappers w1,w2 - kept stories s1,s2")
		})
	}
}

// Failing to read the rows' own run pointers is not "no pointers": the query
// fails instead of offering every row unchecked.
func TestEffectiveWorkQueryRoutedQueueFailsWhenRunPointersCannotBeRead(t *testing.T) {
	requireJQ(t)
	realJQ, err := exec.LookPath("jq")
	if err != nil {
		t.Fatalf("look up jq: %v", err)
	}
	for name, program := range map[string]string{
		"sling pointers":    `unique | join`,
		"molecule pointers": `@tsv`,
	} {
		t.Run(name, func(t *testing.T) {
			jq := "#!/bin/sh\ncase \"$*\" in *'" + program + "'*) cat >/dev/null; exit 5 ;; esac\nexec '" + realJQ + "' \"$@\"\n"
			got, stderr, exit := liveRunCapture(t, liveRunAgent().EffectiveWorkQuery(), liveRunBd(
				`[{"id":"story","metadata":{"molecule_id":"mol-x","pilot.sling_bead":"wrap-x"}}]`,
				`  *"list --"*) printf '[]' ;;`), map[string]string{"jq": jq})
			if exit == 0 {
				t.Fatalf("exit = 0, served %s (stderr %q), want a failed query", got, stderr)
			}
		})
	}
}

// A rig-native bead is its own task hook. The fake bd calls every id live, so
// looking it up would hide the story.
func TestEffectiveWorkQueryRoutedQueueKeepsSelfReferentialSlingStory(t *testing.T) {
	got := liveRunWorkQuery(t, nil, liveRunBd(
		`[{"id":"story-self","metadata":{"pilot.sling_bead":"story-self"}}]`,
		`  *"list --id"*) printf '[{"id":"story-self"}]' ;;`))
	requireServed(t, got, nil, []string{"story-self"})
}

func TestEffectiveWorkQueryRoutedQueueLooksUpSlingWrappersInOneBdCall(t *testing.T) {
	log := filepath.Join(t.TempDir(), "bd.log")
	got := liveRunWorkQuery(t, map[string]string{"BD_LOG": log}, liveRunBd(
		`[{"id":"s1","metadata":{"pilot.sling_bead":"w1"}},{"id":"s2","metadata":{"pilot.sling_bead":"w2"}},{"id":"s3","metadata":{"pilot.sling_bead":"w3"}}]`,
		`  *"list --id"*) printf '%s\n' "$*" >> "$BD_LOG"; printf '[{"id":"w1"},{"id":"w3"}]' ;;`))
	requireServed(t, got, []string{"s1", "s3"}, []string{"s2"})
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("read bd log: %v (the wrapper lookup never ran)", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "w1,w2,w3") {
		t.Fatalf("wrapper lookups = %q, want exactly one asking about w1,w2,w3", lines)
	}
}

func TestEffectiveWorkQueryRoutedQueueMoleculeAndSlingChecksAreIndependent(t *testing.T) {
	got := liveRunWorkQuery(t, nil, liveRunBd(
		`[{"id":"mol-live-wrap-dead","metadata":{"molecule_id":"mol-live","pilot.sling_bead":"wrap-dead"}},{"id":"mol-dead-wrap-live","metadata":{"molecule_id":"mol-dead","pilot.sling_bead":"wrap-live"}},{"id":"both-dead","metadata":{"molecule_id":"mol-dead","pilot.sling_bead":"wrap-dead"}}]`,
		liveStepArm+"\n"+liveWrapArm))
	requireServed(t, got, []string{"mol-live-wrap-dead", "mol-dead-wrap-live"}, []string{"both-dead"})
}

// Live rows are dropped before the served window is cut.
func TestEffectiveWorkQueryRoutedQueueLiveRowsDoNotHideWorkBehindThem(t *testing.T) {
	rows := make([]string, 0, 26)
	for i := range 25 {
		rows = append(rows, fmt.Sprintf(`{"id":"slung-%d","metadata":{"pilot.sling_bead":"wrap-live"}}`, i))
	}
	rows = append(rows, `{"id":"behind"}`)
	got := liveRunWorkQuery(t, nil, liveRunBd("["+strings.Join(rows, ",")+"]", liveWrapArm))
	requireServed(t, got, []string{"slung-0"}, []string{"behind"})
}

// The count form must agree with the probe: a row it will not offer is not
// demand.
func TestEffectivePoolDemandQueryDoesNotCountStoryWithLiveRun(t *testing.T) {
	got := liveRunCount(t, liveRunBd(
		`[{"id":"story-mol","metadata":{"molecule_id":"mol-live"}},{"id":"story-slung","metadata":{"pilot.sling_bead":"wrap-live"}},{"id":"story-plain","metadata":{}}]`,
		liveStepArm+"\n"+liveWrapArm))
	if got != "1" {
		t.Fatalf("EffectivePoolDemandQuery() = %q, want 1", got)
	}
}

// The count form counts an unverified story and says so.
func TestEffectivePoolDemandQueryNotesUnreadableLookups(t *testing.T) {
	agent := liveRunAgent()
	got, stderr, exit := liveRunCapture(t, agent.EffectivePoolDemandQuery(), liveRunBd(
		`[{"id":"story-mol","metadata":{"molecule_id":"mol-x"}},{"id":"story-slung","metadata":{"pilot.sling_bead":"wrap-x"}}]`,
		`  *"list --"*) exit 1 ;;`), nil)
	if exit != 0 || got != "2" {
		t.Fatalf("EffectivePoolDemandQuery() = %q exit %d (%s), want 2", got, exit, stderr)
	}
	requireNotes(t, stderr,
		"pool-demand: could not read the sling wrappers wrap-x - kept stories story-slung",
		"pool-demand: could not read the children of molecule mol-x - story-mol kept")
}

// Reclaiming a bead does not move created_at, so without this re-rank one bead
// that keeps being reclaimed stays at the head of its priority band forever.
func TestEffectiveWorkQueryRoutedQueueSkipsRecentlyReclaimedHead(t *testing.T) {
	got := liveRunWorkQuery(t, nil, liveRunBd(
		`[{"id":"older-just-reclaimed","priority":2,"created_at":"2026-05-20T06:00:00Z","updated_at":"2026-05-20T09:59:00Z"},{"id":"newer-never-touched","priority":2,"created_at":"2026-05-20T08:00:00Z","updated_at":"2026-05-20T08:00:00Z"}]`,
		""))
	requireOrder(t, got, "newer-never-touched", "older-just-reclaimed")
}

// The re-rank never crosses a priority band: a recently touched P0 stays ahead
// of an untouched P2, and a row with no priority ranks as P2, as bd does.
func TestEffectiveWorkQueryRoutedQueueRecencyNeverOutranksPriority(t *testing.T) {
	got := liveRunWorkQuery(t, nil, liveRunBd(
		`[{"id":"p0-touched","priority":0,"created_at":"2026-05-20T06:00:00Z","updated_at":"2026-05-20T09:00:00Z"},{"id":"p1","priority":1,"created_at":"2026-05-20T06:00:00Z","updated_at":"2026-05-20T08:00:00Z"},{"id":"unset","created_at":"2026-05-20T06:00:00Z"},{"id":"p3-old","priority":3,"created_at":"2026-01-01T00:00:00Z"}]`,
		""))
	requireOrder(t, got, "p0-touched", "p1", "unset", "p3-old")
}

// The re-rank runs over the whole population, not over the first 20 rows.
func TestEffectiveWorkQueryRoutedQueueRanksBeyondServedWindow(t *testing.T) {
	rows := make([]string, 0, 21)
	for i := range 20 {
		rows = append(rows, fmt.Sprintf(`{"id":"churned-%d","priority":2,"updated_at":"2026-05-20T09:00:00Z"}`, i))
	}
	rows = append(rows, `{"id":"untouched","priority":2,"updated_at":"2026-05-20T01:00:00Z"}`)
	got := liveRunWorkQuery(t, nil, liveRunBd("["+strings.Join(rows, ",")+"]", ""))
	requireOrder(t, got, "untouched", "churned-0")
}

func requireOrder(t *testing.T, got string, ids ...string) {
	t.Helper()
	last := -1
	for _, id := range ids {
		at := strings.Index(got, `"id":"`+id+`"`)
		if at <= last {
			t.Fatalf("served = %s, want order %v", got, ids)
		}
		last = at
	}
}

// A case statement inside a while-read loop inside $() does not parse under
// bash 3.2 running as sh, which is /bin/sh on macOS.
func TestPoolDemandLiveRunFilterShellNeverUsesCaseInPipedWhile(t *testing.T) {
	if got := poolDemandLiveRunShell("r"); strings.Contains(got, "case ") {
		t.Fatalf("poolDemandLiveRunShell() = %q, must not use a case statement", got)
	}
}
