package tmux

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// ga-0kr62ou: cases beyond the locked reproduction in menu_idle_repro_test.go.

func TestPaneShowsOpenMenu(t *testing.T) {
	later := strings.Repeat("⏺ later output line\n", openMenuObservationLines+5)
	tests := []struct {
		name string
		pane string
		want bool
	}{
		{"AskUserQuestion menu", askUserQuestionPane, true},
		{"permission dialog", permissionDialogPane, true},
		{"footer only", "x\nEnter to select · Esc to cancel\n", true},
		{"footer with NBSP indent", "x\n\u00a0\u00a0Enter to select · ↑/↓ to navigate\n", true},
		{"chat option only", "  4. Chat about this\n", true},
		{"chat option under the cursor", "❯ 4. Chat about this\n", true},
		{"idle prompt", idleClaudePane, false},
		{"empty", "", false},
		{"agent prose quoting the footer", "⏺ the footer reads Enter to select · Esc to cancel, so it is a menu\n❯ \n", false},
		{"agent prose quoting the option", "⏺ the last option is 4. Chat about this\n❯ \n", false},
		{"menu long gone into scrollback", askUserQuestionPane + later + "❯ \n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := paneShowsOpenMenu(strings.Split(tt.pane, "\n")); got != tt.want {
				t.Errorf("paneShowsOpenMenu = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestProviderNudgeDefersWithSentinelOnOpenMenu(t *testing.T) {
	fe := &menuPaneExecutor{pane: askUserQuestionPane}
	cfg := DefaultConfig()
	cfg.NudgeIdleTimeout = 600 * time.Millisecond
	p := &Provider{tm: &Tmux{cfg: cfg, exec: fe}}

	err := p.Nudge("mayor", runtime.TextContent("reminder"))

	if !errors.Is(err, runtime.ErrNudgeDeferred) {
		t.Fatalf("Nudge = %v, want runtime.ErrNudgeDeferred so the poller keeps the reminder queued", err)
	}
	if typed := fe.typedKeys(); len(typed) != 0 {
		t.Fatalf("typed into the menu: %v", typed)
	}
}

// The immediate path is what wait-idle delivery ends in, so it is no override:
// text typed into an open menu is the human's answer, whoever sends it.
func TestProviderNudgeNowRefusesAnOpenMenu(t *testing.T) {
	fe := &menuPaneExecutor{pane: askUserQuestionPane}
	p := &Provider{tm: &Tmux{cfg: DefaultConfig(), exec: fe}}

	err := p.NudgeNow("mayor", runtime.TextContent("reminder"))

	if !errors.Is(err, runtime.ErrNudgeDeferred) {
		t.Fatalf("NudgeNow = %v, want runtime.ErrNudgeDeferred", err)
	}
	if typed := fe.typedKeys(); len(typed) != 0 {
		t.Fatalf("typed into the menu: %v", typed)
	}
}
