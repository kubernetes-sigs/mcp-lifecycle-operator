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
	"maps"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

// reconcileDispatcherNetworkPolicy creates or updates the ingress
// NetworkPolicy of a toolset's dispatcher in the dispatcher namespace. It runs
// before the dispatcher workload is created, so the dispatcher pods never
// serve without it.
//
// Like the operand policy of an MCPServer, the policy always exists and the
// default posture selects its ingress sources. Under the restricted posture it
// admits only pods in the toolset's namespace. MCPServer policies under that
// posture admit the dispatcher, so without this policy a pod in another
// namespace could use the dispatcher to reach those servers. Under the open
// posture it admits any source on the dispatcher port, the historical
// behavior. Caller authentication and authorization apply in both postures.
//
// The policy restricts ingress only. The dispatcher needs egress to the
// OpenShell gateway, its MCP servers, and the Kubernetes API for access
// reviews.
func (r *MCPToolsetReconciler) reconcileDispatcherNetworkPolicy(ctx context.Context, toolset *mcpv1alpha1.MCPToolset) error {
	netpol := &networkingv1.NetworkPolicy{
		Name:      dispatcherName(toolset.Namespace, toolset.Name),
		Namespace: r.DispatcherNamespace,
	}
	adopted := false
	operation, err := controllerutil.CreateOrUpdate(ctx, r.Client, netpol, func() error {
		adopted = netpol.ResourceVersion != "" && !dispatcherOwnedBy(netpol, toolset) && dispatcherPolicyRecoverable(toolset, netpol)
		if adopted {
			applyDispatcherMetadata(toolset, netpol)
		}
		if err := setDispatcherMetadata(toolset, netpol); err != nil {
			return err
		}
		netpol.Spec = dispatcherNetworkPolicySpec(toolset, r.NetworkPolicyDefaultPosture)
		return nil
	})
	if errors.Is(err, errDispatcherResourceCollision) {
		return r.confirmPolicyCollision(ctx, toolset, client.ObjectKeyFromObject(netpol), err)
	}
	if err != nil {
		return err
	}
	// Report the adoption only once the restored metadata is stored, not on
	// every attempt that fails to write it.
	if adopted && operation == controllerutil.OperationResultUpdated {
		log.FromContext(ctx).Info("Restored the ownership metadata of the dispatcher NetworkPolicy",
			"networkPolicy", client.ObjectKeyFromObject(netpol))
		r.recordToolsetEvent(toolset, corev1.EventTypeNormal, "NetworkPolicyAdopted", "AdoptDispatcherNetworkPolicy",
			"Restored the ownership metadata of the dispatcher NetworkPolicy")
	}
	return nil
}

// confirmPolicyCollision confirms an ownership collision that the cache
// reported with a live read. The cache can still show an earlier owner of a
// policy that is already the dispatcher policy of toolset, and withdrawing
// the dispatcher for that would interrupt it until the cache catches up.
// Only a live policy that is owned by toolset, or recoverable, turns the
// collision into a transient error that keeps the dispatcher serving. A
// collision that the live read cannot rule out stays persistent.
func (r *MCPToolsetReconciler) confirmPolicyCollision(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, key client.ObjectKey, collision error,
) error {
	var live networkingv1.NetworkPolicy
	if err := r.APIReader.Get(ctx, key, &live); err != nil {
		return errors.Join(collision, fmt.Errorf("confirming the owner of dispatcher NetworkPolicy %s: %w", key, err))
	}
	if dispatcherOwnedBy(&live, toolset) || dispatcherPolicyRecoverable(toolset, &live) {
		return fmt.Errorf("the cache shows an outdated owner of dispatcher NetworkPolicy %s", key)
	}
	return collision
}

// persistentPolicyError reports whether a dispatcher NetworkPolicy error
// cannot clear by retrying alone: a same-name policy that belongs to someone
// else, or a write that the API server or an admission controller denies.
// The dispatcher must not keep serving under an outdated or missing policy
// while such an error persists.
func persistentPolicyError(err error) bool {
	return errors.Is(err, errDispatcherResourceCollision) || apierrors.IsForbidden(err) || apierrors.IsInvalid(err)
}

// dispatcherPolicyFailed reports a NetworkPolicy error. A transient error
// keeps a current dispatcher serving and is retried. A persistent one
// withdraws the dispatcher.
func (r *MCPToolsetReconciler) dispatcherPolicyFailed(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, policyErr error,
) (ctrl.Result, error) {
	if persistentPolicyError(policyErr) {
		return r.stopDispatcherForPolicyError(ctx, toolset, policyErr)
	}
	return r.markTransientFailure(ctx, toolset, ReasonDispatcherError,
		fmt.Sprintf("reconciling dispatcher NetworkPolicy: %v", policyErr), policyErr)
}

