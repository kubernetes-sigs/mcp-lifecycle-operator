/*
Copyright 2026 The Kubernetes Authors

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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
)

// MCPSkillServerSpec describes a collection composition to publish over MCP.
type MCPSkillServerSpec struct {
	// Collections identifies collections in the same namespace.
	// Duplicate skill names across the selected collections are an error.
	// Servers follow the resolved revisions of their referenced collections.
	// +required
	// +kubebuilder:validation:MinItems=1
	// +listType=map
	// +listMapKey=name
	Collections []SkillCollectionBinding `json:"collections"`

	// MCP configures the identity and instructions advertised by the data plane.
	// +optional
	// +kubebuilder:default={}
	MCP SkillServerMCPConfig `json:"mcp,omitzero"`

	// Runtime configures the generated MCPServer's workload.
	// +optional
	Runtime mcpv1.RuntimeConfig `json:"runtime,omitzero"`

	// Network configures the generated MCPServer's network policies.
	// +optional
	Network *mcpv1.NetworkConfig `json:"network,omitempty"`

	// Gateway explicitly enables gateway integration for the generated MCPServer.
	// When omitted, the MCP endpoint is cluster-internal.
	// +optional
	Gateway *mcpv1.GatewaySpec `json:"gateway,omitempty"`
}

// SkillServerMCPConfig configures the server's protocol-level presentation.
type SkillServerMCPConfig struct {
	// Name is the implementation name reported during the MCP handshake.
	// When omitted, the controller uses the MCPSkillServer's metadata.name.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name,omitempty"`

	// Version is the version reported in serverInfo.version.
	// It versions this published server independently of the data-plane image.
	// The SDK negotiates the MCP protocol version separately.
	// +optional
	// +kubebuilder:default="0.0.0"
	Version string `json:"version,omitempty"`

	// Instructions describes how clients should use this server's skills.
	// +optional
	// +kubebuilder:default="Discover skills with skills/list and skills/get. Read SKILL.md and supporting files with resources/read. Scripts are resource content for execution in the client's environment."
	Instructions string `json:"instructions,omitempty"`
}

// SkillCollectionBinding selects content from an MCPSkillCollection.
type SkillCollectionBinding struct {
	// Name references an MCPSkillCollection in the server's namespace.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`

	// Include selects skills by the names declared in SKILL.md.
	// When omitted, all skills in the collection are published, including skills
	// added by subsequent collection revisions. Every requested name must exist.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:MinLength=1
	// +listType=set
	Include []string `json:"include,omitempty"`
}

// MCPSkillServerStatus defines the observed state of MCPSkillServer.
type MCPSkillServerStatus struct {
	// ObservedGeneration is the latest generation processed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// MCPServerRef identifies the owned MCPServer in the same namespace.
	// +optional
	MCPServerRef *corev1.LocalObjectReference `json:"mcpServerRef,omitempty"`

	// DesiredRevision identifies the fully resolved desired composition.
	// It is absent when the desired composition cannot be resolved, and changes
	// when selected content or serving configuration changes.
	// +optional
	DesiredRevision string `json:"desiredRevision,omitempty"`

	// AppliedComposition describes the most recent composition successfully
	// written to the owned workload and MCPServer. It does not by itself indicate that
	// the workload has finished rolling out. An unresolved update preserves
	// this composition and reports Ready=False.
	// +optional
	AppliedComposition *AppliedSkillComposition `json:"appliedComposition,omitempty"`

	// Address reflects the address published by the generated MCPServer.
	// +optional
	Address *mcpv1.MCPServerAddress `json:"address,omitempty"`

	// Conditions describe reconciliation and serving state.
	//
	// Accepted: configuration and collection references are valid.
	// Resolved: all requested skills and content revisions are resolved.
	// Available: the backing MCPServer has available serving capacity.
	// Ready: the desired composition has rolled out and its MCP endpoint is verified.
	// GatewayRegistered: gateway integration is active, when requested.
	//
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// AppliedSkillComposition records the composition written to the owned resources.
type AppliedSkillComposition struct {
	// Revision identifies the applied composition.
	// +required
	// +kubebuilder:validation:MinLength=1
	Revision string `json:"revision"`

	// ObservedGeneration identifies the MCPSkillServer generation applied.
	// +required
	ObservedGeneration int64 `json:"observedGeneration"`

	// MCPServerGeneration identifies the owned MCPServer generation configured
	// to expose this composition's workload.
	// +required
	MCPServerGeneration int64 `json:"mcpServerGeneration"`

	// Collections records the exact collection content selected.
	// +required
	// +kubebuilder:validation:MinItems=1
	// +listType=map
	// +listMapKey=name
	Collections []AppliedSkillCollection `json:"collections"`
}

// AppliedSkillCollection records the content selected from a collection instance.
type AppliedSkillCollection struct {
	// Name is the referenced collection name.
	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Revision identifies the resolved collection content.
	// +required
	// +kubebuilder:validation:MinLength=1
	Revision string `json:"revision"`

	// Skills records selected skill names, expanding an omitted Include.
	// Empty collections have no selected names.
	// +optional
	// +listType=set
	Skills []string `json:"skills,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:ac:generate=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$')",message="name must be a valid Service name: at most 63 lowercase letters, digits, or hyphens, starting with a letter and ending with a letter or digit"
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.status.address.url`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// MCPSkillServer explicitly publishes selected skill collections through an owned
// MCPServer and a same-named Deployment and Service. Its name must be a valid
// Service name. The controller configures the data plane and skill mounts; gateway
// integration is enabled only when requested in spec.gateway. Referenced
// collections are reusable and are not owned by the server.
type MCPSkillServer struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of MCPSkillServer
	// +required
	Spec MCPSkillServerSpec `json:"spec"`

	// status defines the observed state of MCPSkillServer
	// +optional
	Status MCPSkillServerStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// MCPSkillServerList contains a list of MCPSkillServer
type MCPSkillServerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []MCPSkillServer `json:"items"`
}

func init() {
	SchemeBuilder.Register(&MCPSkillServer{}, &MCPSkillServerList{})
}
