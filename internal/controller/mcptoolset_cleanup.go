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
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

const (
	cleanupImageAnnotation         = "mcp.x-k8s.io/code-mode-cleanup-image"
	cleanupGatewaySecretAnnotation = "mcp.x-k8s.io/code-mode-cleanup-gateway-secret"
	cleanupToolsetUIDAnnotation    = "mcp.x-k8s.io/code-mode-cleanup-toolset-uid"
	cleanupComponent               = "code-mode-cleanup"
	// sandboxComponent matches the component label of the execution
	// sandboxes that the openshell executor creates.
	sandboxComponent   = "code-mode-execution"
	envDispCleanupOnly = "MCPTOOLSET_CLEANUP_ONLY"

	// skipSandboxCleanupAnnotation on an MCPToolset releases its finalizer
	// without removing leftover sandboxes from the gateway.
	skipSandboxCleanupAnnotation = "mcp.x-k8s.io/skip-sandbox-cleanup"
	// The per-toolset dispatcher ServiceAccount, never the shared review
	// ServiceAccount the dispatcher pods run as, records failed cleanup
	// attempts. It lives in the operator-controlled namespace and is deleted
	// once cleanup succeeds.
	cleanupAttemptsAnnotation    = "mcp.x-k8s.io/code-mode-cleanup-attempts"
	cleanupLastFailureAnnotation = "mcp.x-k8s.io/code-mode-cleanup-last-failure"
	cleanupFailedJobAnnotation   = "mcp.x-k8s.io/code-mode-cleanup-failed-job"

	// cleanupMaxAttempts bounds the cleanup Jobs per toolset. Each Job runs
	// for at most five minutes, and the waits between attempts double from
	// cleanupBaseBackoff, so the controller gives up after roughly 40 minutes.
	cleanupMaxAttempts = 5
	cleanupBaseBackoff = time.Minute
	cleanupMaxBackoff  = 15 * time.Minute
)

// Reasons for the MCPToolset Ready condition while a deleted toolset waits
// for sandbox cleanup.
const (
	ReasonCleanupInProgress = "CleanupInProgress"
	ReasonCleanupRetrying   = "CleanupRetrying"
	ReasonCleanupBlocked    = "CleanupBlocked"
	ReasonCleanupFailed     = "CleanupFailed"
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
	jobErr := r.APIReader.Get(ctx, key, &job)
	if client.IgnoreNotFound(jobErr) != nil {
		return false, fmt.Errorf("reading sandbox cleanup Job: %w", jobErr)
	}
	ownedJob := jobErr == nil && cleanupJobOwnedBy(&job, toolset)
	// A Job that already succeeded finishes through the normal path, so that
	// a late success is not reported as skipped.
	if toolset.Annotations[skipSandboxCleanupAnnotation] == "true" && (!ownedJob || !cleanupJobSucceeded(&job)) {
		stalled, err := r.cleanupStalled(ctx, toolset, &account, ownedJob)
		if err != nil {
			return false, err
		}
		if stalled {
			var running *batchv1.Job
			if ownedJob {
				running = &job
			}
			return r.releaseWithoutSandboxCleanup(ctx, toolset, running)
		}
	}
	if jobErr == nil {
		if !ownedJob {
			if !dispatcherOwnedBy(&account, toolset) {
				return true, nil
			}
			return false, fmt.Errorf("sandbox cleanup Job %s is not owned by MCPToolset %s", key, client.ObjectKeyFromObject(toolset))
		}
		return false, r.advanceCleanupJob(ctx, toolset, &job, &account)
	}
	if !dispatcherOwnedBy(&account, toolset) {
		// No dispatcher ever reached provisioning, or its successful Job and
		// ServiceAccount have both been removed.
		return true, nil
	}
	if !account.DeletionTimestamp.IsZero() {
		return false, nil
	}
	image, secret := r.cleanupConfig(&account)
	if image == "" || secret == "" {
		return false, r.setCleanupCondition(ctx, toolset, ReasonCleanupBlocked, fmt.Sprintf(
			"sandbox cleanup requires a dispatcher image and OpenShell gateway Secret; configure the operator, "+
				"or set the %s=true annotation on the toolset to release it without sandbox cleanup", skipSandboxCleanupAnnotation))
	}
	if ready, err := r.cleanupJobAllowed(ctx, toolset, &account, secret); !ready || err != nil {
		return false, err
	}
	cleanup := newCleanupJob(toolset, key, image, secret)
	if err := r.Create(ctx, cleanup); err == nil {
		r.recordToolsetEvent(toolset, corev1.EventTypeNormal, "CleanupJobCreated", "CreateCleanupJob", "Created a Job to clean up toolset sandboxes")
		return false, r.setCleanupCondition(ctx, toolset, ReasonCleanupInProgress, cleanupInProgressMessage)
	} else if !apierrors.IsAlreadyExists(err) {
		return false, fmt.Errorf("creating sandbox cleanup Job: %w", err)
	}
	return false, nil
}

const cleanupInProgressMessage = "a Job is removing the sandboxes of the toolset"

