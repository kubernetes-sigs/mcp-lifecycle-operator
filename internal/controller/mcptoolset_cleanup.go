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
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

const (
	cleanupImageAnnotation         = "mcp.x-k8s.io/code-mode-cleanup-image"
	cleanupGatewaySecretAnnotation = "mcp.x-k8s.io/code-mode-cleanup-gateway-secret"
	cleanupToolsetUIDAnnotation    = "mcp.x-k8s.io/code-mode-cleanup-toolset-uid"
	cleanupComponent               = "code-mode-cleanup"
	envDispCleanupOnly             = "MCPTOOLSET_CLEANUP_ONLY"
)

// cleanUpToolset first stops the dispatcher so it cannot start another
// sandbox, then waits for a cleanup Job in the dispatcher namespace to remove
// any leftover sandboxes from the gateway.
func (r *MCPToolsetReconciler) cleanUpToolset(ctx context.Context, toolset *mcpv1alpha1.MCPToolset) (bool, error) {
	if r.DispatcherNamespace == "" {
		return true, nil
	}
	if err := r.deleteDispatcherWorkload(ctx, toolset); err != nil {
		return false, fmt.Errorf("stopping dispatcher for sandbox cleanup: %w", err)
	}
	key := client.ObjectKey{Namespace: r.DispatcherNamespace, Name: dispatcherName(toolset.Namespace, toolset.Name)}
	var deployment appsv1.Deployment
	if err := r.APIReader.Get(ctx, key, &deployment); client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("checking dispatcher termination: %w", err)
	}
	if dispatcherOwnedBy(&deployment, toolset) {
		// Foreground deletion keeps the Deployment visible until its old pods stop.
		return false, nil
	}
	// The NetworkPolicy protects the dispatcher pods until they are gone.
	if err := r.deleteDispatcherObjects(ctx, toolset, dispatcherPropagation, &networkingv1.NetworkPolicy{}); err != nil {
		return false, fmt.Errorf("deleting dispatcher NetworkPolicy: %w", err)
	}

	var account corev1.ServiceAccount
	if err := r.APIReader.Get(ctx, key, &account); client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("reading sandbox cleanup configuration: %w", err)
	}
	var job batchv1.Job
	if err := r.APIReader.Get(ctx, key, &job); err == nil {
		if !cleanupJobOwnedBy(&job, toolset) {
			if !dispatcherOwnedBy(&account, toolset) {
				return true, nil
			}
			return false, fmt.Errorf("sandbox cleanup Job %s is not owned by MCPToolset %s", key, client.ObjectKeyFromObject(toolset))
		}
		return false, r.advanceCleanupJob(ctx, toolset, &job, &account)
	} else if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("reading sandbox cleanup Job: %w", err)
	}
	if !dispatcherOwnedBy(&account, toolset) {
		// No dispatcher ever reached provisioning, or its successful Job and
		// ServiceAccount have both been removed.
		return true, nil
	}
	if !account.DeletionTimestamp.IsZero() {
		return false, nil
	}
	image := account.Annotations[cleanupImageAnnotation]
	secret := account.Annotations[cleanupGatewaySecretAnnotation]
	// Dispatchers provisioned before these annotations can still be cleaned
	// up with the current configuration.
	if image == "" {
		image = r.DispatcherImage
	}
	if secret == "" {
		secret = r.OpenShellConfigSecret
	}
	if image == "" || secret == "" {
		return false, fmt.Errorf("sandbox cleanup requires a dispatcher image and OpenShell gateway Secret")
	}
	cleanup := newCleanupJob(toolset, key, image, secret)
	if err := r.Create(ctx, cleanup); err == nil {
		r.recordToolsetEvent(toolset, corev1.EventTypeNormal, "CleanupJobCreated", "CreateCleanupJob", "Created a Job to clean up toolset sandboxes")
	} else if !apierrors.IsAlreadyExists(err) {
		return false, fmt.Errorf("creating sandbox cleanup Job: %w", err)
	}
	return false, nil
}

