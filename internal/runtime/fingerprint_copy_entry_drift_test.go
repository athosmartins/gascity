package runtime

import (
	"encoding/json"
	"testing"
)

func TestConfigDriftIsCopyEntryContentOnly(t *testing.T) {
	scripts := func(hash string) CopyEntry {
		return CopyEntry{Src: "/city/scripts", RelDst: ScriptsCopyRelDst, Probed: true, ContentHash: hash}
	}
	settings := func(hash string) CopyEntry {
		return CopyEntry{Src: "/city/settings.json", RelDst: ".claude/settings.json", Probed: true, ContentHash: hash}
	}
	with := func(command string, entries ...CopyEntry) Config {
		return Config{Command: command, CopyFiles: entries}
	}
	breakdown, err := json.Marshal(CoreFingerprintBreakdown(with("cmd", settings("s1"), scripts("h1"))))
	if err != nil {
		t.Fatalf("marshaling breakdown: %v", err)
	}
	stored := string(breakdown)
	base := with("cmd", settings("s1"), scripts("h1"))
	storedHash := CoreFingerprint(base)
	changed := with("cmd", settings("s1"), scripts("h2"))

	withUpstream := func(c Config) Config { c.Upstream = "other"; return c }
	withOperatorEnv := func(c Config) Config { c.OperatorEnv = map[string]string{"K": "v"}; return c }
	otherBreakdown, err := json.Marshal(CoreFingerprintBreakdown(with("cmd", settings("s1"), scripts("h9"))))
	if err != nil {
		t.Fatalf("marshaling breakdown: %v", err)
	}

	for _, tc := range []struct {
		name    string
		stored  string
		current Config
		want    bool
	}{
		{"scripts content only", stored, changed, true},
		{"probed source moved, content unchanged", stored, with("cmd", CopyEntry{Src: "/moved", RelDst: ".claude/settings.json", Probed: true, ContentHash: "s1"}, scripts("h2")), true},
		{"no drift", stored, with("cmd", settings("s1"), scripts("h1")), false},
		{"other entry content", stored, with("cmd", settings("s2"), scripts("h1")), false},
		{"scripts and other entry", stored, with("cmd", settings("s2"), scripts("h2")), false},
		{"scripts and command", stored, with("new", settings("s1"), scripts("h2")), false},
		{"entry added", stored, with("cmd", settings("s1"), scripts("h2"), CopyEntry{Src: "/x", RelDst: "x"}), false},
		{"entry removed", stored, with("cmd", scripts("h2")), false},
		{"scripts entry no longer probed", stored, with("cmd", settings("s1"), CopyEntry{Src: "/city/scripts", RelDst: ScriptsCopyRelDst}), false},
		{"scripts and upstream", stored, withUpstream(changed), false},
		{"scripts and operator env", stored, withOperatorEnv(changed), false},
		{"scripts and entries reordered", stored, with("cmd", scripts("h2"), settings("s1")), false},
		{"stored scripts hash is not the one fingerprinted", string(otherBreakdown), changed, false},
		{"nothing stored", "", changed, false},
		{"legacy map payload", `{"CopyFiles":"abc"}`, changed, false},
		{"unreadable payload", "{", changed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ConfigDriftIsCopyEntryContentOnly(storedHash, tc.stored, tc.current, ScriptsCopyRelDst); got != tc.want {
				t.Errorf("ConfigDriftIsCopyEntryContentOnly() = %v, want %v", got, tc.want)
			}
		})
	}
}
