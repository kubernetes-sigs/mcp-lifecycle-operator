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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// MCPBackendCredentialBindingSpec identifies the backend and OpenShell provider
// approved for one MCPToolset. Both resources must be in the binding namespace.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="binding spec is immutable"
type MCPBackendCredentialBindingSpec struct {
	// Toolset is the name of the MCPToolset.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Toolset string `json:"toolset"`
	// Server is the name of an MCPServer listed in the toolset.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Server string `json:"server"`
	// URL is the exact verified HTTPS endpoint approved for this credential.
	// +kubebuilder:validation:Pattern="^https://"
	// +kubebuilder:validation:MaxLength=2048
	URL string `json:"url"`
	// Provider identifies a pre-provisioned OpenShell provider. The operator
	// honors the binding only if the gateway Secret delegates this provider to
	// the binding namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern="^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$"
	Provider string `json:"provider"`
	// TokenEnv names the placeholder exposed to the runner.
	// +kubebuilder:validation:Pattern="^MCPLO_TOOL_[A-Z0-9_]+$"
	// +kubebuilder:validation:MaxLength=128
	TokenEnv string `json:"tokenEnv"`
}

// MCPBackendCredentialBindingApproval pins the original pair of objects.
type MCPBackendCredentialBindingApproval struct {
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	ToolsetUID types.UID `json:"toolsetUID"`
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	ServerUID types.UID `json:"serverUID"`
}

// MCPBackendCredentialBindingStatus records the operator's approval.
type MCPBackendCredentialBindingStatus struct {
	// Approval is persisted once before the operator configures a dispatcher.
	// +optional
	Approval *MCPBackendCredentialBindingApproval `json:"approval,omitempty"`

	// Conditions represent the latest available observations of the binding.
	//
	// Standard condition types:
	// - "Approved": the provider is delegated to the binding namespace and the
	//   binding is pinned to the current toolset and server. False explains
	//   why no credential is granted.
	//
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Toolset",type=string,JSONPath=`.spec.toolset`
// +kubebuilder:printcolumn:name="Server",type=string,JSONPath=`.spec.server`
// +kubebuilder:printcolumn:name="Approved",type=string,JSONPath=`.status.conditions[?(@.type=="Approved")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// MCPBackendCredentialBinding approves a backend credential for one toolset.
type MCPBackendCredentialBinding struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of MCPBackendCredentialBinding
	// +required
	Spec MCPBackendCredentialBindingSpec `json:"spec"`

	// status defines the observed state of MCPBackendCredentialBinding
	// +optional
	Status MCPBackendCredentialBindingStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// MCPBackendCredentialBindingList contains a list of MCPBackendCredentialBinding
type MCPBackendCredentialBindingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []MCPBackendCredentialBinding `json:"items"`
}

func init() {
	SchemeBuilder.Register(&MCPBackendCredentialBinding{}, &MCPBackendCredentialBindingList{})
}
