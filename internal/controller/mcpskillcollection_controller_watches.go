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
	"io"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/skillcollection"
)

const skillCollectionSecretIndexKey = "spec.source.ociImage.imagePullSecrets"

// SetupWithManager registers collection reconciliation and metadata-only Secret watches.
func (r *MCPSkillCollectionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	if r.Resolver == nil {
		r.Resolver = skillcollection.OCIResolver{}
	}
	if r.ReadInspectionLogs == nil {
		kubeClient, err := kubernetes.NewForConfig(mgr.GetConfig())
		if err != nil {
			return fmt.Errorf("create inspection log client: %w", err)
		}
		r.ReadInspectionLogs = func(ctx context.Context, pod *corev1.Pod) (io.ReadCloser, error) {
			return kubeClient.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name,
				&corev1.PodLogOptions{Container: inspectionContainer}).Stream(ctx)
		}
	}

	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&mcpv1alpha1.MCPSkillCollection{},
		skillCollectionSecretIndexKey,
		extractCollectionPullSecretNames,
	); err != nil {
		return fmt.Errorf("failed to setup collection pull Secret index: %w", err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&mcpv1alpha1.MCPSkillCollection{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&batchv1.Job{}).
		WatchesMetadata(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.findCollectionsForSecret),
			builder.WithPredicates(predicate.ResourceVersionChangedPredicate{}),
		).
		Named("mcpskillcollection").
		Complete(r)
}

func extractCollectionPullSecretNames(object client.Object) []string {
	collection, ok := object.(*mcpv1alpha1.MCPSkillCollection)
	if !ok || collection.Spec.Source.OCIImage == nil {
		return nil
	}
	names := make([]string, 0, len(collection.Spec.Source.OCIImage.ImagePullSecrets))
	for _, secret := range collection.Spec.Source.OCIImage.ImagePullSecrets {
		names = append(names, secret.Name)
	}
	return names
}

func (r *MCPSkillCollectionReconciler) findCollectionsForSecret(ctx context.Context, object client.Object) []ctrl.Request {
	collections := &mcpv1alpha1.MCPSkillCollectionList{}
	if err := r.List(ctx, collections,
		client.InNamespace(object.GetNamespace()),
		client.MatchingFields{skillCollectionSecretIndexKey: object.GetName()},
	); err != nil {
		log.FromContext(ctx).Error(err, "Failed to find collections referencing Secret")
		return nil
	}

	requests := make([]ctrl.Request, 0, len(collections.Items))
	for _, collection := range collections.Items {
		if !collectionResolved(&collection) {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&collection)})
		}
	}
	return requests
}
