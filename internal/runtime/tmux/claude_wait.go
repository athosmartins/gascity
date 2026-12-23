package tmux

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Claude Code keeps one state file per running process,
// <config dir>/sessions/<pid>.json, whose "status" reads "waiting" while a
// question or a dialog is open, however the screen draws it. The transcript is
// no substitute: it does not carry an AskUserQuestion until it is answered
// (ga-0kr62ou).

const (
	claudeConfigDirEnv  = "CLAUDE_CONFIG_DIR"
	claudeStatusWaiting = "waiting"

	processListTimeout = 5 * time.Second
	// maxAncestors bounds the walk up a process's parents.
	maxAncestors = 64
)

// userHomeDir is replaced by TestMain, so tests never read the developer's own
// Claude state.
var userHomeDir = os.UserHomeDir

// claudeWaiting reports why a Claude Code running under target's pane is
// waiting on its human, or "" when no state file says one is. An error means it
// could not be told.
//
// A Claude with no state file (another agent, an older release, or a config
// directory that is neither session's, this process's nor ~/.claude) reads as
// not waiting; the screen checks are all that cover it.
func (t *Tmux) claudeWaiting(session, target string) (string, error) {
	dirs, err := t.claudeConfigDirs(session)
	if err != nil {
		return "", err
	}
	suspects, err := waitingClaudeProcesses(dirs)
	if err != nil || len(suspects) == 0 {
		return "", err
	}

	out, err := t.GetPanePID(target)
	if err != nil {
		return "", err
	}
	panePID, err := strconv.Atoi(out)
	if err != nil {
		return "", fmt.Errorf("pane process id %q: %w", out, err)
	}
	parents, err := processParents()
	if err != nil {
		return "", err
	}
	if _, ok := parents[panePID]; !ok {
		return "", fmt.Errorf("pane process %d is not in the process list", panePID)
	}
	for pid, reason := range suspects {
		for p, steps := pid, 0; p > 1 && steps < maxAncestors; p, steps = parents[p], steps+1 {
			if p == panePID {
				return reason, nil
			}
		}
	}
	return "", nil
}

// claudeConfigDirs lists the config directories a Claude in session may use:
// the session's CLAUDE_CONFIG_DIR, this process's, and ~/.claude.
func (t *Tmux) claudeConfigDirs(session string) ([]string, error) {
	var dirs []string
	out, err := t.run("show-environment", "-t", sessionTarget(session), claudeConfigDirEnv)
	switch {
	case err == nil:
		if v, ok := strings.CutPrefix(out, claudeConfigDirEnv+"="); ok && v != "" {
			dirs = append(dirs, v)
		}
	case !strings.Contains(err.Error(), "unknown variable"):
		return nil, err
	}
	if v := os.Getenv(claudeConfigDirEnv); v != "" {
		dirs = append(dirs, v)
	}
	home, err := userHomeDir()
	if err != nil {
		return nil, fmt.Errorf("finding the home directory: %w", err)
	}
	return append(dirs, filepath.Join(home, ".claude")), nil
}

// waitingClaudeProcesses maps the pid of each state file that says "waiting",
// or that cannot be read or parsed, to the reason. A directory with no state
// files adds nothing.
func waitingClaudeProcesses(configDirs []string) (map[int]string, error) {
	suspects := map[int]string{}
	for _, dir := range configDirs {
		sessions := filepath.Join(dir, "sessions")
		entries, err := os.ReadDir(sessions)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("listing Claude state files: %w", err)
		}
		for _, entry := range entries {
			name, isJSON := strings.CutSuffix(entry.Name(), ".json")
			pid, err := strconv.Atoi(name)
			if !isJSON || err != nil {
				continue
			}
			data, err := os.ReadFile(filepath.Join(sessions, entry.Name()))
			if errors.Is(err, fs.ErrNotExist) {
				continue // the process exited after the listing
			}
			if err != nil {
				suspects[pid] = "its Claude Code state file cannot be read: " + err.Error()
				continue
			}
			var state struct {
				Status     string `json:"status"`
				WaitingFor string `json:"waitingFor"`
			}
			if err := json.Unmarshal(data, &state); err != nil {
				suspects[pid] = "its Claude Code state file cannot be parsed: " + err.Error()
				continue
			}
			if state.Status == claudeStatusWaiting {
				suspects[pid] = fmt.Sprintf("Claude Code is waiting on the human (%q)", state.WaitingFor)
			}
		}
	}
	return suspects, nil
}

// processParents maps every process id on this host to its parent's.
func processParents() (map[int]int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), processListTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,ppid=").Output()
	if err != nil {
		return nil, fmt.Errorf("listing processes: %w", err)
	}
	parents := map[int]int{}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		pid, pidErr := strconv.Atoi(fields[0])
		ppid, ppidErr := strconv.Atoi(fields[1])
		if pidErr == nil && ppidErr == nil {
			parents[pid] = ppid
		}
	}
	return parents, nil
}
