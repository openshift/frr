// SPDX-License-Identifier:Apache-2.0

// Package reloader defines the revision identity bound into the FRR
// reload input and shared with the frr reloader sidecar.
//
// The revision of each source FRRConfiguration is (namespace, name, UID,
// generation). The UID disambiguates delete-and-recreate with the same
// name and generation; the generation identifies the spec revision within
// one object's life. Together they uniquely identify the peer intent that
// produced a given config.
//
// The identity travels INSIDE the single reload input file as FRR comment
// lines (one per source), so the config and its revisions are one
// atomically published unit - the reloader snapshots that file once and
// feeds the same immutable copy to both the syntax check and the reload.
// No second coordination layer exists, and no configuration content is
// exposed beyond these non-secret identity lines.
package reloader

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// RevisionHeaderPrefix marks the identity lines inside the reload input
// (FRR comments, ignored by FRR and by frr-reload.py).
const RevisionHeaderPrefix = "! frrk8s-revision "

// SourceRef identifies the exact FRRConfiguration object revision whose
// peer intent contributed to a reload input.
type SourceRef struct {
	Namespace  string
	Name       string
	UID        string
	Generation int64
}

// Key is the map key used for a source: namespace/name.
func (s SourceRef) Key() string {
	return s.Namespace + "/" + s.Name
}

// FormatHeader renders the identity lines embedded at the top of the
// reload input. Sources are sorted by key so the same set of revisions
// always produces byte-identical headers.
func FormatHeader(sources map[string]SourceRef) string {
	if len(sources) == 0 {
		return ""
	}
	keys := make([]string, 0, len(sources))
	for key := range sources {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, key := range keys {
		s := sources[key]
		fmt.Fprintf(&b, "%s%s %s %d\n", RevisionHeaderPrefix, s.Key(), s.UID, s.Generation)
	}
	return b.String()
}

// ParseHeader reads identity lines (with or without the FRR comment
// prefix) from a reload input or an applied-revisions file. Malformed
// lines are skipped rather than failing the whole parse: a torn write
// must not make the node's state unreadable. A nil map is returned when
// nothing parses (the boot state, before any revision-stamped reload).
func ParseHeader(content string) map[string]SourceRef {
	sources := map[string]SourceRef{}
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "! ")
		if !strings.HasPrefix(line, strings.TrimPrefix(RevisionHeaderPrefix, "! ")) {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, strings.TrimPrefix(RevisionHeaderPrefix, "! ")))
		if len(fields) != 3 {
			continue
		}
		generation, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || generation < 0 {
			continue
		}
		ns, name, ok := strings.Cut(fields[0], "/")
		if !ok || name == "" || ns == "" {
			continue
		}
		sources[ns+"/"+name] = SourceRef{Namespace: ns, Name: name, UID: fields[1], Generation: generation}
	}
	if len(sources) == 0 {
		return nil
	}
	return sources
}

// InputStampPrefix marks the line identifying the exact published input
// inside the reload file. The writer stamps every publish (a nanosecond
// timestamp: unique per publish, monotonic in practice, and restart-safe
// unlike an in-memory counter); the reloader records the stamp of the
// snapshot it successfully applied. Current proof exists only while the
// applied stamp equals the published stamp, so ANY new publish - even one
// that leaves every source identity unchanged - withdraws current proof
// until that exact input is applied.
const InputStampPrefix = "! frrk8s-input "

// FormatInputStamp renders the input identity line embedded at the top of
// the reload input.
func FormatInputStamp(stamp int64) string {
	return fmt.Sprintf("%s%d\n", InputStampPrefix, stamp)
}

// ParseInputStamp extracts the input stamp from a reload input or an
// applied-revisions file. The second return is false when no stamp is
// present (the boot state, before any controller publish).
func ParseInputStamp(content string) (int64, bool) {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "! ")
		if after, ok := strings.CutPrefix(line, strings.TrimPrefix(InputStampPrefix, "! ")); ok {
			stamp, err := strconv.ParseInt(strings.TrimSpace(after), 10, 64)
			if err == nil && stamp >= 0 {
				return stamp, true
			}
		}
	}
	return 0, false
}

// IsCurrentProof reports whether the applied state may be treated as
// proof that FRR runs the current published configuration. It is false
// during a pending, failed, interrupted or restarted apply - and also
// whenever the published input is unstamped (boot) or differs from the
// applied one in ANY way, including publishes that leave every source
// identity unchanged. Only exact equality of the stamps of the published
// input and the last successfully applied snapshot is current proof.
func IsCurrentProof(published int64, publishedOK bool, applied int64, appliedOK bool) bool {
	return publishedOK && appliedOK && published == applied
}

// Heartbeat bounds the status-publication rate in steady state and gives
// the freshness proof its lifetime: the node's FRRNodeState carries a
// ProbeTime that refreshes at most this often (and on every status
// change), so a reader can treat evidence older than a few intervals as
// unknown - a silent writer never leaves a permanently-valid proof.
const (
	HeartbeatInterval = 60 * time.Second
	// MaxProbeAge is the reader-side contract for how old ProbeTime may
	// be before the evidence is considered stale (unknown, not invalid).
	MaxProbeAge = 5 * HeartbeatInterval
)

// HeartbeatDue reports whether a fresh-evidence publish is due: the last
// publish is older than HeartbeatInterval (or has never happened).
func HeartbeatDue(last, now time.Time) bool {
	return last.IsZero() || now.Sub(last) >= HeartbeatInterval
}

// IsFresh reports whether status evidence probed at the given time is
// still trustworthy at 'now'. Readers (alerting) use this to treat a
// silent writer as unknown once the bounded lifetime expires.
func IsFresh(probe, now time.Time) bool {
	if probe.IsZero() {
		return false
	}
	return now.Sub(probe) < MaxProbeAge
}