// cleanupConfig returns the cleanup image and gateway Secret recorded on the
// dispatcher ServiceAccount. Dispatchers provisioned before these annotations
// can still be cleaned up with the current configuration.
func (r *MCPToolsetReconciler) cleanupConfig(account *corev1.ServiceAccount) (image, secret string) {
	image = account.Annotations[cleanupImageAnnotation]
	secret = account.Annotations[cleanupGatewaySecretAnnotation]
	if image == "" {
		image = r.DispatcherImage
	}
	if secret == "" {
		secret = r.OpenShellConfigSecret
	}
	return image, secret
}

// cleanupJobSucceeded also accepts SuccessCriteriaMet, which a Job reports
// before Complete while its pods terminate.
func cleanupJobSucceeded(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if (condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobSuccessCriteriaMet) &&
			condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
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
			// A fresh Job retries a terminal failure after a backoff, up to
			// cleanupMaxAttempts. Do not retry until its prior pods stop.
			attempts, err := r.recordCleanupFailure(ctx, toolset, job, account)
			if err != nil {
				return err
			}
			message := "Sandbox cleanup failed"
			switch {
			case attempts >= cleanupMaxAttempts:
				message = fmt.Sprintf("Sandbox cleanup attempt %d of %d failed; no further attempts", attempts, cleanupMaxAttempts)
			case attempts > 0:
				message = fmt.Sprintf("Sandbox cleanup attempt %d of %d failed and will be retried", attempts, cleanupMaxAttempts)
			}
			return r.deleteFinishedCleanupJob(ctx, toolset, job, corev1.EventTypeWarning, "CleanupJobFailed", message)
		}
	}
	// Also repairs the condition if the status write after creating the Job failed.
	return r.setCleanupCondition(ctx, toolset, ReasonCleanupInProgress, cleanupInProgressMessage)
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
					// Explicit requests and limits let a ResourceQuota admit the pod.
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("10m"),
							corev1.ResourceMemory: resource.MustParse("64Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("128Mi"),
						},
					},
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

// cleanupJobAllowed reports whether a new cleanup Job may start. It refuses
// after cleanupMaxAttempts failures, during the backoff after a failure, and
// while the gateway Secret is missing, because the pod could never start. Each
// case is reported on the Ready condition of the deleted toolset.
func (r *MCPToolsetReconciler) cleanupJobAllowed(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, account *corev1.ServiceAccount, secret string,
) (bool, error) {
	attempts := cleanupAttempts(account)
	if attempts >= cleanupMaxAttempts {
		return false, r.setCleanupCondition(ctx, toolset, ReasonCleanupFailed, fmt.Sprintf(
			"sandbox cleanup failed %d times and will not be retried; check the cleanup Job events and pod logs in namespace %s. "+
				"To retry, remove the %s annotation from ServiceAccount %s/%s. "+
				"To release the toolset without sandbox cleanup, set the %s=true annotation on it",
			attempts, account.Namespace, cleanupAttemptsAnnotation, account.Namespace, account.Name, skipSandboxCleanupAnnotation))
	}
	if attempts > 0 {
		last, err := time.Parse(time.RFC3339, account.Annotations[cleanupLastFailureAnnotation])
		if err == nil && time.Since(last) < cleanupBackoff(attempts) {
			return false, r.setCleanupCondition(ctx, toolset, ReasonCleanupRetrying, fmt.Sprintf(
				"sandbox cleanup attempt %d of %d failed; retrying after a backoff", attempts, cleanupMaxAttempts))
		}
	}
	if found, err := r.gatewaySecretExists(ctx, account.Namespace, secret); err != nil || found {
		return found, err
	}
	return false, r.setCleanupCondition(ctx, toolset, ReasonCleanupBlocked, fmt.Sprintf(
		"sandbox cleanup cannot start because OpenShell gateway Secret %s/%s is missing; restore it, "+
			"or set the %s=true annotation on the toolset to release it without sandbox cleanup",
		account.Namespace, secret, skipSandboxCleanupAnnotation))
}

// gatewaySecretExists reads only the metadata of the gateway Secret, because
// only its existence matters.
func (r *MCPToolsetReconciler) gatewaySecretExists(ctx context.Context, namespace, name string) (bool, error) {
	gatewaySecret := &metav1.PartialObjectMetadata{}
	gatewaySecret.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, gatewaySecret); err != nil {
		if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("reading OpenShell gateway Secret for sandbox cleanup: %w", err)
		}
		return false, nil
	}
	return true, nil
}

// cleanupBackoff is the wait after the given number of failed attempts.
func cleanupBackoff(attempts int) time.Duration {
	backoff := cleanupBaseBackoff
	for i := 1; i < attempts && backoff < cleanupMaxBackoff; i++ {
		backoff *= 2
	}
	return min(backoff, cleanupMaxBackoff)
}

func cleanupAttempts(account *corev1.ServiceAccount) int {
	attempts, err := strconv.Atoi(account.Annotations[cleanupAttemptsAnnotation])
	if err != nil || attempts < 0 {
		return 0
	}
	return attempts
}

