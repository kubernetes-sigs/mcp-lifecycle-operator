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
	"encoding/json"
	"fmt"
	"io"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/skillcollection"
)

func (r *MCPSkillCollectionReconciler) inspectionPods(ctx context.Context, job *batchv1.Job) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := r.APIReader.List(ctx, pods, client.InNamespace(job.Namespace),
		client.MatchingLabels{batchv1.ControllerUidLabel: string(job.UID)}); err != nil {
		return nil, err
	}
	owned := make([]corev1.Pod, 0, len(pods.Items))
	for _, pod := range pods.Items {
		if metav1.IsControlledBy(&pod, job) {
			owned = append(owned, pod)
		}
	}
	return owned, nil
}

func (r *MCPSkillCollectionReconciler) readInspectionResult(ctx context.Context, job *batchv1.Job) ([]mcpv1alpha1.SkillInventoryEntry, error) {
	pods, err := r.inspectionPods(ctx, job)
	if err != nil {
		return nil, err
	}
	for _, pod := range pods {
		if pod.Status.Phase != corev1.PodSucceeded {
			continue
		}
		stream, err := r.ReadInspectionLogs(ctx, &pod)
		if err != nil {
			return nil, err
		}
		defer func() { _ = stream.Close() }()
		data, err := io.ReadAll(io.LimitReader(stream, skillcollection.MaxInventoryBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > skillcollection.MaxInventoryBytes {
			return nil, fmt.Errorf("inspection result exceeds %d bytes", skillcollection.MaxInventoryBytes)
		}
		var inventory []mcpv1alpha1.SkillInventoryEntry
		if err := json.Unmarshal(data, &inventory); err != nil {
			return nil, fmt.Errorf("decode inspection result: %w", err)
		}
		return inventory, nil
	}
	return nil, fmt.Errorf("inspection Job %s has no successful Pod", job.Name)
}

func (r *MCPSkillCollectionReconciler) inspectionFailure(ctx context.Context, job *batchv1.Job) error {
	pods, err := r.inspectionPods(ctx, job)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name != inspectionContainer || status.State.Terminated == nil {
				continue
			}
			terminated := status.State.Terminated
			if terminated.ExitCode == skillcollection.InvalidContentExitCode {
				return fmt.Errorf("%w: %s", skillcollection.ErrInvalidContent, terminated.Message)
			}
			return fmt.Errorf("inspection Job %s: indexer exited with code %d: %s", job.Name, terminated.ExitCode, terminated.Message)
		}
	}
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
			return fmt.Errorf("inspection Job %s: %s: %s", job.Name, condition.Reason, condition.Message)
		}
	}
	return fmt.Errorf("inspection Job %s failed", job.Name)
}
