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
	"io"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/skillcollection"
)

const (
	ConditionTypeReady = "Ready"
)

// Reasons for skill collection resolution conditions.
const (
	skillReasonResolved               = "Resolved"
	skillReasonCredentialsUnavailable = "CredentialsUnavailable"
	skillReasonInvalidCredentials     = "InvalidCredentials"
	skillReasonInvalidContent         = "InvalidContent"
	skillReasonResolutionFailed       = "ResolutionFailed"
	skillReasonInspecting             = "Inspecting"
)

// MCPSkillCollectionReconciler reconciles a MCPSkillCollection object
type MCPSkillCollectionReconciler struct {
	client.Client
	APIReader          client.Reader
	Resolver           skillcollection.Resolver
	IndexerImage       string
	ReadInspectionLogs func(context.Context, *corev1.Pod) (io.ReadCloser, error)
}

// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpskillcollections,verbs=get;list;watch
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpskillcollections/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpskillcollections/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=batch,resources=jobs/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/log,verbs=get
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete

// Reconcile resolves a source once for each generation. Successful resolutions
// remain pinned across restarts, Secret changes, and mutable-tag changes.
func (r *MCPSkillCollectionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	collection := &mcpv1alpha1.MCPSkillCollection{}
	if err := r.APIReader.Get(ctx, req.NamespacedName, collection); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	jobs, err := r.collectionInspectionJobs(ctx, collection)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !collection.DeletionTimestamp.IsZero() || collectionResolved(collection) || collectionContentInvalid(collection) {
		return ctrl.Result{}, r.deleteInspectionJobs(ctx, jobs)
	}
	job, err := r.currentInspectionJob(ctx, collection, jobs)
	if err != nil {
		return ctrl.Result{}, err
	}

	secrets, err := r.collectionPullSecrets(ctx, collection)
	if err != nil {
		return r.handleCollectionReferenceFailure(ctx, collection, err)
	}

	if job == nil {
		if r.IndexerImage == "" {
			return r.publishCollectionProgress(ctx, collection, "IndexerNotConfigured", "Configure --skills-indexer-image to inspect collections")
		}
		resolved, err := r.Resolver.Resolve(ctx, skillcollection.ResolveRequest{Spec: collection.Spec, PullSecrets: secrets})
		if err != nil {
			return r.handleCollectionResolutionFailure(ctx, collection, err)
		}
		// Reuse an already inspected image and path when only other spec fields,
		// such as pull Secret references, changed.
		if previous := collection.Status.ResolvedContent; previous != nil && previous.Revision == resolved.Revision {
			return r.publishResolvedCollection(ctx, collection, previous, jobs)
		}
		job, err = r.createInspectionJob(ctx, collection, resolved)
		if err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.ensureInspectionNetworkPolicy(ctx, job); err != nil {
		return ctrl.Result{}, err
	}
	return r.reconcileCollectionInspection(ctx, collection, job)
}

func (r *MCPSkillCollectionReconciler) reconcileCollectionInspection(ctx context.Context, collection *mcpv1alpha1.MCPSkillCollection, job *batchv1.Job) (ctrl.Result, error) {
	if inspectionJobCondition(job, batchv1.JobFailed) {
		result, err := r.handleCollectionResolutionFailure(ctx, collection, r.inspectionFailure(ctx, job))
		if err != nil {
			// Retain execution failures for diagnosis. The Job TTL also bounds
			// their lifetime and allows a later attempt after cleanup.
			return result, err
		}
		return result, r.deleteInspectionJobs(ctx, []batchv1.Job{*job})
	}
	if !inspectionJobCondition(job, batchv1.JobComplete) {
		return r.publishCollectionProgress(ctx, collection, skillReasonInspecting, "Waiting for inspection Job "+job.Name)
	}
	resolved, err := inspectionResolution(job, collection.Spec.Path)
	if err != nil {
		return ctrl.Result{}, err
	}
	resolved.Skills, err = r.readInspectionResult(ctx, job)
	if err != nil {
		return ctrl.Result{}, err
	}
	return r.publishResolvedCollection(ctx, collection, resolved, []batchv1.Job{*job})
}

func (r *MCPSkillCollectionReconciler) publishResolvedCollection(ctx context.Context, collection *mcpv1alpha1.MCPSkillCollection, resolved *mcpv1alpha1.ResolvedSkillCollection, jobs []batchv1.Job) (ctrl.Result, error) {
	accepted := newCondition(ConditionTypeAccepted, metav1.ConditionTrue, ReasonValid,
		"Source configuration and references accepted", collection.Generation)
	ready := newCondition(ConditionTypeReady, metav1.ConditionTrue, skillReasonResolved,
		"Collection content resolved and validated", collection.Generation)
	status := collectionStatus(collection.Generation, resolved, accepted, ready)

	if err := r.applyCollectionStatus(ctx, collection, status); err != nil {
		return ctrl.Result{}, err
	}

	log.FromContext(ctx).Info("Resolved skill collection", "revision", resolved.Revision, "skills", len(resolved.Skills))
	return ctrl.Result{}, r.deleteInspectionJobs(ctx, jobs)
}

func (r *MCPSkillCollectionReconciler) publishCollectionProgress(ctx context.Context, collection *mcpv1alpha1.MCPSkillCollection, reason, message string) (ctrl.Result, error) {
	accepted := newCondition(ConditionTypeAccepted, metav1.ConditionTrue, ReasonValid,
		"Source configuration and references accepted", collection.Generation)
	ready := newCondition(ConditionTypeReady, metav1.ConditionFalse, reason, message, collection.Generation)
	err := r.applyCollectionStatus(ctx, collection, collectionStatus(collection.Generation, nil, accepted, ready))
	return ctrl.Result{RequeueAfter: 30 * time.Second}, err
}

func collectionContentInvalid(collection *mcpv1alpha1.MCPSkillCollection) bool {
	ready := meta.FindStatusCondition(collection.Status.Conditions, ConditionTypeReady)
	return ready != nil && ready.ObservedGeneration == collection.Generation &&
		ready.Status == metav1.ConditionFalse && ready.Reason == skillReasonInvalidContent
}

func collectionResolved(collection *mcpv1alpha1.MCPSkillCollection) bool {
	return collection.Status.ObservedGeneration == collection.Generation &&
		collection.Status.ResolvedContent != nil &&
		meta.IsStatusConditionTrue(collection.Status.Conditions, ConditionTypeReady)
}

func (r *MCPSkillCollectionReconciler) collectionPullSecrets(ctx context.Context, collection *mcpv1alpha1.MCPSkillCollection) ([]corev1.Secret, error) {
	source := collection.Spec.Source.OCIImage
	if source == nil {
		return nil, nil
	}
	secrets := make([]corev1.Secret, 0, len(source.ImagePullSecrets))
	for _, ref := range source.ImagePullSecrets {
		secret := corev1.Secret{}
		key := client.ObjectKey{Namespace: collection.Namespace, Name: ref.Name}
		if err := r.APIReader.Get(ctx, key, &secret); err != nil {
			return nil, fmt.Errorf("read image pull Secret %s: %w", key, err)
		}
		secrets = append(secrets, secret)
	}
	return secrets, nil
}

func (r *MCPSkillCollectionReconciler) handleCollectionReferenceFailure(
	ctx context.Context,
	collection *mcpv1alpha1.MCPSkillCollection,
	referenceErr error,
) (ctrl.Result, error) {
	accepted := newCondition(ConditionTypeAccepted, metav1.ConditionFalse, skillReasonCredentialsUnavailable,
		referenceErr.Error(), collection.Generation)
	ready := newCondition(ConditionTypeReady, metav1.ConditionFalse, skillReasonCredentialsUnavailable,
		"Image pull Secrets must be available before resolving the collection", collection.Generation)

	if err := r.applyCollectionStatus(ctx, collection, collectionStatus(collection.Generation, nil, accepted, ready)); err != nil {
		return ctrl.Result{}, err
	}
	if apierrors.IsNotFound(referenceErr) {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, referenceErr
}

func (r *MCPSkillCollectionReconciler) handleCollectionResolutionFailure(
	ctx context.Context,
	collection *mcpv1alpha1.MCPSkillCollection,
	resolveErr error,
) (ctrl.Result, error) {
	accepted := newCondition(ConditionTypeAccepted, metav1.ConditionTrue, ReasonValid,
		"Source configuration and references accepted", collection.Generation)
	reason := skillReasonResolutionFailed

	switch {
	case errors.Is(resolveErr, skillcollection.ErrInvalidCredentials):
		reason = skillReasonInvalidCredentials
		accepted = newCondition(ConditionTypeAccepted, metav1.ConditionFalse, reason,
			resolveErr.Error(), collection.Generation)
	case errors.Is(resolveErr, skillcollection.ErrInvalidContent):
		reason = skillReasonInvalidContent
	}

	ready := newCondition(ConditionTypeReady, metav1.ConditionFalse, reason,
		resolveErr.Error(), collection.Generation)
	status := collectionStatus(collection.Generation, nil, accepted, ready)
	if err := r.applyCollectionStatus(ctx, collection, status); err != nil {
		return ctrl.Result{}, err
	}
	if skillcollection.Retryable(resolveErr) {
		return ctrl.Result{}, resolveErr
	}
	return ctrl.Result{}, nil
}
