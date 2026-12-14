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
	networkingv1 "k8s.io/api/networking/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

const skillServerDependencyIndex = "mcpskillserver.dependencies"

func (r *MCPSkillServerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	if r.Scheme == nil {
		r.Scheme = mgr.GetScheme()
	}
	if r.Workloads == nil {
		r.Workloads = &MCPServerReconciler{Client: r.Client, APIReader: r.APIReader, Scheme: r.Scheme}
	}

	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &mcpv1alpha1.MCPSkillServer{}, skillServerDependencyIndex, skillServerDependencies); err != nil {
		return fmt.Errorf("indexing skill-server dependencies: %w", err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&mcpv1alpha1.MCPSkillServer{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Owns(&mcpv1.MCPServer{}).
		Watches(&mcpv1alpha1.MCPSkillCollection{}, handler.EnqueueRequestsFromMapFunc(r.findSkillServersForCollection)).
		WatchesMetadata(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.findSkillServersForGatewayConfig)).
		Named("mcpskillserver").
		Complete(r)
}

func skillServerDependencies(object client.Object) []string {
	server := object.(*mcpv1alpha1.MCPSkillServer)
	dependencies := make([]string, 0, len(server.Spec.Collections)+1)
	for _, collection := range server.Spec.Collections {
		dependencies = append(dependencies, "collection/"+collection.Name)
	}
	if server.Spec.Gateway != nil && server.Spec.Gateway.ConfigRef != "" {
		dependencies = append(dependencies, "gateway-config/"+server.Spec.Gateway.ConfigRef)
	}
	return dependencies
}

func (r *MCPSkillServerReconciler) findSkillServersForCollection(ctx context.Context, object client.Object) []ctrl.Request {
	return r.findSkillServersUsing(ctx, object.GetNamespace(), "collection/"+object.GetName())
}

func (r *MCPSkillServerReconciler) findSkillServersForGatewayConfig(ctx context.Context, object client.Object) []ctrl.Request {
	return r.findSkillServersUsing(ctx, object.GetNamespace(), "gateway-config/"+object.GetName())
}

func (r *MCPSkillServerReconciler) findSkillServersUsing(ctx context.Context, namespace, dependency string) []ctrl.Request {
	servers := &mcpv1alpha1.MCPSkillServerList{}
	if err := r.List(ctx, servers, client.InNamespace(namespace), client.MatchingFields{skillServerDependencyIndex: dependency}); err != nil {
		log.FromContext(ctx).Error(err, "Failed to find skill servers referencing dependency", "dependency", dependency)
		return nil
	}

	requests := make([]ctrl.Request, 0, len(servers.Items))
	for _, server := range servers.Items {
		requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&server)})
	}
	return requests
}
