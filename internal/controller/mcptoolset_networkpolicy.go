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
	"maps"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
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
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, netpol, func() error {
		if netpol.ResourceVersion != "" && !dispatcherOwnedBy(netpol, toolset) && dispatcherPolicyRecoverable(toolset, netpol) {
			log.FromContext(ctx).Info("Restoring the ownership metadata of the dispatcher NetworkPolicy",
				"networkPolicy", client.ObjectKeyFromObject(netpol))
			r.recordToolsetEvent(toolset, corev1.EventTypeNormal, "NetworkPolicyAdopted", "AdoptDispatcherNetworkPolicy",
				"Restored the ownership metadata of the dispatcher NetworkPolicy")
			applyDispatcherMetadata(toolset, netpol)
		}
		if err := setDispatcherMetadata(toolset, netpol); err != nil {
			return err
		}
		netpol.Spec = dispatcherNetworkPolicySpec(toolset, r.NetworkPolicyDefaultPosture)
		return nil
	})
	return err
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
