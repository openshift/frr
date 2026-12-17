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

package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// FRRNodeStateSpec defines the desired state of FRRNodeState.
type FRRNodeStateSpec struct {
}

// AppliedRevisionStatus identifies the exact FRRConfiguration object
// revision whose configuration the last successful reload applied. The
// contents are non-secret by construction: namespace, name, object UID
// and generation only. The UID disambiguates delete-and-recreate with
// the same name and generation; the generation identifies the spec
// revision within one object's life.
type AppliedRevisionStatus struct {
	// Namespace of the FRRConfiguration that contributed to the applied configuration.
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// Name of the FRRConfiguration that contributed to the applied configuration.
	Name string `json:"name"`
	// UID of the FRRConfiguration object whose revision was applied.
	UID string `json:"uid"`
	// Generation of the FRRConfiguration object whose revision was applied.
	// +optional
	Generation int64 `json:"generation,omitempty"`
}

// FRRNodeStateStatus defines the observed state of FRRNodeState.
type FRRNodeStateStatus struct {
	// RunningConfig represents the current FRR running config, which is the configuration the FRR instance is currently running with.
	RunningConfig string `json:"runningConfig,omitempty"`
	// LastConversionResult is the status of the last translation between the `FRRConfiguration`s resources and FRR's configuration, contains "success" or an error.
	LastConversionResult string `json:"lastConversionResult,omitempty"`
	// LastReloadResult represents the status of the last configuration update operation by FRR, contains "success" or an error.
	LastReloadResult string `json:"lastReloadResult,omitempty"`
	// AppliedRevisions identifies, per source FRRConfiguration, the exact
	// object revision whose configuration the last successful reload
	// applied on this node. Non-secret (namespace, name, UID, generation).
	// Empty until the first revision-stamped successful reload (the boot
	// state).
	// +optional
	// +listType=map
	// +listMapKey=name
	AppliedRevisions []AppliedRevisionStatus `json:"appliedRevisions,omitempty"`
	// CurrentProofValid is true only while the input stamp of the last
	// successfully applied snapshot equals the stamp of the currently
	// published input. Any new publish - even one that leaves every source
	// identity unchanged - drops it to false until that exact input is
	// applied, so pending, failed, interrupted and restarted applies never
	// advertise current proof.
	// +optional
	CurrentProofValid bool `json:"currentProofValid,omitempty"`
	// ProbeTime is the last time this node's status pipeline verified the
	// published state. It refreshes on a bounded heartbeat (and on every
	// status change), so a reader can treat evidence older than a few
	// heartbeat intervals as unknown: a silent writer never leaves a
	// permanently-valid proof behind.
	// +optional
	ProbeTime metav1.Time `json:"probeTime,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:scope=Cluster

// FRRNodeState exposes the status of the FRR instance running on each node.
type FRRNodeState struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   FRRNodeStateSpec   `json:"spec,omitempty"`
	Status FRRNodeStateStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// FRRNodeStateList contains a list of FRRNodeStatus.
type FRRNodeStateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FRRNodeState `json:"items"`
}

func init() {
	SchemeBuilder.Register(&FRRNodeState{}, &FRRNodeStateList{})
}
