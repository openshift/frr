// SPDX-License-Identifier:Apache-2.0

package reloader

import (
	"os"
	"path/filepath"
	"testing"

	. "github.com/onsi/gomega"
)

// writeScenario builds a status-file set in dir from the given pieces and
// returns the Files pointing at them.
func writeScenario(g *WithT, dir string, status string, applied string, published string) Files {
	g.Expect(os.WriteFile(filepath.Join(dir, ".status"), []byte(status), 0600)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "applied-revisions"), []byte(applied), 0600)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "frr.conf"), []byte(published), 0600)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "last-error"), []byte(""), 0600)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "running-config"), []byte("running"), 0600)).To(Succeed())
	return Files{
		Status:           filepath.Join(dir, ".status"),
		LastError:        filepath.Join(dir, "last-error"),
		RunningConfig:    filepath.Join(dir, "running-config"),
		AppliedRevisions: filepath.Join(dir, "applied-revisions"),
		PublishedConfig:  filepath.Join(dir, "frr.conf"),
	}
}

func TestReadStatusNewInputUnchangedStatus(t *testing.T) {
	g := NewWithT(t)
	// THE GAP: a new input is published (new stamp) but no reload has run,
	// so .status is unchanged. The exported state must show Valid=false so
	// the already-exported valid gauge gets withdrawn on this poll.
	files := writeScenario(g, t.TempDir(),
		"1797000000 success", // .status: the previous reload, unchanged
		"frrk8s-input 100\nfrrk8s-revision openshift-frr-k8s/bgp-vip uid-AAA 3\n",                       // last applied stamp 100
		"! frrk8s-input 101\n! frrk8s-revision openshift-frr-k8s/bgp-vip uid-AAA 3\nrouter bgp 64512\n", // new publish, stamp 101
	)
	st, err := ReadStatus(files)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(st.UpdateTime).To(Equal("1797000000"))
	g.Expect(st.LastReloadResult).To(Equal("success"))
	g.Expect(st.Valid).To(BeFalse(), "a new published input with the old apply recorded must withdraw current proof")
	g.Expect(ShouldExport("1797000000", st.UpdateTime, true, st.Valid)).To(BeTrue(),
		"the poll must not skip the export just because .status is unchanged")
}

func TestReadStatusMatchingApplyRestores(t *testing.T) {
	g := NewWithT(t)
	// A matching successful apply: .status advanced and the applied stamp
	// equals the published stamp - current proof restored.
	files := writeScenario(g, t.TempDir(),
		"1797000031 success",
		"frrk8s-input 101\nfrrk8s-revision openshift-frr-k8s/bgp-vip uid-AAA 4\n",
		"! frrk8s-input 101\n! frrk8s-revision openshift-frr-k8s/bgp-vip uid-AAA 4\nrouter bgp 64512\n",
	)
	st, err := ReadStatus(files)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(st.Valid).To(BeTrue())
	g.Expect(st.AppliedRevisions).To(HaveKeyWithValue("openshift-frr-k8s/bgp-vip",
		SourceRef{Namespace: "openshift-frr-k8s", Name: "bgp-vip", UID: "uid-AAA", Generation: 4}))
	g.Expect(ShouldExport("1797000000", st.UpdateTime, false, st.Valid)).To(BeTrue())
}

func TestReadStatusReadErrorWithdraws(t *testing.T) {
	g := NewWithT(t)
	// A status-read error makes the state unknowable: the fetch fails and
	// the poll must withdraw current proof while keeping history.
	dir := t.TempDir()
	files := writeScenario(g, dir, "1797000000 success",
		"frrk8s-input 100\n",
		"! frrk8s-input 100\nrouter bgp 64512\n")
	// Replace the applied-revisions file with an unreadable directory.
	g.Expect(os.Remove(files.AppliedRevisions)).To(Succeed())
	g.Expect(os.Mkdir(files.AppliedRevisions, 0600)).To(Succeed())
	_, err := ReadStatus(files)
	g.Expect(err).To(HaveOccurred())
	// The poll's error decision: withdraw, and the withdrawal is a change
	// that must reach the gauges.
	next, changed := ExportOnFetchError(true)
	g.Expect(next).To(BeFalse())
	g.Expect(changed).To(BeTrue())
	// Already-withdrawn proof needs no further notification.
	next, changed = ExportOnFetchError(false)
	g.Expect(next).To(BeFalse())
	g.Expect(changed).To(BeFalse())
}

func TestReadStatusBoot(t *testing.T) {
	g := NewWithT(t)
	// Boot: no published input and no advertisement - no proof, and the
	// poll's export only matters when something is visible.
	dir := t.TempDir()
	g.Expect(os.WriteFile(filepath.Join(dir, ".status"), []byte("1797000000 success"), 0600)).To(Succeed())
	files := Files{
		Status:           filepath.Join(dir, ".status"),
		LastError:        filepath.Join(dir, "last-error"),
		RunningConfig:    filepath.Join(dir, "running-config"),
		AppliedRevisions: filepath.Join(dir, "applied-revisions"),
		PublishedConfig:  filepath.Join(dir, "frr.conf"),
	}
	st, err := ReadStatus(files)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(st.Valid).To(BeFalse())
	g.Expect(st.AppliedRevisions).To(BeNil())
}

// TestReadStatusFromEnv exercises the shipped status-to-metric path
// against real harness files. It runs only when POLL_STATUS_DIR is set
// (set by cmd/reloader/test_reloader.sh), so plain `go test` skips it.
func TestReadStatusFromEnv(t *testing.T) {
	dir := os.Getenv("POLL_STATUS_DIR")
	if dir == "" {
		t.Skip("POLL_STATUS_DIR not set")
	}
	g := NewWithT(t)
	files := Files{
		Status:           filepath.Join(dir, ".status"),
		LastError:        filepath.Join(dir, "last-error"),
		RunningConfig:    filepath.Join(dir, "running-config"),
		AppliedRevisions: filepath.Join(dir, "applied-revisions"),
		PublishedConfig:  filepath.Join(dir, "frr.conf"),
	}
	st, err := ReadStatus(files)
	switch want := os.Getenv("POLL_STATUS_EXPECT"); want {
	case "invalid":
		// A new input with the old apply recorded: the poll must see
		// this and withdraw the exported valid gauge.
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(st.Valid).To(BeFalse(), "current proof must be withdrawn")
	case "valid":
		// A matching successful apply: the poll must see current proof
		// restored.
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(st.Valid).To(BeTrue(), "current proof must be restored")
	case "error":
		// A status-read error: the fetch fails, and the poll's
		// ExportOnFetchError decision (withdraw, notify once) is what
		// reaches the gauges.
		g.Expect(err).To(HaveOccurred(), "a broken status file must fail the read")
		next, changed := ExportOnFetchError(true)
		g.Expect(next).To(BeFalse())
		g.Expect(changed).To(BeTrue())
	default:
		t.Fatalf("POLL_STATUS_EXPECT unset or unknown: %q", want)
	}
}
