/*
Copyright 2023.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	frrk8sv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/metallb/frr-k8s/internal/reloader"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// statusScenario builds the reloader's status files in dir and reads the
// status back through the shipped pipeline (ReadStatus - the exact
// function the poll calls), mirroring the frr.go fetchStatus wrapper.
func statusScenario(g *WithT, dir string, status, applied, published string) reloader.Status {
	g.Expect(os.WriteFile(filepath.Join(dir, ".status"), []byte(status), 0600)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "applied-revisions"), []byte(applied), 0600)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "frr.conf"), []byte(published), 0600)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "last-error"), []byte(""), 0600)).To(Succeed())
	g.Expect(os.WriteFile(filepath.Join(dir, "running-config"), []byte("running"), 0600)).To(Succeed())
	st, err := reloader.ReadStatus(reloader.Files{
		Status:           filepath.Join(dir, ".status"),
		LastError:        filepath.Join(dir, "last-error"),
		RunningConfig:    filepath.Join(dir, "running-config"),
		AppliedRevisions: filepath.Join(dir, "applied-revisions"),
		PublishedConfig:  filepath.Join(dir, "frr.conf"),
	})
	g.Expect(err).NotTo(HaveOccurred())
	// The poll loop stamps the freshness half; ReadStatus is clock-free.
	st.ProbeTime = time.Now()
	return st
}

// assembleStatus is the status-assembly step of FRRStateReconciler.Reconcile
// (identical fields), extracted here so the serialized status is testable
// without the envtest harness.
func assembleStatus(st reloader.Status) frrk8sv1beta1.FRRNodeStateStatus {
	return frrk8sv1beta1.FRRNodeStateStatus{
		RunningConfig:        cleanPasswords(st.Current),
		LastReloadResult:     cleanPasswords(st.LastReloadResult),
		LastConversionResult: "success",
		AppliedRevisions:     appliedRevisionsFrom(st.AppliedRevisions),
		CurrentProofValid:    st.Valid,
		ProbeTime:            metav1.NewTime(st.ProbeTime),
	}
}

// TestSerializedStatusProof covers the serialized proof semantics the
// alerting bridge depends on: boot, a pending reload, and a failed reload
// can never assert validity; only a successful apply of the exact
// currently published input can.
func TestSerializedStatusProof(t *testing.T) {
	t.Run("boot cannot assert validity", func(t *testing.T) {
		g := NewWithT(t)
		dir := t.TempDir()
		// Boot: no successful reload ever recorded - no advertisement, and
		// the published input (if any) is unstamped.
		st := statusScenario(g, dir,
			"1797000000 success", "",
			"router bgp 64512\n")
		status := assembleStatus(st)
		g.Expect(status.CurrentProofValid).To(BeFalse())
		g.Expect(status.AppliedRevisions).To(BeEmpty())
		// Serialized form omits the absent proof, never asserts it.
		raw, err := json.Marshal(status)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(string(raw)).NotTo(ContainSubstring(`"currentProofValid":true`))
	})

	t.Run("pending reload cannot assert validity even with unchanged identities", func(t *testing.T) {
		g := NewWithT(t)
		dir := t.TempDir()
		// The last successful reload applied stamp 100; a NEW input (stamp
		// 101) is published with identical source identities and .status
		// has not changed yet.
		st := statusScenario(g, dir,
			"1797000000 success",
			"frrk8s-input 100\nfrrk8s-revision openshift-frr-k8s/bgp-vip uid-AAA 3\n",
			"! frrk8s-input 101\n! frrk8s-revision openshift-frr-k8s/bgp-vip uid-AAA 3\nrouter bgp 64512\n")
		status := assembleStatus(st)
		g.Expect(status.CurrentProofValid).To(BeFalse())
		// The historical identity remains as history, but cannot be
		// mistaken for proof: the flag is false.
		g.Expect(status.AppliedRevisions).To(HaveLen(1))
		g.Expect(status.AppliedRevisions[0]).To(Equal(frrk8sv1beta1.AppliedRevisionStatus{
			Namespace: "openshift-frr-k8s", Name: "bgp-vip", UID: "uid-AAA", Generation: 3,
		}))
	})

	t.Run("failed reload cannot assert validity", func(t *testing.T) {
		g := NewWithT(t)
		dir := t.TempDir()
		// A failed reload: .status reports failure, the advertisement keeps
		// the previous stamp, and a newer input is published.
		st := statusScenario(g, dir,
			"1797000030 failure",
			"frrk8s-input 100\nfrrk8s-revision openshift-frr-k8s/bgp-vip uid-AAA 3\n",
			"! frrk8s-input 101\n! frrk8s-revision openshift-frr-k8s/bgp-vip uid-AAA 4\nrouter bgp 64512\n")
		status := assembleStatus(st)
		g.Expect(status.CurrentProofValid).To(BeFalse())
		g.Expect(status.LastReloadResult).NotTo(Equal("success"))
	})

	t.Run("successful exact apply asserts validity", func(t *testing.T) {
		g := NewWithT(t)
		dir := t.TempDir()
		// The applied stamp equals the published stamp: current proof.
		st := statusScenario(g, dir,
			"1797000031 success",
			"frrk8s-input 101\nfrrk8s-revision openshift-frr-k8s/bgp-vip uid-AAA 4\n",
			"! frrk8s-input 101\n! frrk8s-revision openshift-frr-k8s/bgp-vip uid-AAA 4\nrouter bgp 64512\n")
		status := assembleStatus(st)
		g.Expect(status.CurrentProofValid).To(BeTrue())
		g.Expect(status.AppliedRevisions).To(HaveLen(1))
		g.Expect(status.AppliedRevisions[0].Generation).To(Equal(int64(4)))
		// Serialized form asserts the proof.
		raw, err := json.Marshal(status)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(string(raw)).To(ContainSubstring(`"currentProofValid":true`))
		// And round-trips: metav1.Time marshals at second precision, so
		// compare the re-marshalled bytes rather than the structs.
		var back frrk8sv1beta1.FRRNodeStateStatus
		g.Expect(json.Unmarshal(raw, &back)).To(Succeed())
		rawBack, err := json.Marshal(back)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(string(rawBack)).To(Equal(string(raw)))
		g.Expect(back.CurrentProofValid).To(BeTrue())
		g.Expect(back.AppliedRevisions).To(Equal(status.AppliedRevisions))
		g.Expect(back.ProbeTime.Unix()).To(Equal(status.ProbeTime.Unix()))
	})
}

// TestSerializedStatusFreshness covers the bounded proof: when the
// producer goes quiet, the evidence becomes stale (unknown), and a live
// producer keeps it fresh on the heartbeat.
func TestSerializedStatusFreshness(t *testing.T) {
	g := NewWithT(t)
	now := time.Now()

	// A silent writer: the last probe ages past the bounded lifetime and
	// the evidence is no longer trustworthy - even if the last serialized
	// status claimed validity.
	g.Expect(reloader.IsFresh(now.Add(-reloader.MaxProbeAge-time.Second), now)).To(BeFalse())
	// Boot / never probed: never fresh.
	g.Expect(reloader.IsFresh(time.Time{}, now)).To(BeFalse())
	// A live producer: probed within the lifetime.
	g.Expect(reloader.IsFresh(now.Add(-reloader.HeartbeatInterval), now)).To(BeTrue())

	// The heartbeat that keeps a live producer fresh: due immediately at
	// startup, due after the interval, not due before it.
	g.Expect(reloader.HeartbeatDue(time.Time{}, now)).To(BeTrue())
	g.Expect(reloader.HeartbeatDue(now.Add(-reloader.HeartbeatInterval), now)).To(BeTrue())
	g.Expect(reloader.HeartbeatDue(now.Add(-reloader.HeartbeatInterval+time.Second), now)).To(BeFalse())
}

// TestAppliedRevisionsFrom pins the deterministic serialization of the
// identity list: sorted by namespace/name, nil when empty, and complete
// (namespace, name, UID, generation - nothing else).
func TestAppliedRevisionsFrom(t *testing.T) {
	g := NewWithT(t)
	g.Expect(appliedRevisionsFrom(nil)).To(BeNil())
	g.Expect(appliedRevisionsFrom(map[string]reloader.SourceRef{})).To(BeNil())

	in := map[string]reloader.SourceRef{
		"openshift-frr-k8s/metallb-config": {Namespace: "openshift-frr-k8s", Name: "metallb-config", UID: "uid-bbb", Generation: 12},
		"openshift-frr-k8s/bgp-vip":        {Namespace: "openshift-frr-k8s", Name: "bgp-vip", UID: "uid-aaa", Generation: 3},
	}
	out := appliedRevisionsFrom(in)
	g.Expect(out).To(Equal([]frrk8sv1beta1.AppliedRevisionStatus{
		{Namespace: "openshift-frr-k8s", Name: "bgp-vip", UID: "uid-aaa", Generation: 3},
		{Namespace: "openshift-frr-k8s", Name: "metallb-config", UID: "uid-bbb", Generation: 12},
	}))
	// Serialized deterministically: same input, same bytes.
	a, err := json.Marshal(appliedRevisionsFrom(in))
	g.Expect(err).NotTo(HaveOccurred())
	b, err := json.Marshal(appliedRevisionsFrom(in))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(a).To(Equal(b))
}
