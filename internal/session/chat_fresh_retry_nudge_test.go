package session

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
)

// resumeDeathProvider kills the first Start after arming the way a dead resume
// does: either Start reports the death, or it succeeds and the process is gone.
type resumeDeathProvider struct {
	*runtime.Fake
	armed      bool
	afterStart bool
}

func (p *resumeDeathProvider) Start(ctx context.Context, name string, cfg runtime.Config) error {
	if err := p.Fake.Start(ctx, name, cfg); err != nil || !p.armed {
		return err
	}
	p.armed = false
	if err := p.Stop(name); err != nil {
		return err
	}
	if p.afterStart {
		return nil
	}
	return fmt.Errorf("%w: session %q", runtime.ErrSessionDiedDuringStartup, name)
}

// A resume that dies is retried as a NEW conversation, so the nudge written for
// the resumed one ("the prompt is already here") must not be what it receives.
func TestResumeThatDiesRetriesWithTheFreshStartNudge(t *testing.T) {
	const notice, full = "resumed: prompt not resent", "the whole startup prompt"
	entries := map[string]func(*Manager, context.Context, string, string, runtime.Config) error{
		"Start":            (*Manager).Start,
		"StartRuntimeOnly": (*Manager).StartRuntimeOnly,
	}
	for _, tc := range []struct {
		name       string
		afterStart bool
		freshNudge string
		want       string
	}{
		{name: "died during startup", freshNudge: full, want: full},
		{name: "died right after start", afterStart: true, freshNudge: full, want: full},
		{name: "no fresh-start nudge keeps the nudge", want: notice},
	} {
		for entry, start := range entries {
			t.Run(tc.name+"/"+entry, func(t *testing.T) {
				base := runtime.NewFake()
				sp := &resumeDeathProvider{Fake: base, afterStart: tc.afterStart}
				mgr := NewManagerWithOptions(beads.NewMemStore(), sp, WithStaleKeyDetectionWaiter(immediateStaleKeyDetectionWaiter))
				info, err := mgr.CreateSession(context.Background(), CreateOptions{Template: "worker", Command: "claude", WorkDir: "/tmp", Provider: "claude", Resume: ProviderResume{
					ResumeFlag:    "--resume",
					SessionIDFlag: "--session-id",
				}, ExtraMeta: map[string]string{"session_origin": "manual"}})
				if err != nil {
					t.Fatalf("Create: %v", err)
				}
				if err := mgr.Suspend(info.ID); err != nil {
					t.Fatalf("Suspend: %v", err)
				}
				sp.armed = true
				before := len(base.Calls)

				resume := "claude --resume " + info.SessionKey
				cfg := runtime.Config{Command: resume, WorkDir: "/tmp", Nudge: notice, FreshStartNudge: tc.freshNudge}
				if err := start(mgr, context.Background(), info.ID, resume, cfg); err != nil {
					t.Fatalf("%s: %v", entry, err)
				}

				var starts []runtime.Config
				for _, c := range base.Calls[before:] {
					if c.Method == "Start" {
						starts = append(starts, c.Config)
					}
				}
				if len(starts) != 2 {
					t.Fatalf("starts = %d, want the resume and one fresh retry", len(starts))
				}
				if starts[0].Nudge != notice {
					t.Errorf("resume Nudge = %q, want %q", starts[0].Nudge, notice)
				}
				if strings.Contains(starts[1].Command, "--resume") {
					t.Errorf("retry Command = %q, want a new conversation", starts[1].Command)
				}
				if starts[1].Nudge != tc.want {
					t.Errorf("retry Nudge = %q, want %q", starts[1].Nudge, tc.want)
				}
			})
		}
	}
}
