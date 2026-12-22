package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

// ga-z1drlu7, controller side. A default-probe pool is counted in-process
// (defaultScaleCheckCountsAndDemand), not by the generated count form, so the
// disk floor has to be applied here too: otherwise the controller keeps starting
// sessions for a story the worker's query then refuses to hand out. It runs the
// same shell stage as that query, so "held" has one definition.

const demandDiskHoldTimeout = 10 * time.Second

// demandDiskHoldFunc returns the rows the pool may count out of the rows given.
type demandDiskHoldFunc func([]beads.Bead) []beads.Bead

// newDemandDiskHold builds the hold for one city. A city without the disk lib
// has no hold. A stage that cannot be run or read counts every row (fail open,
// as for an unreadable disk) and says so on stderr.
func newDemandDiskHold(cityPath string, stderr io.Writer) demandDiskHoldFunc {
	return func(rows []beads.Bead) []beads.Bead {
		if len(rows) == 0 {
			return rows
		}
		lib := os.Getenv("DISK_HEADROOM_LIB")
		if lib == "" {
			lib = filepath.Join(cityPath, "packs", "town-deltas", "assets", "scripts", "disk-headroom-lib.sh")
		}
		// absent -> no hold, silently; any other stat failure falls through to
		// the stage, which warns that it could not read the disk.
		if _, err := os.Stat(lib); errors.Is(err, fs.ErrNotExist) {
			return rows
		}
		failOpen := func(err error) []beads.Bead {
			fmt.Fprintf(stderr, "disk-hold WARN: demand not filtered: %v (fail-open)\n", err) //nolint:errcheck
			return rows
		}
		payload, err := json.Marshal(rows)
		if err != nil {
			return failOpen(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), demandDiskHoldTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", config.DiskHoldFilterScript())
		cmd.Env = append(os.Environ(), "GC_CITY_PATH="+cityPath, "DISK_HEADROOM_LIB="+lib, "target=controller")
		cmd.Stdin = bytes.NewReader(payload)
		cmd.WaitDelay = time.Second
		var out, errOut strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errOut
		if err := cmd.Run(); err != nil {
			return failOpen(err)
		}
		if errOut.Len() > 0 {
			fmt.Fprint(stderr, errOut.String()) //nolint:errcheck
		}
		var kept []struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(out.String()), &kept); err != nil {
			return failOpen(fmt.Errorf("unreadable answer: %w", err))
		}
		ids := make(map[string]bool, len(kept))
		for _, k := range kept {
			ids[k.ID] = true
		}
		var served []beads.Bead
		for _, b := range rows {
			if ids[b.ID] {
				served = append(served, b)
			}
		}
		return served
	}
}

// holdDemandRows applies hold to the rows of every template whose work query is
// the default one. A template with its own work_query owns what it serves, so
// its demand is left alone.
func holdDemandRows(cfg *config.City, byTemplate map[string][]beads.Bead, hold demandDiskHoldFunc) {
	if cfg == nil || hold == nil {
		return
	}
	var eligible []string
	var rows []beads.Bead
	for _, template := range sortedStringSet(templateKeys(byTemplate)) {
		agent := findAgentByTemplate(cfg, template)
		if agent == nil || agent.WorkQuery != "" {
			continue
		}
		eligible = append(eligible, template)
		rows = append(rows, byTemplate[template]...)
	}
	if len(rows) == 0 {
		return
	}
	served := make(map[string]bool, len(rows))
	for _, b := range hold(rows) {
		served[b.ID] = true
	}
	for _, template := range eligible {
		var kept []beads.Bead
		for _, b := range byTemplate[template] {
			if served[b.ID] {
				kept = append(kept, b)
			}
		}
		byTemplate[template] = kept
	}
}

func templateKeys(byTemplate map[string][]beads.Bead) map[string]struct{} {
	keys := make(map[string]struct{}, len(byTemplate))
	for template := range byTemplate {
		keys[template] = struct{}{}
	}
	return keys
}
