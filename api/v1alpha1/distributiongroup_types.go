/*
Copyright (c) 2026 OpenInfra Foundation Europe. All rights reserved.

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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type DistributionGroupType string

const (
	DistributionGroupTypeMaglev DistributionGroupType = "Maglev"
	// DefaultMaglevMaxEndpoints is the default maximum number of endpoints (N in
	// Maglev terms) when MaglevConfig is omitted from the DistributionGroup spec.
	DefaultMaglevMaxEndpoints int32 = 102
)

// ParentReference mirrors Gateway API's ParentReference
// avoiding hard dependency towards the API.
type ParentReference struct {
	// Group is the API group of the referent.
	// +kubebuilder:default="gateway.networking.k8s.io"
	// +optional
	Group *string `json:"group,omitempty"`

	// Kind is the type of the referent.
	// +kubebuilder:default="Gateway"
	// +optional
	Kind *string `json:"kind,omitempty"`

	// Name is the name of the referent.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Namespace is the namespace of the referent. When unspecified, this refers
	// to the local namespace of the referer.
	// +optional
	Namespace *string `json:"namespace,omitempty"`
}

// MaglevConfig defines the parameters for the Maglev hashing.
type MaglevConfig struct {
	// MaxEndpoints is the table capacity. This field is immutable after creation.
	//
	// Immutability rationale:
	// - Maglev IDs are assigned per DistributionGroup and per Gateway
	// - The same Pod IP may have different Maglev IDs in different DistributionGroups
	// - Changing MaxEndpoints causes Maglev hash table reshuffle, potentially reassigning
	//   IDs for many endpoints and disrupting active connections for this DistributionGroup
	// - The LoadBalancer controller uses ID offsets per DistributionGroup to differentiate
	//   target IP routes (fwmark = offset + maglev_id). Changing MaxEndpoints could cause
	//   fwmark collisions with other DistributionGroups, requiring offset reallocation
	//   for all DGs managed by the LoadBalancer (or fixed spacing like 1024 to prevent this)
	//
	// To change capacity, create a new DistributionGroup with the desired MaxEndpoints.
	//
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="MaxEndpoints is immutable"
	MaxEndpoints int32 `json:"maxEndpoints"`
}

// TrafficEligibility selects which endpoints are eligible to receive traffic.
// Every criterion is evaluated only against the endpoint as published in its
// LoadBalancerEndpointSlice.
type TrafficEligibility struct {
	// Matches lists alternative sets of criteria. An endpoint is eligible if it
	// satisfies at least one item; within an item, every criterion that is set
	// must be met. The order of items has no meaning. An item with no criteria
	// is satisfied by every endpoint, so matches: [{}] makes every endpoint
	// eligible.
	// +required
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	Matches []EndpointMatch `json:"matches"`
}

// EndpointMatch is one set of criteria. An endpoint satisfies it if it meets
// every criterion that is set.
type EndpointMatch struct {
	// Conditions matches the endpoint's conditions in the
	// LoadBalancerEndpointSlice. When omitted, no condition is considered;
	// when present, at least one condition must be set.
	// +optional
	Conditions *EndpointConditionMatch `json:"conditions,omitempty"`
}

// EndpointConditionMatch matches a LoadBalancerEndpoint's conditions. Each
// field corresponds to the endpoint condition of the same name: when set, the
// condition must equal the given value; when unset, the condition is not
// considered. At least one condition must be set.
// +kubebuilder:validation:MinProperties=1
type EndpointConditionMatch struct {
	// Serving, when set, requires the endpoint's Serving condition to equal
	// this value.
	// +optional
	Serving *bool `json:"serving,omitempty"`

	// Terminating, when set, requires the endpoint's Terminating condition to
	// equal this value.
	// +optional
	Terminating *bool `json:"terminating,omitempty"`
}

// DistributionGroupSpec defines the desired state of DistributionGroup.
type DistributionGroupSpec struct {
	// Selector restricts connectivity to endpoints that match these labels.
	// This uses the standard Kubernetes LabelSelector, supporting both
	// matchLabels and matchExpressions.
	// +optional
	Selector *metav1.LabelSelector `json:"selector,omitempty"`

	// Type determines how the DistributionGroup is distributed.
	// Defaults to Maglev. This is a discriminator for the config blocks below.
	// +kubebuilder:default=Maglev
	// +kubebuilder:validation:Enum=Maglev
	// +optional
	Type DistributionGroupType `json:"type,omitempty"`

	// Maglev contains parameters for the Maglev hash-ring.
	// Only valid when Type is Maglev.
	//
	// If field is omitted, the controller MUST apply the default values.
	// This defaulting allows the API to remain extensible; adding new
	// distribution types in the future won't result in the API server
	// injecting empty configuration blocks for unused types. It also
	// eliminates the need for Mutating Admission Webhooks to handle
	// conditional defaults.
	// +optional
	Maglev *MaglevConfig `json:"maglev,omitempty"`

	// TrafficEligibility selects which endpoints are eligible to receive
	// traffic. When omitted, only endpoints that are serving and not
	// terminating are eligible. When set, an endpoint is eligible if it
	// satisfies at least one item in matches.
	// +optional
	TrafficEligibility *TrafficEligibility `json:"trafficEligibility,omitempty"`

	// ParentRefs binds this group to specific Gateways for network context.
	// This provides the secondary network identity for the endpoints.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=1
	ParentRefs []ParentReference `json:"parentRefs,omitempty"`
}

type DistributionGroupStatus struct {
	// Conditions represent the latest available observations of the group's state.
	// Common types: "Ready", "Synchronized".
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=distg,categories={meridio,all}
// +kubebuilder:printcolumn:name="Type",type="string",JSONPath=".spec.type"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// DistributionGroup is the Schema for the distributiongroups API.
// It defines a logical set of endpoints on a secondary network and the
// policy by which they are accessed (e.g. Maglev).
//
// Ensure the Type cannot be changed after creation to prevent data-plane disruption.
// +kubebuilder:validation:XValidation:rule="oldSelf.spec.type == self.spec.type",message="Type is immutable"
//
// Ensure the maglev block is ONLY used when type is Maglev.
// +kubebuilder:validation:XValidation:rule="self.spec.type == 'Maglev' ? true : !has(self.spec.maglev)",message="maglev configuration can only be set when type is Maglev"
//
// Ensure all parentRefs are Kind 'Gateway'.
// +kubebuilder:validation:XValidation:rule="!has(self.spec.parentRefs) || self.spec.parentRefs.all(p, p.kind == 'Gateway')",message="Only Kind 'Gateway' is supported as a parent reference"
type DistributionGroup struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// Spec defines the behavior of a DistributionGroup.
	// +optional
	Spec DistributionGroupSpec `json:"spec,omitzero"`

	// Most recently observed status of the DistributionGroup.
	// Populated by the system. Read-only.
	// +optional
	Status DistributionGroupStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// DistributionGroupList contains a list of DistributionGroup
type DistributionGroupList struct {
	metav1.TypeMeta `json:",inline"`
	// +optional
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []DistributionGroup `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DistributionGroup{}, &DistributionGroupList{})
}
