// SPDX-License-Identifier:Apache-2.0

package reloader

import (
	"testing"

	. "github.com/onsi/gomega"
)

func TestHeaderRoundTrip(t *testing.T) {
	g := NewWithT(t)
	in := map[string]SourceRef{
		"openshift-frr-k8s/bgp-vip":     {Namespace: "openshift-frr-k8s", Name: "bgp-vip", UID: "uid-aaa", Generation: 3},
		"openshift-frr-k8s/metallb-cfg": {Namespace: "openshift-frr-k8s", Name: "metallb-cfg", UID: "uid-bbb", Generation: 12},
	}
	header := FormatHeader(in)
	// Sorted, stable, one identity line per source.
	g.Expect(header).To(Equal(
		"! frrk8s-revision openshift-frr-k8s/bgp-vip uid-aaa 3\n" +
			"! frrk8s-revision openshift-frr-k8s/metallb-cfg uid-bbb 12\n"))
	// The applied-revisions file strips the comment marker; parse accepts both.
	g.Expect(ParseHeader(header)).To(Equal(in))
	g.Expect(ParseHeader("! frrk8s-revision openshift-frr-k8s/bgp-vip uid-aaa 3\n")).To(Equal(
		map[string]SourceRef{"openshift-frr-k8s/bgp-vip": {Namespace: "openshift-frr-k8s", Name: "bgp-vip", UID: "uid-aaa", Generation: 3}}))
}

func TestParseHeaderEmbeddedInConfig(t *testing.T) {
	g := NewWithT(t)
	// The header lives inside a real FRR config; parsing must skip all
	// other lines, comment or not.
	config := "! frrk8s-revision openshift-frr-k8s/bgp-vip uid-aaa 3\n" +
		"!\n" +
		"frr version 10.4.3\n" +
		"router bgp 64512\n" +
		" neighbor 192.168.111.1 remote-as 64513\n" +
		"!\n"
	g.Expect(ParseHeader(config)).To(Equal(
		map[string]SourceRef{"openshift-frr-k8s/bgp-vip": {Namespace: "openshift-frr-k8s", Name: "bgp-vip", UID: "uid-aaa", Generation: 3}}))
}

func TestParseHeaderBootAndMalformed(t *testing.T) {
	g := NewWithT(t)
	// Boot state: no identity lines parse to nil, distinct from every
	// revision, so a missing or unstamped file can never be confused
	// with an applied revision.
	g.Expect(ParseHeader("")).To(BeNil())
	g.Expect(ParseHeader("frr version 10.4.3\nrouter bgp 64512\n")).To(BeNil())
	// Torn or malformed lines are skipped, not fatal.
	g.Expect(ParseHeader("! frrk8s-revision broken\n! frrk8s-revision openshift-frr-k8s/bgp-vip uid-aaa notanumber\n" +
		"! frrk8s-revision openshift-frr-k8s/bgp-vip uid-aaa 3\n")).To(Equal(
		map[string]SourceRef{"openshift-frr-k8s/bgp-vip": {Namespace: "openshift-frr-k8s", Name: "bgp-vip", UID: "uid-aaa", Generation: 3}}))
	// Recreation: same generation, different UID stays a distinct identity.
	g.Expect(ParseHeader("! frrk8s-revision openshift-frr-k8s/bgp-vip uid-NEW 3\n")).To(Equal(
		map[string]SourceRef{"openshift-frr-k8s/bgp-vip": {Namespace: "openshift-frr-k8s", Name: "bgp-vip", UID: "uid-NEW", Generation: 3}}))
}

func TestInputStampRoundTrip(t *testing.T) {
	g := NewWithT(t)
	stamped := FormatInputStamp(1797437250056) + FormatHeader(map[string]SourceRef{
		"openshift-frr-k8s/bgp-vip": {Namespace: "openshift-frr-k8s", Name: "bgp-vip", UID: "uid-AAA", Generation: 3},
	}) + "router bgp 64512\n"
	stamp, ok := ParseInputStamp(stamped)
	g.Expect(ok).To(BeTrue())
	g.Expect(stamp).To(Equal(int64(1797437250056)))
	// Boot state: no stamp line parses as absent.
	stamp, ok = ParseInputStamp("frr version 10.4.3\nrouter bgp 64512\n")
	g.Expect(ok).To(BeFalse())
	g.Expect(stamp).To(Equal(int64(0)))
	// Malformed stamps never satisfy current proof.
	_, ok = ParseInputStamp("! frrk8s-input notanumber\n")
	g.Expect(ok).To(BeFalse())
}

func TestIsCurrentProof(t *testing.T) {
	g := NewWithT(t)
	// Exact stamp equality is the only current proof.
	g.Expect(IsCurrentProof(100, true, 100, true)).To(BeTrue())
	// Pending/failed/interrupted apply: the published input moved on
	// (even when identities are unchanged), the applied one did not.
	g.Expect(IsCurrentProof(101, true, 100, true)).To(BeFalse())
	// No applied stamp yet (boot, or never successfully applied).
	g.Expect(IsCurrentProof(100, true, 0, false)).To(BeFalse())
	// No published stamp (boot config, controller never published).
	g.Expect(IsCurrentProof(0, false, 100, true)).To(BeFalse())
	g.Expect(IsCurrentProof(0, false, 0, false)).To(BeFalse())
}
