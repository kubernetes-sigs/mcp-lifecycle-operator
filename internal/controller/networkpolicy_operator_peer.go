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

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
)

// operatorIngressPeers returns the ingress peer for the operator controller
// pod. The operator connects to the operand to run the MCP verification
// handshake. The caller ORs this peer with the gateway and Code Mode peers.
//
// The peer is returned under the restricted posture, and under the open
// posture when IngressFrom is set. It returns nil when the open posture has an
// empty IngressFrom, or when the operator namespace or pod labels are unknown.
// A missing namespace or missing pod labels fails closed rather than admitting
// the whole operator namespace. The method reads only the reconciler identity
// and the server spec.
func (r *MCPServerReconciler) operatorIngressPeers(
	ctx context.Context,
	mcpServer *mcpv1.MCPServer,
) []networkingv1.NetworkPolicyPeer {
	if !admitsDerivedIngressPeers(r.NetworkPolicyDefaultPosture, mcpServer) {
		return nil
	}

	if r.OperatorNamespace == "" || len(r.OperatorPodLabels) == 0 {
		log.FromContext(ctx).V(1).Info(
			"Operator identity is unknown; no operator ingress peer is derived",
			keyName, mcpServer.Name,
		)
		return nil
	}

	peer := NamespaceNamePeer(r.OperatorNamespace)
	peer.PodSelector = &metav1.LabelSelector{
		MatchLabels: maps.Clone(r.OperatorPodLabels),
	}

	return []networkingv1.NetworkPolicyPeer{peer}
}