// stopDispatcherForPolicyError withdraws the dispatcher of toolset after a
// persistent NetworkPolicy error and retries the policy with backoff.
func (r *MCPToolsetReconciler) stopDispatcherForPolicyError(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, policyErr error,
) (ctrl.Result, error) {
	message := fmt.Sprintf("reconciling dispatcher NetworkPolicy: %v; execution is withdrawn until the policy can be applied", policyErr)
	cause := policyErr
	if err := r.disableExecution(ctx, toolset); err != nil {
		cause = errors.Join(cause, err)
	}
	return r.markTransientFailure(ctx, toolset, ReasonDispatcherError, message, cause)
}

// repairServingDispatcherPolicy brings the NetworkPolicy of an existing
// dispatcher up to date before any backend read can return early, so a
// backend outage does not leave policy drift unrepaired. A new dispatcher
// gets its policy later, before its workload is created. It reports whether
// the policy is current. A transient error is only logged here: the later
// policy step retries it after an obsolete dispatcher was stopped. A
// persistent error is returned.
func (r *MCPToolsetReconciler) repairServingDispatcherPolicy(ctx context.Context, toolset *mcpv1alpha1.MCPToolset) (bool, error) {
	if r.DispatcherNamespace == "" {
		return false, nil
	}
	var deploy appsv1.Deployment
	key := client.ObjectKey{Namespace: r.DispatcherNamespace, Name: dispatcherName(toolset.Namespace, toolset.Name)}
	if err := r.Get(ctx, key, &deploy); err != nil || !dispatcherOwnedBy(&deploy, toolset) || !deploy.DeletionTimestamp.IsZero() {
		return false, nil
	}
	err := r.reconcileDispatcherNetworkPolicy(ctx, toolset)
	if err == nil {
		return true, nil
	}
	if persistentPolicyError(err) {
		return false, err
	}
	log.FromContext(ctx).Info("Could not repair the dispatcher NetworkPolicy yet", "error", err.Error())
	return false, nil
}

// dispatcherPolicyRecoverable reports whether the ownership metadata of an
// existing policy with the dispatcher name of toolset can be restored. The
// name alone is not enough. The policy must select exactly the dispatcher pods
// of toolset, so rewriting it changes the ingress of no other workload, and
// it must not name a different manager, component, or toolset as its owner,
// nor carry owner references.
func dispatcherPolicyRecoverable(toolset *mcpv1alpha1.MCPToolset, netpol *networkingv1.NetworkPolicy) bool {
	selector := netpol.Spec.PodSelector
	if len(selector.MatchExpressions) > 0 ||
		!maps.Equal(selector.MatchLabels, dispatcherSelector(toolset.Namespace, toolset.Name)) {
		return false
	}
	return len(netpol.OwnerReferences) == 0 &&
		!metadataConflicts(netpol.Labels, dispatcherLabels(toolset.Namespace, toolset.Name)) &&
		!metadataConflicts(netpol.Annotations, dispatcherAnnotations(toolset))
}

// metadataConflicts reports whether got sets any key of want to a different value.
func metadataConflicts(got, want map[string]string) bool {
	for key, value := range want {
		if current, ok := got[key]; ok && current != value {
			return true
		}
	}
	return false
}

// dispatcherNetworkPolicySpec builds the desired dispatcher policy. It sets
// every field the API server would otherwise default, so a comparison with
// the live object detects real drift only.
func dispatcherNetworkPolicySpec(
	toolset *mcpv1alpha1.MCPToolset, posture NetworkPolicyDefaultPosture,
) networkingv1.NetworkPolicySpec {
	port := intstr.FromInt32(dispatcherPort)
	protocol := corev1.ProtocolTCP
	rule := networkingv1.NetworkPolicyIngressRule{
		Ports: []networkingv1.NetworkPolicyPort{{Port: &port, Protocol: &protocol}},
	}
	if posture == PostureRestricted {
		rule.From = []networkingv1.NetworkPolicyPeer{NamespaceNamePeer(toolset.Namespace)}
	}
	return networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: dispatcherSelector(toolset.Namespace, toolset.Name)},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		Ingress:     []networkingv1.NetworkPolicyIngressRule{rule},
	}
}
