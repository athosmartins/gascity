package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// ga-0kr62ou, second occurrence (2026-12-23): with the first fix live, a queued
// reminder was again typed into an open AskUserQuestion. Claude Code 2.1.353+
// no longer draws "Chat about this" or a footer starting "Enter to select", so
// the screen guard saw nothing.
//
// The panes under testdata/ga-0kr62ou were captured from throwaway sessions at
// the Mayor's size (61x20), with made-up question text.
//
// These tests use only symbols that exist on the unpatched base, so they fail
// on behaviour, not on compilation.

var capturedMenuPanes = []string{
	"menu-1q.txt",
	"menu-4q-first-tab.txt",
	"menu-4q-submit-tab.txt",
	"menu-4q-other-focused.txt",
	"menu-4q-other-typed.txt",
}

func capturedPane(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "ga-0kr62ou", name))
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	return string(b)
}

func TestPaneShowsOpenMenuOnCapturedPanes(t *testing.T) {
	for _, name := range capturedMenuPanes {
		t.Run(name, func(t *testing.T) {
			if !paneShowsOpenMenu(strings.Split(capturedPane(t, name), "\n")) {
				t.Error("open menu not detected")
			}
		})
	}
	for name, pane := range map[string]string{
		"captured idle screen": capturedPane(t, "idle.txt"),
		"prose quoting the footer above the input box": "⏺ the footer is ←/→ to switch · enter to select · esc to cancel\n" +
			menuRule + "\n❯ \n" + menuRule + "\n  statusline\n  ⏵⏵ accept edits on\n",
	} {
		t.Run(name, func(t *testing.T) {
			if paneShowsOpenMenu(strings.Split(pane, "\n")) {
				t.Error("idle screen read as an open menu")
			}
		})
	}
	t.Run("footer wrapped by a narrow pane", func(t *testing.T) {
		if !paneShowsOpenMenu([]string{"  ❯ 1. a", "", "  ←/→ to switch · enter to select · esc to", "  cancel", ""}) {
			t.Error("wrapped footer not detected")
		}
	})
}

func TestProviderTypesNothingIntoCapturedMenus(t *testing.T) {
	for _, name := range capturedMenuPanes {
		for _, path := range []string{"Nudge", "NudgeNow"} {
			t.Run(path+"/"+name, func(t *testing.T) {
				t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
				fe := &menuPaneExecutor{pane: capturedPane(t, name)}
				cfg := DefaultConfig()
				cfg.NudgeIdleTimeout = 600 * time.Millisecond
				p := &Provider{tm: &Tmux{cfg: cfg, exec: fe}}
				nudge := p.Nudge
				if path == "NudgeNow" {
					nudge = p.NudgeNow
				}

				err := nudge("mayor", runtime.TextContent("reminder"))

				if typed := fe.typedKeys(); len(typed) != 0 {
					t.Fatalf("typed into the menu: %v", typed)
				}
				if !errors.Is(err, runtime.ErrNudgeDeferred) || !errors.Is(err, runtime.ErrPendingInteraction) {
					t.Fatalf("err = %v, want ErrNudgeDeferred and ErrPendingInteraction so the caller keeps it queued", err)
				}
			})
		}
	}
}

// panePIDExecutor is menuPaneExecutor that also answers the pane's process id.
type panePIDExecutor struct {
	menuPaneExecutor
	panePID int
}

func (e *panePIDExecutor) execute(args []string) (string, error) {
	out, err := e.menuPaneExecutor.execute(args)
	for _, a := range args {
		if a == "#{pane_pid}" {
			return strconv.Itoa(e.panePID), nil
		}
	}
	return out, err
}

func (e *panePIDExecutor) executeCtx(_ context.Context, args []string) (string, error) {
	return e.execute(args)
}

// claudeStateDir points CLAUDE_CONFIG_DIR at a directory holding one Claude Code
// per-process state file, for process pid.
func claudeStateDir(t *testing.T, pid int, content string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sessions", strconv.Itoa(pid)+".json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The screen in these cases shows nothing the guard knows, as after a TUI
// redesign: only Claude Code's own state says a question is open.
func TestProviderTypesNothingWhileClaudeWaitsOnTheHuman(t *testing.T) {
	const waiting = `{"status":"waiting","waitingFor":"input needed"}`
	tests := []struct {
		name    string
		panePID int
		state   string
	}{
		{"pane process is claude", os.Getpid(), waiting},
		{"claude is a child of the pane shell", os.Getppid(), waiting},
		{"state file cannot be parsed", os.Getpid(), `{"status":"wai`},
	}
	for _, tt := range tests {
		for _, path := range []string{"Nudge", "NudgeNow"} {
			t.Run(path+"/"+tt.name, func(t *testing.T) {
				claudeStateDir(t, os.Getpid(), tt.state)
				fe := &panePIDExecutor{menuPaneExecutor: menuPaneExecutor{pane: idleClaudePane}, panePID: tt.panePID}
				cfg := DefaultConfig()
				cfg.NudgeIdleTimeout = 600 * time.Millisecond
				p := &Provider{tm: &Tmux{cfg: cfg, exec: fe}}
				nudge := p.Nudge
				if path == "NudgeNow" {
					nudge = p.NudgeNow
				}

				err := nudge("mayor", runtime.TextContent("reminder"))

				if typed := fe.typedKeys(); len(typed) != 0 {
					t.Fatalf("typed while a question was open: %v", typed)
				}
				if !errors.Is(err, runtime.ErrNudgeDeferred) || !errors.Is(err, runtime.ErrPendingInteraction) {
					t.Fatalf("err = %v, want ErrNudgeDeferred and ErrPendingInteraction", err)
				}
			})
		}
	}
}

func TestProviderStillTypesWhenClaudeIsNotWaiting(t *testing.T) {
	for _, status := range []string{"idle", "busy", "shell"} {
		t.Run(status, func(t *testing.T) {
			claudeStateDir(t, os.Getpid(), `{"status":"`+status+`"}`)
			fe := &panePIDExecutor{menuPaneExecutor: menuPaneExecutor{pane: idleClaudePane}, panePID: os.Getpid()}
			p := &Provider{tm: &Tmux{cfg: DefaultConfig(), exec: fe}}

			if err := p.NudgeNow("mayor", runtime.TextContent("reminder")); err != nil {
				t.Fatalf("NudgeNow = %v, want nil", err)
			}
			if len(fe.typedKeys()) == 0 {
				t.Fatal("NudgeNow typed nothing")
			}
		})
	}
}
