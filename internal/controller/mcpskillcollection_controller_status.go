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

package controller

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	acv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1/applyconfiguration/api/v1alpha1"
)

const maxSkillConditionMessage = 1024

func (r *MCPSkillCollectionReconciler) applyCollectionStatus(
	ctx context.Context,
	observed *mcpv1alpha1.MCPSkillCollection,
	status *acv1alpha1.MCPSkillCollectionStatusApplyConfiguration,
) error {
	current := &mcpv1alpha1.MCPSkillCollection{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(observed), current); err != nil {
		return client.IgnoreNotFound(err)
	}
	if current.UID != observed.UID || current.Generation != observed.Generation || !current.DeletionTimestamp.IsZero() {
		return apierrors.NewConflict(schema.GroupResource{Group: mcpv1alpha1.GroupVersion.Group, Resource: "mcpskillcollections"}, observed.Name,
			fmt.Errorf("collection changed during source resolution"))
	}

	for index := range status.Conditions {
		condition := &status.Conditions[index]
		previous := meta.FindStatusCondition(current.Status.Conditions, *condition.Type)
		if previous != nil && previous.Status == *condition.Status {
			condition.WithLastTransitionTime(previous.LastTransitionTime)
		}
	}

	previous := collectionStatus(current.Status.ObservedGeneration, current.Status.ResolvedContent, current.Status.Conditions...)
	if equality.Semantic.DeepEqual(previous, status) {
		return nil
	}

	return r.Status().Apply(ctx,
		acv1alpha1.MCPSkillCollection(current.Name, current.Namespace).
			WithUID(current.UID).
			WithResourceVersion(current.ResourceVersion).
			WithStatus(status),
		client.FieldOwner(fieldManager),
		client.ForceOwnership,
	)
}

func collectionStatus(
	generation int64,
	resolved *mcpv1alpha1.ResolvedSkillCollection,
	conditions ...metav1.Condition,
) *acv1alpha1.MCPSkillCollectionStatusApplyConfiguration {
	status := acv1alpha1.MCPSkillCollectionStatus().WithObservedGeneration(generation)
	for _, condition := range conditions {
		if message := []rune(condition.Message); len(message) > maxSkillConditionMessage {
			condition.Message = string(message[:maxSkillConditionMessage])
		}
		status.WithConditions(conditionToAC(condition))
	}
	if resolved != nil {
		status.WithResolvedContent(resolvedCollectionToAC(resolved))
	}
	return status
}

func resolvedCollectionToAC(resolved *mcpv1alpha1.ResolvedSkillCollection) *acv1alpha1.ResolvedSkillCollectionApplyConfiguration {
	content := acv1alpha1.ResolvedSkillCollection().WithRevision(resolved.Revision)
	if resolved.OCIImage != nil {
		content.WithOCIImage(acv1alpha1.ResolvedSkillCollectionOCIImage().WithRef(resolved.OCIImage.Ref))
	}
	for _, skill := range resolved.Skills {
		content.WithSkills(acv1alpha1.SkillInventoryEntry().
			WithName(skill.Name).
			WithPath(skill.Path).
			WithDescription(skill.Description))
	}
	return content
}
