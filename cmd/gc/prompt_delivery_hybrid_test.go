package main

import (
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/session/sessiontest"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// A hybrid session on the exec leg gets its first prompt from prompt_suffix
// only: the exec start sends no post-start Nudge, so a prompt rerouted to the
// nudge never reaches the agent.
func TestHybridExecLegKeepsOversizedPromptInArgv(t *testing.T) {
	for _, tc := range []struct {
		name        string
		remoteExec  string
		sessionName string
		size        int
		wantArgv    bool
	}{
		{"exec leg, over the raw threshold", "/s/ssh", "dog-remote-1", maxPromptSuffixRawBytes + 20000, true},
		{"exec leg, over the Linux argv cap", "/s/ssh", "dog-remote-1", 140000, true},
		{"local leg", "/s/ssh", "dog-1", maxPromptSuffixRawBytes + 20000, false},
		{"k8s remote leg", "", "dog-remote-1", maxPromptSuffixRawBytes + 20000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GC_HYBRID_REMOTE_MATCH", "")
			t.Setenv("GC_HYBRID_REMOTE_EXEC", "")
			cityPath := t.TempDir()
			fakeFS := fsys.NewFake()
			promptPath := filepath.Join(cityPath, "prompts", "big.template.md")
			if err := fakeFS.MkdirAll(filepath.Dir(promptPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := fakeFS.WriteFile(promptPath, []byte(repeatToBytes("a", tc.size)), 0o644); err != nil {
				t.Fatal(err)
			}
			city := &config.City{Session: config.SessionConfig{Provider: "hybrid", RemoteMatch: "-remote-", RemoteExec: tc.remoteExec}}
			params := &agentBuildParams{
				fs:              fakeFS,
				city:            city,
				cityName:        "city",
				cityPath:        cityPath,
				workspace:       &config.Workspace{Name: "city"},
				providers:       map[string]config.ProviderSpec{},
				lookPath:        func(string) (string, error) { return "", fmt.Errorf("not found") },
				beaconTime:      testBeaconTime,
				beadNames:       make(map[string]string),
				sessionProvider: "hybrid",
				stderr:          io.Discard,
			}
			agent := &config.Agent{Name: "dog-remote", PromptTemplate: "prompts/big.template.md", StartCommand: "agent-cli"}
			tp, err := resolveTemplate(params, agent, agent.QualifiedName(), nil)
			if err != nil {
				t.Fatalf("resolveTemplate: %v", err)
			}
			if len(tp.Prompt) < tc.size {
				t.Fatalf("fixture invalid: rendered prompt is %d bytes, want >= %d", len(tp.Prompt), tc.size)
			}
			tp.SessionName = tc.sessionName
			// A start_command agent resolves to prompt_mode=none; the remote pools run argv providers.
			tp.ResolvedProvider = &config.ResolvedProvider{PromptMode: "arg"}

			store := beads.NewMemStore()
			session, err := store.Create(beads.Bead{Title: "session", Type: "session", Metadata: map[string]string{"session_name": tc.sessionName}})
			if err != nil {
				t.Fatal(err)
			}
			prepared, _, err := buildPreparedStart(startCandidate{info: sessiontest.SeedBead(t, session), tp: tp}, city, store)
			if err != nil {
				t.Fatalf("buildPreparedStart: %v", err)
			}
			cfg := prepared.cfg
			if tc.wantArgv {
				if cfg.PromptSuffix != shellquote.Quote(tp.Prompt) {
					t.Fatalf("PromptSuffix = %d bytes, want the whole prompt (%d bytes); Nudge = %d bytes", len(cfg.PromptSuffix), len(tp.Prompt), len(cfg.Nudge))
				}
				if len(cfg.Nudge) >= tc.size {
					t.Fatalf("Nudge = %d bytes: the prompt must not move to the nudge on the exec leg", len(cfg.Nudge))
				}
				return
			}
			if cfg.PromptSuffix != "" || len(cfg.Nudge) < tc.size {
				t.Fatalf("PromptSuffix = %d bytes, Nudge = %d bytes; this leg delivers Nudge, want the nudge fallback", len(cfg.PromptSuffix), len(cfg.Nudge))
			}
		})
	}
}

// gc prime --strict must report what a launch of the template does.
func TestReportPromptDeliveryBudgetHybridExecLeg(t *testing.T) {
	t.Setenv("GC_HYBRID_REMOTE_MATCH", "")
	t.Setenv("GC_HYBRID_REMOTE_EXEC", "")
	cfg := &config.City{Session: config.SessionConfig{Provider: "hybrid", RemoteMatch: "-remote-", RemoteExec: "/s/ssh"}}
	budget, err := reportPromptDeliveryBudget(repeatToBytes("a", maxPromptSuffixRawBytes), &config.Agent{Name: "dog-remote"}, cfg, &config.ResolvedProvider{PromptMode: "arg"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if budget.EffectiveMode != "argv" || budget.OversizedFallback {
		t.Fatalf("budget = %+v, want effective_mode=argv without fallback", budget)
	}
}