func cleanupJobOwnedBy(job *batchv1.Job, toolset *mcpv1alpha1.MCPToolset) bool {
	return job.Labels[labelComponent] == cleanupComponent &&
		job.Annotations[cleanupToolsetUIDAnnotation] == string(toolset.UID) &&
		job.Annotations[labelToolset] == toolset.Name &&
		job.Annotations[labelToolsetNamespace] == toolset.Namespace
}

func (r *MCPToolsetReconciler) advanceCleanupJob(
	ctx context.Context,
	toolset *mcpv1alpha1.MCPToolset,
	job *batchv1.Job,
	account *corev1.ServiceAccount,
) error {
	if !job.DeletionTimestamp.IsZero() {
		return nil
	}
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case batchv1.JobComplete:
			if dispatcherOwnedBy(account, toolset) {
				// Leave evidence of successful cleanup until the ServiceAccount
				// marker is gone. A restart during teardown cannot lose that state.
				if !account.DeletionTimestamp.IsZero() {
					return nil
				}
				return client.IgnoreNotFound(r.Delete(ctx, account, cleanupDeletePreconditions(account)))
			}
			return r.deleteFinishedCleanupJob(ctx, toolset, job, corev1.EventTypeNormal, "CleanupJobSucceeded", "Sandbox cleanup succeeded")
		case batchv1.JobFailed:
			// A fresh Job retries a terminal failure, including a prolonged
			// gateway outage. Do not retry until its prior pods stop.
			return r.deleteFinishedCleanupJob(ctx, toolset, job, corev1.EventTypeWarning, "CleanupJobFailed", "Sandbox cleanup failed and will be retried")
		}
	}
	return nil
}

func cleanupDeletePreconditions(obj client.Object) client.Preconditions {
	return client.Preconditions{UID: new(obj.GetUID()), ResourceVersion: new(obj.GetResourceVersion())}
}

func (r *MCPToolsetReconciler) deleteFinishedCleanupJob(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, job *batchv1.Job, eventType, reason, message string,
) error {
	err := r.Delete(ctx, job, cleanupDeletePreconditions(job), client.PropagationPolicy(metav1.DeletePropagationForeground))
	if err == nil {
		r.recordToolsetEvent(toolset, eventType, reason, "DeleteCleanupJob", message)
	}
	return client.IgnoreNotFound(err)
}

func newCleanupJob(toolset *mcpv1alpha1.MCPToolset, key client.ObjectKey, image, secret string) *batchv1.Job {
	job := &batchv1.Job{
		Name: key.Name, Namespace: key.Namespace,
		Labels: map[string]string{
			labelManagedBy: managedByValue,
			labelComponent: cleanupComponent,
		},
		Annotations: dispatcherAnnotations(toolset),
		Spec: batchv1.JobSpec{
			BackoffLimit:          new(int32(2)),
			ActiveDeadlineSeconds: new(int64(300)),
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				ServiceAccountName:           key.Name,
				AutomountServiceAccountToken: new(false),
				RestartPolicy:                corev1.RestartPolicyNever,
				SecurityContext:              dispatcherPodSecurityContext(),
				Containers: []corev1.Container{{
					Name:            "cleanup",
					Image:           image,
					SecurityContext: dispatcherContainerSecurityContext(),
					Env: []corev1.EnvVar{
						{Name: envDispToolset, Value: toolset.Name},
						{Name: envDispNamespace, Value: toolset.Namespace},
						{Name: envDispCleanupOnly, Value: "true"},
					},
				}},
			}},
		},
	}
	job.Spec.Template.Labels = map[string]string{
		labelManagedBy: managedByValue,
		labelComponent: cleanupComponent,
	}
	job.Annotations[cleanupToolsetUIDAnnotation] = string(toolset.UID)
	mountOpenShellConfig(&job.Spec.Template, secret, "")
	return job
}
