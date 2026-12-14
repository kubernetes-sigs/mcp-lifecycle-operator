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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	acv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1/applyconfiguration/api/v1alpha1"
)

func (r *MCPSkillServerReconciler) observeSkillServer(ctx context.Context, server *mcpv1alpha1.MCPSkillServer) (*mcpv1alpha1.MCPSkillServerStatus, error) {
	status := server.Status.DeepCopy()
	status.MCPServerRef = nil
	status.Address = nil
	setSkillServerCondition(status, server.Generation, ConditionTypeAvailable, metav1.ConditionFalse, "ServerPending", "Waiting for the backing MCPServer")

	if server.Spec.Gateway == nil {
		meta.RemoveStatusCondition(&status.Conditions, ConditionTypeGatewayRegistered)
	} else {
		setSkillServerCondition(status, server.Generation, ConditionTypeGatewayRegistered, metav1.ConditionUnknown, "ServerPending", "Waiting for gateway status")
	}

	child := &mcpv1.MCPServer{}
	key := client.ObjectKey{Namespace: server.Namespace, Name: server.Name}
	if err := r.APIReader.Get(ctx, key, child); err != nil {
		return status, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(child, server) || !child.DeletionTimestamp.IsZero() {
		return status, nil
	}

	status.MCPServerRef = &corev1.LocalObjectReference{Name: child.Name}
	if child.Status.ObservedGeneration != child.Generation {
		return status, nil
	}

	status.Address = child.Status.Address.DeepCopy()
	copySkillServerCondition(status, server.Generation, child, ConditionTypeAvailable)
	if child.Status.ReadyReplicas == 0 {
		setSkillServerCondition(status, server.Generation, ConditionTypeAvailable, metav1.ConditionFalse, "NoServingCapacity", "The backing MCPServer has no ready replicas")
	}
	if server.Spec.Gateway != nil {
		copySkillServerCondition(status, server.Generation, child, ConditionTypeGatewayRegistered)
	}

	return status, nil
}

func copySkillServerCondition(status *mcpv1alpha1.MCPSkillServerStatus, generation int64, child *mcpv1.MCPServer, conditionType string) {
	condition := meta.FindStatusCondition(child.Status.Conditions, conditionType)
	if condition != nil && condition.ObservedGeneration == child.Generation {
		setSkillServerCondition(status, generation, conditionType, condition.Status, condition.Reason, condition.Message)
	}
}

func (r *MCPSkillServerReconciler) setSkillServerReady(server *mcpv1alpha1.MCPSkillServer, status *mcpv1alpha1.MCPSkillServerStatus, resources *skillServerResources) {
	reason := "RollingOut"
	message := "Waiting for the desired skill composition to finish rolling out"
	ready := metav1.ConditionFalse

	if deploymentRolloutComplete(resources.deployment) {
		reason = "EndpointPending"
		message = "Waiting for the backing MCPServer to verify its endpoint"

		child := resources.server
		verified := meta.FindStatusCondition(child.Status.Conditions, ConditionTypeVerified)
		if child.Status.ObservedGeneration == child.Generation &&
			verified != nil && verified.ObservedGeneration == child.Generation &&
			verified.Status == metav1.ConditionTrue && verified.Reason == ReasonVerified &&
			meta.IsStatusConditionTrue(status.Conditions, ConditionTypeAvailable) {
			ready = metav1.ConditionTrue
			reason = "Serving"
			message = "The desired skill composition is deployed and its MCP endpoint is verified"
		}
	}

	setSkillServerCondition(status, server.Generation, ConditionTypeReady, ready, reason, message)
}

func deploymentRolloutComplete(deployment *appsv1.Deployment) bool {
	desired := ptr.Deref(deployment.Spec.Replicas, 1)
	return desired > 0 &&
		deployment.Status.ObservedGeneration >= deployment.Generation &&
		deployment.Status.UpdatedReplicas == desired &&
		deployment.Status.Replicas == desired &&
		deployment.Status.AvailableReplicas == desired &&
		deployment.Status.ReadyReplicas == desired
}

func setSkillServerCondition(status *mcpv1alpha1.MCPSkillServerStatus, generation int64, conditionType string, value metav1.ConditionStatus, reason, message string) {
	if runes := []rune(message); len(runes) > maxSkillConditionMessage {
		message = string(runes[:maxSkillConditionMessage])
	}
	meta.SetStatusCondition(&status.Conditions, newCondition(conditionType, value, reason, message, generation))
}

func (r *MCPSkillServerReconciler) applySkillServerStatus(ctx context.Context, observed *mcpv1alpha1.MCPSkillServer, status *mcpv1alpha1.MCPSkillServerStatus) error {
	current := &mcpv1alpha1.MCPSkillServer{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(observed), current); err != nil {
		return client.IgnoreNotFound(err)
	}
	if current.UID != observed.UID || current.Generation != observed.Generation || !current.DeletionTimestamp.IsZero() {
		return apierrors.NewConflict(schema.GroupResource{Group: mcpv1alpha1.GroupVersion.Group, Resource: "mcpskillservers"}, observed.Name,
			fmt.Errorf("skill server changed during reconciliation"))
	}

	status.ObservedGeneration = observed.Generation
	for index := range status.Conditions {
		preserveLastTransitionTime(&status.Conditions[index], current.Status.Conditions)
	}
	if equality.Semantic.DeepEqual(current.Status, *status) {
		return nil
	}

	return r.Status().Apply(ctx,
		acv1alpha1.MCPSkillServer(current.Name, current.Namespace).
			WithUID(current.UID).
			WithResourceVersion(current.ResourceVersion).
			WithStatus(skillServerStatusToAC(status)),
		client.FieldOwner(skillServerFieldManager),
		client.ForceOwnership,
	)
}

func skillServerStatusToAC(status *mcpv1alpha1.MCPSkillServerStatus) *acv1alpha1.MCPSkillServerStatusApplyConfiguration {
	configuration := acv1alpha1.MCPSkillServerStatus().WithObservedGeneration(status.ObservedGeneration)
	if status.DesiredRevision != "" {
		configuration.WithDesiredRevision(status.DesiredRevision)
	}
	if status.MCPServerRef != nil {
		configuration.WithMCPServerRef(*status.MCPServerRef)
	}
	if status.Address != nil {
		configuration.WithAddress(*status.Address)
	}
	if status.AppliedComposition != nil {
		configuration.WithAppliedComposition(appliedSkillCompositionToAC(status.AppliedComposition))
	}
	for _, condition := range status.Conditions {
		configuration.WithConditions(conditionToAC(condition))
	}
	return configuration
}

func appliedSkillCompositionToAC(composition *mcpv1alpha1.AppliedSkillComposition) *acv1alpha1.AppliedSkillCompositionApplyConfiguration {
	configuration := acv1alpha1.AppliedSkillComposition().
		WithRevision(composition.Revision).
		WithObservedGeneration(composition.ObservedGeneration).
		WithMCPServerGeneration(composition.MCPServerGeneration)

	for _, collection := range composition.Collections {
		configuration.WithCollections(acv1alpha1.AppliedSkillCollection().
			WithName(collection.Name).
			WithRevision(collection.Revision).
			WithSkills(collection.Skills...))
	}
	return configuration
}
