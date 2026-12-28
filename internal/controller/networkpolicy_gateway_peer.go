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

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

// namespaceNameLabel is the immutable label Kubernetes sets on every
// namespace, holding the namespace's own name. Selecting on it lets an
// ingress peer target a namespace without the operator having to label it.
const namespaceNameLabel = "kubernetes.io/metadata.name"

// NamespaceNamePeer builds an ingress peer that selects an entire namespace by
// its immutable kubernetes.io/metadata.name label, so the operator can target a
// namespace without having to label it first. Callers may narrow the result
// further by setting PodSelector on the returned peer.
func NamespaceNamePeer(namespace string) networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{namespaceNameLabel: namespace},
		},
	}
}

// gatewayIngressPeers returns the ingress peers reported on the MCPServer's
// MCPGatewayBinding status.ingressSources. The binding is owned by the
// MCPServer, so a status change re-triggers this reconcile.
//
// The peers are returned under the restricted posture, and under the open
// posture when IngressFrom is set. The result is nil when the open posture has
// an empty IngressFrom, the server is not gateway-routed, the binding does not
// exist yet or is not controlled by this MCPServer, or the provider has not
// reported a valid ingress source.
//
// A read error other than NotFound is returned. Collapsing it to an empty peer
// list would drop a gateway source that is already on the policy, so the
// caller leaves the current policy unchanged until the next reconcile.
func (r *MCPServerReconciler) gatewayIngressPeers(
	ctx context.Context,
	mcpServer *mcpv1.MCPServer,
) ([]networkingv1.NetworkPolicyPeer, error) {
	if !admitsDerivedIngressPeers(r.NetworkPolicyDefaultPosture, mcpServer) {
		return nil, nil
	}
	if mcpServer.Spec.Gateway == nil {
		return nil, nil
	}

	binding := &mcpv1alpha1.MCPGatewayBinding{}
	key := client.ObjectKey{Name: gatewayBindingName(mcpServer.Name), Namespace: mcpServer.Namespace}
	if err := r.Get(ctx, key, binding); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading MCPGatewayBinding for MCPServer %q: %w", mcpServer.Name, err)
	}
	if !metav1.IsControlledBy(binding, mcpServer) {
		return nil, nil
	}

	logger := log.FromContext(ctx)
	var peers []networkingv1.NetworkPolicyPeer
	for i, source := range binding.Status.IngressSources {
		// A malformed source would make every NetworkPolicy apply fail, so it is
		// skipped instead of blocking the remaining sources.
		if verr := validateNetworkPolicyPeer(source, "status.ingressSources", i); verr != nil {
			logger.Info("Ignoring invalid gateway ingress source", keyName, mcpServer.Name, "reason", verr.Message)
			if r.Recorder != nil {
				r.Recorder.Eventf(mcpServer, nil, corev1.EventTypeWarning, EventReasonInvalidGatewayIngressSource,
					eventActionGatewayIngressSourceSkipped,
					"Ignoring invalid ingress source reported on MCPGatewayBinding %q: %s", binding.Name, verr.Message)
			}
			continue
		}
		peers = append(peers, *source.DeepCopy())
	}
	if len(peers) == 0 {
		logger.Info("Gateway reported no ingress sources yet", keyName, mcpServer.Name)
		return nil, nil
	}
	return peers, nil
}
