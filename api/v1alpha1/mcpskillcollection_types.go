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
)

// MCPSkillCollectionSpec describes a collection of skill directories.
type MCPSkillCollectionSpec struct {
	// Source identifies the filesystem containing the collection.
	// +required
	Source SkillCollectionSource `json:"source"`

	// Path is the collection root, relative to the source filesystem.
	// Each immediate child directory containing SKILL.md is a skill.
	// Must not be absolute or contain parent-directory traversal.
	// +optional
	// +kubebuilder:default="."
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('/') && !self.contains('\\\\')",message="path must be a relative POSIX path"
	// +kubebuilder:validation:XValidation:rule="self.split('/').all(part, part != '..')",message="path must not contain parent-directory traversal"
	Path string `json:"path,omitempty"`
}

// SkillCollectionSourceType identifies a supported content source.
// +kubebuilder:validation:Enum=OCIImage
type SkillCollectionSourceType string

const (
	// SkillCollectionSourceOCIImage supplies content from an OCI image filesystem.
	SkillCollectionSourceOCIImage SkillCollectionSourceType = "OCIImage"
)

// SkillCollectionSource identifies how to obtain a collection filesystem.
// Exactly the field selected by Type must be set.
// +kubebuilder:validation:XValidation:rule="self.type == 'OCIImage' ? has(self.ociImage) : !has(self.ociImage)",message="ociImage must be set if and only if type is OCIImage"
type SkillCollectionSource struct {
	// Type identifies the source configuration to use.
	// +required
	Type SkillCollectionSourceType `json:"type"`

	// OCIImage supplies content from an OCI container image filesystem.
	// The image's entrypoint is not executed.
	// +optional
	OCIImage *SkillCollectionOCIImageSource `json:"ociImage,omitempty"`
}

// SkillCollectionOCIImageSource identifies an image containing skills.
type SkillCollectionOCIImageSource struct {
	// Ref is a fully qualified OCI image reference with a tag or digest.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1000
	// +kubebuilder:validation:Pattern=`^[^\s/@]+/[^\s:@]+(:[^\s/:@]+|@[A-Za-z][A-Za-z0-9_+.-]*:[A-Fa-f0-9]{32,})$`
	Ref string `json:"ref"`

	// ImagePullSecrets references registry credentials in the collection's namespace.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:XValidation:rule="self.all(secret, secret.name != '')",message="imagePullSecrets names must not be empty"
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
}

// MCPSkillCollectionStatus defines the observed state of MCPSkillCollection.
type MCPSkillCollectionStatus struct {
	// ObservedGeneration is the latest generation processed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// ResolvedContent describes the resolved and validated collection for
	// ObservedGeneration. It is cleared when resolution of that generation fails.
	// Resolution occurs on creation or spec changes; mutable image tags are not
	// automatically polled.
	// +optional
	ResolvedContent *ResolvedSkillCollection `json:"resolvedContent,omitempty"`

	// Conditions describe reconciliation of the desired collection.
	//
	// Accepted: the source configuration and references are valid.
	// Ready: content for the current generation is resolved and validated.
	//
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ResolvedSkillCollection is an inventory of a validated content revision.
type ResolvedSkillCollection struct {
	// Revision is an opaque identifier for the content and its interpretation,
	// including the selected collection path.
	// +required
	// +kubebuilder:validation:MinLength=1
	Revision string `json:"revision"`

	// OCIImage contains source-specific resolution information.
	// +optional
	OCIImage *ResolvedSkillCollectionOCIImage `json:"ociImage,omitempty"`

	// Skills lists the discovered skills. Names must be unique within a collection.
	// +optional
	// +listType=map
	// +listMapKey=name
	Skills []SkillInventoryEntry `json:"skills,omitempty"`
}

// ResolvedSkillCollectionOCIImage identifies immutable image content.
type ResolvedSkillCollectionOCIImage struct {
	// Ref is the immutable, digest-qualified OCI image reference.
	// +required
	// +kubebuilder:validation:MinLength=1
	Ref string `json:"ref"`
}

// SkillInventoryEntry describes a skill discovered in a collection.
type SkillInventoryEntry struct {
	// Name is the skill name declared in SKILL.md.
	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Path is the skill directory relative to the collection root.
	// +required
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`

	// Description is read from SKILL.md.
	// +optional
	Description string `json:"description,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:ac:generate=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// MCPSkillCollection declares a reusable collection of skills from a filesystem
// source. Creating a collection does not deploy an MCP server or register a
// gateway. An MCPSkillServer must explicitly reference it to publish its skills.
type MCPSkillCollection struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of MCPSkillCollection
	// +required
	Spec MCPSkillCollectionSpec `json:"spec"`

	// status defines the observed state of MCPSkillCollection
	// +optional
	Status MCPSkillCollectionStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// MCPSkillCollectionList contains a list of MCPSkillCollection
type MCPSkillCollectionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []MCPSkillCollection `json:"items"`
}

func init() {
	SchemeBuilder.Register(&MCPSkillCollection{}, &MCPSkillCollectionList{})
}
