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
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

// MCPSkillServerReconciler reconciles a MCPSkillServer object
type MCPSkillServerReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	APIReader client.Reader
	Image     string

	// Workloads supplies the existing workload defaults and network-policy builders.
	Workloads *MCPServerReconciler
}

// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpskillservers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpskillservers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpskillservers/finalizers,verbs=update
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpskillcollections,verbs=get;list;watch
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpservers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete

// Reconcile publishes selected collection content through an owned BYO MCPServer.
func (r *MCPSkillServerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	server := &mcpv1alpha1.MCPSkillServer{}
	if err := r.APIReader.Get(ctx, req.NamespacedName, server); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !server.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	log.FromContext(ctx).V(1).Info("Reconciling skill server", "name", server.Name, "namespace", server.Namespace)

	composition, err := r.composeSkillServer(ctx, server)
	if err != nil {
		return r.reportCompositionFailure(ctx, server, err)
	}

	desired, err := r.buildSkillServerResources(ctx, server, composition)
	if err != nil {
		return r.reportSkillServerFailure(ctx, server, "ConfigurationFailed", err)
	}

	if err := r.checkCompositionCurrent(ctx, server, composition); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.applySkillServerResources(ctx, server, desired); err != nil {
		return r.reportSkillServerFailure(ctx, server, "ApplyFailed", err)
	}

	status, err := r.observeSkillServer(ctx, server)
	if err != nil {
		return ctrl.Result{}, err
	}
	status.DesiredRevision = desired.revision
	status.AppliedComposition = &mcpv1alpha1.AppliedSkillComposition{
		Revision:            desired.revision,
		ObservedGeneration:  server.Generation,
		MCPServerGeneration: desired.server.Generation,
		Collections:         composition.applied,
	}
	setSkillServerCondition(status, server.Generation, ConditionTypeAccepted, metav1.ConditionTrue, ReasonValid, "Configuration and collection references are valid")
	setSkillServerCondition(status, server.Generation, "Resolved", metav1.ConditionTrue, "Composed", "Selected collection content is resolved")
	r.setSkillServerReady(server, status, desired)

	if err := r.checkCompositionCurrent(ctx, server, composition); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, r.applySkillServerStatus(ctx, server, status)
}

func (r *MCPSkillServerReconciler) reportCompositionFailure(ctx context.Context, server *mcpv1alpha1.MCPSkillServer, cause error) (ctrl.Result, error) {
	failure := &skillCompositionError{}
	if !errors.As(cause, &failure) {
		return r.reportSkillServerFailure(ctx, server, "CollectionReadFailed", cause)
	}

	status, err := r.observeSkillServer(ctx, server)
	if err != nil {
		return ctrl.Result{}, err
	}
	status.DesiredRevision = ""
	accepted := metav1.ConditionTrue
	if failure.invalidReference {
		accepted = metav1.ConditionFalse
	}
	setSkillServerCondition(status, server.Generation, ConditionTypeAccepted, accepted, failure.reason, failure.message)
	setSkillServerCondition(status, server.Generation, "Resolved", metav1.ConditionFalse, failure.reason, failure.message)
	setSkillServerCondition(status, server.Generation, ConditionTypeReady, metav1.ConditionFalse, failure.reason, failure.message)

	return ctrl.Result{}, r.applySkillServerStatus(ctx, server, status)
}

func (r *MCPSkillServerReconciler) reportSkillServerFailure(ctx context.Context, server *mcpv1alpha1.MCPSkillServer, reason string, cause error) (ctrl.Result, error) {
	status := server.Status.DeepCopy()
	setSkillServerCondition(status, server.Generation, ConditionTypeReady, metav1.ConditionFalse, reason, cause.Error())
	return ctrl.Result{}, errors.Join(cause, r.applySkillServerStatus(ctx, server, status))
}

// Re-read before applying resources or publishing status computed from dependency snapshots.
func (r *MCPSkillServerReconciler) checkCompositionCurrent(ctx context.Context, server *mcpv1alpha1.MCPSkillServer, composition *skillComposition) error {
	current := &mcpv1alpha1.MCPSkillServer{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(server), current); err != nil {
		return err
	}
	if current.UID != server.UID || current.Generation != server.Generation || !current.DeletionTimestamp.IsZero() {
		return fmt.Errorf("skill server changed during composition")
	}

	for _, observed := range composition.collections {
		collection, err := r.readPublishedCollection(ctx, observed.Namespace, observed.Name)
		if err != nil {
			return err
		}
		if collection.UID != observed.UID || collection.Generation != observed.Generation ||
			collection.Status.ResolvedContent.Revision != observed.Status.ResolvedContent.Revision {
			return apierrors.NewConflict(schema.GroupResource{Group: mcpv1alpha1.GroupVersion.Group, Resource: "mcpskillcollections"}, observed.Name,
				fmt.Errorf("collection changed during composition"))
		}
	}
	return nil
}
