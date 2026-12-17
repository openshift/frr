// SPDX-License-Identifier:Apache-2.0

package controller

import (
	"testing"

	frrk8sv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/metallb/frr-k8s/internal/reloader"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestSourcesFor pins the identity stamping: each FRRConfiguration
// matching the node contributes its exact object identity (namespace,
// name, UID, generation), the empty set stays nil (boot/empty-config,
// distinct from any revision), and no configuration content is exposed -
// only non-secret identity. The UID is what disambiguates a
// delete-and-recreate that repeats the same generation.
func TestSourcesFor(t *testing.T) {
	g := NewWithT(t)

	g.Expect(sourcesFor(nil)).To(BeNil())
	g.Expect(sourcesFor([]frrk8sv1beta1.FRRConfiguration{})).To(BeNil())

	cfgs := []frrk8sv1beta1.FRRConfiguration{
		{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  "openshift-frr-k8s",
				Name:       "bgp-vip",
				UID:        "uid-AAA",
				Generation: 3,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  "openshift-frr-k8s",
				Name:       "metallb-config",
				UID:        "uid-BBB",
				Generation: 12,
			},
		},
	}
	g.Expect(sourcesFor(cfgs)).To(Equal(map[string]reloader.SourceRef{
		"openshift-frr-k8s/bgp-vip":        {Namespace: "openshift-frr-k8s", Name: "bgp-vip", UID: "uid-AAA", Generation: 3},
		"openshift-frr-k8s/metallb-config": {Namespace: "openshift-frr-k8s", Name: "metallb-config", UID: "uid-BBB", Generation: 12},
	}))

	// A recreated object with the same generation is a different identity.
	recreated := []frrk8sv1beta1.FRRConfiguration{{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "openshift-frr-k8s",
			Name:       "bgp-vip",
			UID:        "uid-NEW",
			Generation: 3,
		},
	}}
	g.Expect(sourcesFor(recreated)["openshift-frr-k8s/bgp-vip"].UID).To(Equal("uid-NEW"))
}
