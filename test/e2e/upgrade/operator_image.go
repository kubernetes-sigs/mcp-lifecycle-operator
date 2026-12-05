//go:build e2e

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

package upgrade

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/envconf"

	framework "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
)

const operatorManagerContainer = "manager"

// ObserveOperatorImage freshly discovers the operator and returns the manager
// image reference only after its Deployment rollout and ready Pods agree.
func ObserveOperatorImage(ctx context.Context, cfg *envconf.Config) (string, error) {
	if cfg == nil {
		return "", fmt.Errorf("operator image observation requires an e2e config")
	}
	restConfig := cfg.Client().RESTConfig()
	if restConfig == nil {
		return "", fmt.Errorf("operator image observation requires a REST config")
	}
	discoveryClient, err := klient.New(rest.CopyConfig(restConfig))
	if err != nil {
		return "", fmt.Errorf("create operator discovery client: %w", err)
	}
	discoveryConfig := independentDiscoveryConfig(cfg, discoveryClient)
	operator, err := framework.DiscoverOperator(ctx, discoveryConfig)
	if err != nil {
		return "", fmt.Errorf("discover operator: %w", err)
	}
	if operator.Namespace == "" {
		return "", fmt.Errorf("operator discovery returned an empty namespace")
	}
	client, err := kubernetes.NewForConfig(rest.CopyConfig(restConfig))
	if err != nil {
		return "", fmt.Errorf("create operator image client: %w", err)
	}
	return observeOperatorImage(ctx, client, operator.Namespace)
}

func observeOperatorImage(ctx context.Context, client kubernetes.Interface, namespace string) (string, error) {
	deployments, err := client.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{LabelSelector: framework.OperatorControllerSelector})
	if err != nil {
		return "", fmt.Errorf("list operator Deployments in %s: %w", namespace, err)
	}
	if len(deployments.Items) != 1 {
		return "", fmt.Errorf("expected one operator Deployment in %s, found %d", namespace, len(deployments.Items))
	}
	deployment := &deployments.Items[0]
	if deployment.UID == "" {
		return "", fmt.Errorf("operator Deployment %s/%s has no UID for owner verification", namespace, deployment.Name)
	}
	image := namedContainerImage(deployment.Spec.Template.Spec.Containers, operatorManagerContainer)
	if image == "" {
		return "", fmt.Errorf("operator Deployment %s/%s has no nonempty %q image", namespace, deployment.Name, operatorManagerContainer)
	}
	if deployment.DeletionTimestamp != nil {
		return "", fmt.Errorf("operator Deployment %s/%s is deleting", namespace, deployment.Name)
	}

	desired := int32(1)
	if deployment.Spec.Replicas != nil {
		desired = *deployment.Spec.Replicas
	}
	if desired < 1 {
		return "", fmt.Errorf("operator Deployment %s/%s has no desired replicas", namespace, deployment.Name)
	}
	if deployment.Status.ObservedGeneration < deployment.Generation || deployment.Status.Replicas != desired || deployment.Status.UpdatedReplicas != desired || deployment.Status.ReadyReplicas < desired || deployment.Status.AvailableReplicas < desired {
		return "", fmt.Errorf("operator Deployment %s/%s rollout is not settled: observedGeneration=%d generation=%d replicas=%d updated=%d ready=%d available=%d desired=%d",
			namespace, deployment.Name, deployment.Status.ObservedGeneration, deployment.Generation,
			deployment.Status.Replicas, deployment.Status.UpdatedReplicas, deployment.Status.ReadyReplicas, deployment.Status.AvailableReplicas, desired)
	}
	if deployment.Spec.Selector == nil || (len(deployment.Spec.Selector.MatchLabels) == 0 && len(deployment.Spec.Selector.MatchExpressions) == 0) {
		return "", fmt.Errorf("operator Deployment %s/%s has an empty pod selector", namespace, deployment.Name)
	}
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		return "", fmt.Errorf("invalid operator Deployment selector: %w", err)
	}

	replicasets, err := client.AppsV1().ReplicaSets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("list operator ReplicaSets in %s: %w", namespace, err)
	}
	ownedReplicaSets := make(map[string]struct{})
	for i := range replicasets.Items {
		rs := &replicasets.Items[i]
		if rs.UID != "" && controllerOwnerUID(rs.OwnerReferences, "Deployment", deployment.UID) {
			ownedReplicaSets[string(rs.UID)] = struct{}{}
		}
	}

	pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return "", fmt.Errorf("list operator Pods in %s: %w", namespace, err)
	}
	ready := int32(0)
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning || !podReady(pod) {
			continue
		}
		owner := controllerOwner(pod.OwnerReferences, "ReplicaSet")
		if owner == nil {
			continue
		}
		if _, ok := ownedReplicaSets[string(owner.UID)]; !ok {
			continue
		}
		if err := verifyRunningManagerImage(pod, image); err != nil {
			return "", err
		}
		ready++
	}
	if ready < desired {
		return "", fmt.Errorf("operator Deployment %s/%s has %d ready owned manager Pods, expected at least %d", namespace, deployment.Name, ready, desired)
	}
	return image, nil
}

func verifyRunningManagerImage(pod *corev1.Pod, image string) error {
	podImage := namedContainerImage(pod.Spec.Containers, operatorManagerContainer)
	if podImage != image {
		return fmt.Errorf("ready operator Pod %s/%s manager image %q does not match Deployment image %q", pod.Namespace, pod.Name, podImage, image)
	}
	status := namedContainerStatus(pod.Status.ContainerStatuses, operatorManagerContainer)
	if status == nil || !status.Ready || status.State.Running == nil || status.Image == "" {
		return fmt.Errorf("ready operator Pod %s/%s has no running %q container status with an image", pod.Namespace, pod.Name, operatorManagerContainer)
	}
	if status.Image != image {
		return fmt.Errorf("ready operator Pod %s/%s manager runtime image %q does not match requested image %q", pod.Namespace, pod.Name, status.Image, image)
	}
	return nil
}

func namedContainerImage(containers []corev1.Container, name string) string {
	for _, container := range containers {
		if container.Name == name {
			return container.Image
		}
	}
	return ""
}

func namedContainerStatus(statuses []corev1.ContainerStatus, name string) *corev1.ContainerStatus {
	for i := range statuses {
		if statuses[i].Name == name {
			return &statuses[i]
		}
	}
	return nil
}

func independentDiscoveryConfig(cfg *envconf.Config, client klient.Client) *envconf.Config {
	// Config's scalar fields and immutable regexes can be copied. Replace the
	// client (whose Resources wrapper is mutable) and copy both label maps.
	copy := *cfg
	copy.WithClient(client).WithLabels(copyLabelFilters(cfg.Labels())).WithSkipLabels(copyLabelFilters(cfg.SkipLabels()))
	return &copy
}

func copyLabelFilters(labels map[string][]string) map[string][]string {
	copy := make(map[string][]string, len(labels))
	for key, values := range labels {
		copy[key] = append([]string(nil), values...)
	}
	return copy
}

func podReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func controllerOwner(refs []metav1.OwnerReference, kind string) *metav1.OwnerReference {
	for i := range refs {
		if refs[i].Kind == kind && refs[i].Controller != nil && *refs[i].Controller {
			return &refs[i]
		}
	}
	return nil
}

func controllerOwnerUID(refs []metav1.OwnerReference, kind string, uid types.UID) bool {
	owner := controllerOwner(refs, kind)
	return owner != nil && owner.UID == uid
}
