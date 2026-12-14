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

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/skillcollection"
)

const (
	inspectionCollectionLabel = "mcp.x-k8s.io/skill-collection-uid"
	inspectionGenerationLabel = "mcp.x-k8s.io/skill-collection-generation"
	inspectionContainer       = "indexer"
	inspectionVolume          = "content"
	inspectionMount           = "/content"
)

func (r *MCPSkillCollectionReconciler) collectionInspectionJobs(ctx context.Context, collection *mcpv1alpha1.MCPSkillCollection) ([]batchv1.Job, error) {
	jobs := &batchv1.JobList{}
	if err := r.APIReader.List(ctx, jobs, client.InNamespace(collection.Namespace),
		client.MatchingLabels{inspectionCollectionLabel: string(collection.UID)}); err != nil {
		return nil, err
	}
	owned := make([]batchv1.Job, 0, len(jobs.Items))
	for _, job := range jobs.Items {
		if metav1.IsControlledBy(&job, collection) {
			owned = append(owned, job)
		}
	}
	return owned, nil
}

func (r *MCPSkillCollectionReconciler) deleteInspectionJobs(ctx context.Context, jobs []batchv1.Job) error {
	for _, job := range jobs {
		if err := r.Delete(ctx, &job, client.PropagationPolicy(metav1.DeletePropagationBackground),
			client.Preconditions{UID: &job.UID}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete inspection Job %s: %w", job.Name, err)
		}
	}
	return nil
}

// Keep one Job for the current generation. A running Job retains its pinned
// reference even if the source tag moves while inspection is in progress.
func (r *MCPSkillCollectionReconciler) currentInspectionJob(ctx context.Context, collection *mcpv1alpha1.MCPSkillCollection, jobs []batchv1.Job) (*batchv1.Job, error) {
	var current *batchv1.Job
	for _, job := range jobs {
		if current == nil && job.DeletionTimestamp.IsZero() &&
			job.Labels[inspectionGenerationLabel] == strconv.FormatInt(collection.Generation, 10) {
			current = job.DeepCopy()
			continue
		}
		if err := r.deleteInspectionJobs(ctx, []batchv1.Job{job}); err != nil {
			return nil, err
		}
	}
	return current, nil
}

func (r *MCPSkillCollectionReconciler) createInspectionJob(ctx context.Context, collection *mcpv1alpha1.MCPSkillCollection, resolved *mcpv1alpha1.ResolvedSkillCollection) (*batchv1.Job, error) {
	labels := map[string]string{
		inspectionCollectionLabel: string(collection.UID),
		inspectionGenerationLabel: strconv.FormatInt(collection.Generation, 10),
	}
	job := &batchv1.Job{
		GenerateName: collection.Name + "-", Namespace: collection.Namespace, Labels: labels,
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To[int32](0),
			ActiveDeadlineSeconds:   ptr.To[int64](300),
			TTLSecondsAfterFinished: ptr.To[int32](300),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: new(false),
					ImagePullSecrets:             collection.Spec.Source.OCIImage.ImagePullSecrets,
					NodeSelector:                 map[string]string{corev1.LabelOSStable: "linux"},
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   new(true),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name: inspectionContainer, Image: r.IndexerImage,
						Args: []string{"--content-dir=" + inspectionMount, "--collection-path=" + collection.Spec.Path},
						VolumeMounts: []corev1.VolumeMount{{
							Name: inspectionVolume, MountPath: inspectionMount, ReadOnly: true,
						}},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
						},
					}},
					Volumes: []corev1.Volume{{
						Name: inspectionVolume,
						Image: &corev1.ImageVolumeSource{
							Reference: resolved.OCIImage.Ref, PullPolicy: corev1.PullIfNotPresent,
						},
					}},
				},
			},
		},
	}
	if err := controllerutil.SetControllerReference(collection, job, r.Scheme()); err != nil {
		return nil, err
	}
	if err := r.Create(ctx, job); err != nil {
		return nil, err
	}
	return job, nil
}

func (r *MCPSkillCollectionReconciler) ensureInspectionNetworkPolicy(ctx context.Context, job *batchv1.Job) error {
	policy := &networkingv1.NetworkPolicy{Name: job.Name, Namespace: job.Namespace}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, policy, func() error {
		if err := controllerutil.SetControllerReference(job, policy, r.Scheme()); err != nil {
			return err
		}
		policy.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{batchv1.ControllerUidLabel: string(job.UID)}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		}
		return nil
	})
	return err
}

func inspectionResolution(job *batchv1.Job, directory string) (*mcpv1alpha1.ResolvedSkillCollection, error) {
	for _, volume := range job.Spec.Template.Spec.Volumes {
		if volume.Name == inspectionVolume && volume.Image != nil {
			return skillcollection.ResolvedImage(volume.Image.Reference, directory), nil
		}
	}
	return nil, fmt.Errorf("inspection Job %s has no content image volume", job.Name)
}

func inspectionJobCondition(job *batchv1.Job, conditionType batchv1.JobConditionType) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Type == conditionType && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}
