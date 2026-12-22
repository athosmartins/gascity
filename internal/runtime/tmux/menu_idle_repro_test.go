package tmux

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// ga-0kr62ou: a deferred reminder was typed into the Mayor's open
// AskUserQuestion menu and recorded as the human's answer. The menu paints
// its highlighted option as "❯ 1. <label>", which starts with the ready-prompt
// prefix "❯ ", and a menu waiting for a human shows no "esc to interrupt"
// footer, so WaitForIdle read it as an idle prompt and Provider.Nudge typed
// the reminder (plus Enter) into the free-text option.
//
// These tests use only symbols that exist on the unpatched base, so they fail
// on behaviour, not on compilation.

// menuPaneExecutor serves one fixed pane for every capture-pane call and
// records every tmux command, so a test can assert that nothing was typed.
type menuPaneExecutor struct {
	mu    sync.Mutex
	pane  string
	calls [][]string
}

func (m *menuPaneExecutor) execute(args []string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]string, len(args))
	copy(cp, args)
	m.calls = append(m.calls, cp)
	for _, a := range args {
		if a == "capture-pane" {
			return m.pane, nil
		}
	}
	return "", nil
}

func (m *menuPaneExecutor) executeCtx(_ context.Context, args []string) (string, error) {
	return m.execute(args)
}

// typedKeys reports the recorded tmux commands that would put text or keys
// into the pane.
func (m *menuPaneExecutor) typedKeys() [][]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var typed [][]string
	for _, c := range m.calls {
		for _, a := range c {
			if a == "send-keys" || a == "load-buffer" || a == "paste-buffer" {
				typed = append(typed, c)
				break
			}
		}
	}
	return typed
}

const (
	menuRule = "────────────────────────────────────────────────────────"

	// A real Claude Code AskUserQuestion menu (claude 2.1.302 layout): the
	// last option is always "Chat about this" and the footer is "Enter to
	// select · ↑/↓ to navigate · Esc to cancel".
	askUserQuestionPane = "❯ faca o mockup\n" + menuRule + "\n" +
		" ☐ Direcao\n\nQual direcao seguir para o mockup?\n\n" +
		"❯ 1. A: densa\n     Ganha: tudo a vista. Perde: ruido.\n" +
		"  2. B: limpa\n     Ganha: foco. Perde: mais cliques.\n" +
		"  3. Type something.\n" + menuRule + "\n" +
		"  4. Chat about this\n\n" +
		"Enter to select · ↑/↓ to navigate · Esc to cancel\n"

	// A tool-permission dialog: same cursor glyph, same footer.
	permissionDialogPane = "● Bash(rm -rf build)\n\n" +
		"Do you want to proceed?\n" +
		"❯ 1. Yes\n  2. No, and tell Claude what to do differently\n\n" +
		"Enter to select · ↑/↓ to navigate · Esc to cancel\n"

	// The normal idle prompt, which must keep reading as idle.
	idleClaudePane = "⏺ pronto\n\n" + menuRule + "\n❯ \n" + menuRule + "\n" +
		"  ⏵⏵ bypass permissions on\n"
)

func TestWaitForIdleOpenMenuIsNotIdle(t *testing.T) {
	tests := []struct {
		name     string
		pane     string
		wantIdle bool
	}{
		{"AskUserQuestion menu is not idle", askUserQuestionPane, false},
		{"permission dialog is not idle", permissionDialogPane, false},
		{"plain idle prompt stays idle", idleClaudePane, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tm := &Tmux{cfg: DefaultConfig(), exec: &menuPaneExecutor{pane: tt.pane}}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			err := tm.WaitForIdle(ctx, "mayor", 900*time.Millisecond)

			if tt.wantIdle && err != nil {
				t.Fatalf("WaitForIdle = %v, want nil (idle prompt must still read as idle)", err)
			}
			if !tt.wantIdle && err == nil {
				t.Fatalf("WaitForIdle = nil: an open menu waiting for a human was read as an idle prompt")
			}
			if !tt.wantIdle && !errors.Is(err, ErrIdleTimeout) {
				t.Fatalf("WaitForIdle = %v, want ErrIdleTimeout", err)
			}
		})
	}
}

func TestProviderNudgeDoesNotTypeIntoOpenMenu(t *testing.T) {
	reminder := "<system-reminder>\nYou have a deferred reminder that was queued until a safe boundary:\n\n" +
		"- [mail] You have mail from human\n\nHandle them after this turn.\n</system-reminder>\n"

	tests := []struct {
		name      string
		pane      string
		wantTyped bool
	}{
		{"AskUserQuestion menu", askUserQuestionPane, false},
		{"permission dialog", permissionDialogPane, false},
		{"plain idle prompt is still nudged", idleClaudePane, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fe := &menuPaneExecutor{pane: tt.pane}
			cfg := DefaultConfig()
			cfg.NudgeIdleTimeout = 600 * time.Millisecond // the wait-idle step must not hang the test
			p := &Provider{tm: &Tmux{cfg: cfg, exec: fe}}

			_ = p.Nudge("mayor", runtime.TextContent(reminder))

			typed := fe.typedKeys()
			if tt.wantTyped && len(typed) == 0 {
				t.Fatalf("an idle prompt was not nudged; tmux calls: %v", fe.calls)
			}
			if !tt.wantTyped && len(typed) > 0 {
				var sb strings.Builder
				for _, c := range typed {
					sb.WriteString(strings.Join(c, " "))
					sb.WriteString("\n")
				}
				t.Fatalf("the reminder was typed into an open menu (it becomes the human's answer):\n%s", sb.String())
			}
		})
	}
}