// recordCleanupFailure counts a failed cleanup Job once on the dispatcher
// ServiceAccount and returns the number of failed attempts.
func (r *MCPToolsetReconciler) recordCleanupFailure(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, job *batchv1.Job, account *corev1.ServiceAccount,
) (int, error) {
	attempts := cleanupAttempts(account)
	if !dispatcherOwnedBy(account, toolset) || !account.DeletionTimestamp.IsZero() || account.Annotations[cleanupFailedJobAnnotation] == string(job.UID) {
		return attempts, nil
	}
	attempts++
	if account.Annotations == nil {
		account.Annotations = map[string]string{}
	}
	account.Annotations[cleanupAttemptsAnnotation] = strconv.Itoa(attempts)
	account.Annotations[cleanupLastFailureAnnotation] = time.Now().UTC().Format(time.RFC3339)
	account.Annotations[cleanupFailedJobAnnotation] = string(job.UID)
	if err := r.Update(ctx, account); err != nil {
		return 0, fmt.Errorf("recording failed sandbox cleanup attempt: %w", err)
	}
	return attempts, nil
}

// cleanupStalled reports whether sandbox cleanup has failed at least once or
// cannot start now. Only then does the skip annotation take effect, so that it
// cannot bypass a cleanup that has not been tried. The attempt count lives in
// the operator namespace and the condition in the status subresource. Only the
// dispatcher ServiceAccount of this toolset counts attempts, so a foreign one
// cannot authorize the skip. A Job that exists has started, so cleanup is not
// blocked.
func (r *MCPToolsetReconciler) cleanupStalled(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, account *corev1.ServiceAccount, jobExists bool,
) (bool, error) {
	if !dispatcherOwnedBy(account, toolset) {
		return false, nil
	}
	if cleanupAttempts(account) > 0 {
		return true, nil
	}
	condition := meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)
	if jobExists || condition == nil || condition.Reason != ReasonCleanupBlocked {
		return false, nil
	}
	// The condition may be stale, so check that cleanup is still blocked.
	image, secret := r.cleanupConfig(account)
	if image == "" || secret == "" {
		return true, nil
	}
	found, err := r.gatewaySecretExists(ctx, account.Namespace, secret)
	return !found, err
}

// setCleanupCondition reports why a deleted toolset still waits for sandbox
// cleanup. It writes status only on a change and emits a Warning event when
// cleanup becomes blocked or fails for good.
func (r *MCPToolsetReconciler) setCleanupCondition(ctx context.Context, toolset *mcpv1alpha1.MCPToolset, reason, message string) error {
	previous := meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)
	newReason := previous == nil || previous.Reason != reason
	if !meta.SetStatusCondition(&toolset.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeReady,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: toolset.Generation,
	}) {
		return nil
	}
	toolset.Status.ExecuteEndpoint = ""
	if _, err := r.updateStatus(ctx, toolset); err != nil {
		return client.IgnoreNotFound(err)
	}
	if newReason && (reason == ReasonCleanupBlocked || reason == ReasonCleanupFailed) {
		r.recordToolsetEvent(toolset, corev1.EventTypeWarning, reason, "CleanUpSandboxes", message)
	}
	return nil
}

// releaseWithoutSandboxCleanup stops any cleanup Job and deletes the remaining
// dispatcher resources of a toolset whose dispatcher has stopped, so that the
// finalizer can be removed when cleanup cannot succeed.
func (r *MCPToolsetReconciler) releaseWithoutSandboxCleanup(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, job *batchv1.Job,
) (bool, error) {
	// Keep the finalizer until the pods of the Job have stopped, because a
	// cleanup pod that outlives it could delete the sandboxes of a toolset
	// recreated with the same name. The ServiceAccount keeps the attempt count
	// until then, so the skip stays authorized.
	if job != nil {
		if job.DeletionTimestamp.IsZero() {
			err := r.Delete(ctx, job, cleanupDeletePreconditions(job), client.PropagationPolicy(metav1.DeletePropagationForeground))
			if client.IgnoreNotFound(err) != nil {
				return false, fmt.Errorf("deleting sandbox cleanup Job: %w", err)
			}
		}
		return false, r.setCleanupCondition(ctx, toolset, ReasonCleanupInProgress, fmt.Sprintf(
			"waiting for the pods of cleanup Job %s/%s to stop before releasing the toolset without sandbox cleanup",
			job.Namespace, job.Name))
	}
	if err := r.deleteDispatcherObjects(ctx, toolset, dispatcherPropagation, &corev1.ServiceAccount{}); err != nil {
		return false, fmt.Errorf("deleting dispatcher ServiceAccount: %w", err)
	}
	r.recordToolsetEvent(toolset, corev1.EventTypeWarning, "SandboxCleanupSkipped", "SkipSandboxCleanup", fmt.Sprintf(
		"Released without sandbox cleanup because of the %s annotation. Sandboxes labelled %s=%s,%s=%s,%s=%s,%s=%s may remain on the OpenShell gateway and must be deleted manually",
		skipSandboxCleanupAnnotation, labelManagedBy, managedByValue, labelComponent, sandboxComponent,
		labelToolset, toolsetLabelValue(toolset.Name), labelToolsetNamespace, toolsetLabelValue(toolset.Namespace)))
	return true, nil
}
