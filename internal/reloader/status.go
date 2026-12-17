// SPDX-License-Identifier:Apache-2.0

package reloader

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// Status is the externally visible state of the reload pipeline, read
// from the reloader's shared files plus the published input.
type Status struct {
	UpdateTime       string
	LastReloadResult string
	Current          string
	AppliedRevisions map[string]SourceRef
	Valid            bool
	// ProbeTime is when this status was last verified by the node's
	// status pipeline (set by the poll loop, not by ReadStatus, so the
	// file-level read stays clock-free and harness-testable). It is the
	// freshness half of the bounded proof: readers treat evidence older
	// than MaxProbeAge as unknown, so a silent writer cannot leave a
	// permanently-valid proof behind.
	ProbeTime time.Time
}

// Files names the status inputs, injectable for tests and harnesses.
type Files struct {
	Status           string // .status: "<unix-ts> <success|failure>"
	LastError        string // last-error file
	RunningConfig    string // running-config: what FRR runs now
	AppliedRevisions string // the stamp+identities of the last applied input
	PublishedConfig  string // the currently published reload input
}

// ReadStatus assembles the externally visible status: the diagnostic
// reload result and history from the reloader's files, plus the
// current-proof signal comparing the published input's stamp with the
// stamp of the input the last successful reload consumed. A missing
// status file is an error (the state is unknowable); a missing
// applied-revisions file is the boot state, which simply has no current
// proof.
func ReadStatus(files Files) (Status, error) {
	raw, err := os.ReadFile(files.Status)
	if err != nil {
		return Status{}, fmt.Errorf("failed to read status file: %w", err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) != 2 {
		return Status{}, fmt.Errorf("invalid status file format: %s", string(raw))
	}
	res := Status{UpdateTime: fields[0]}

	lastError, err := os.ReadFile(files.LastError)
	if err != nil && !os.IsNotExist(err) {
		return Status{}, fmt.Errorf("failed to read last error file: %w", err)
	}
	res.LastReloadResult = string(lastError)
	if !strings.Contains(fields[1], "failure") {
		res.LastReloadResult = "success"
	}

	current, err := os.ReadFile(files.RunningConfig)
	if err != nil && !os.IsNotExist(err) {
		return Status{}, fmt.Errorf("failed to read running config file: %w", err)
	}
	res.Current = string(current)

	applied, err := os.ReadFile(files.AppliedRevisions)
	if err != nil && !os.IsNotExist(err) {
		return Status{}, fmt.Errorf("failed to read applied revisions file: %w", err)
	}
	res.AppliedRevisions = ParseHeader(string(applied))
	appliedStamp, appliedOK := ParseInputStamp(string(applied))

	// The published input is rename-published, so the read is always
	// complete. A missing or unstamped published input is the boot state
	// - never current proof.
	published, err := os.ReadFile(files.PublishedConfig)
	if err != nil && !os.IsNotExist(err) {
		return Status{}, fmt.Errorf("failed to read the published config file: %w", err)
	}
	publishedStamp, publishedOK := ParseInputStamp(string(published))
	res.Valid = IsCurrentProof(publishedStamp, publishedOK, appliedStamp, appliedOK)

	return res, nil
}

// ShouldExport reports whether a freshly read status must replace the
// currently exported one. The poll must export whenever anything
// Prometheus-visible changed: the reload timestamp (diagnostics or
// history moved) or the current-proof validity (a new input was
// published, or the applied state caught up). Skipping only when BOTH
// are unchanged closes the gap where a new published input arrives
// before .status changes - the stale valid gauge would otherwise stay
// exported forever.
func ShouldExport(prevUpdateTime, nextUpdateTime string, prevValid, nextValid bool) bool {
	return prevUpdateTime != nextUpdateTime || prevValid != nextValid
}

// ExportOnFetchError is the poll's decision when the status files cannot
// be read: current proof becomes unknowable, so it must be withdrawn
// while the last-known diagnostic status and identities stay exported
// as history. The second return is whether the withdrawal changed the
// exported state (and so must be pushed to the gauges).
func ExportOnFetchError(prevValid bool) (nextValid, changed bool) {
	return false, prevValid
}
