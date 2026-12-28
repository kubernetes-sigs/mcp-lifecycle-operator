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
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
)

// NetworkPolicyDefaultPosture selects the operand NetworkPolicy content emitted
// for an MCPServer that leaves a network dimension unconfigured. User-supplied
// egress values are honored as specified. IngressFrom is merged with the
// derived operator, gateway, and Code Mode peers. The empty value is treated as
// PostureOpen, so a reconciler that does not set it behaves as PostureOpen.
type NetworkPolicyDefaultPosture string

const (
	// PostureOpen preserves the operator's historical default: an ingress rule
	// scoped to the server port but open to any source when no source is
	// configured.
	PostureOpen NetworkPolicyDefaultPosture = "open"
	// PostureRestricted applies a least-privilege default: deny-by-default
	// ingress when no source is configured, without fabricating a source.
	PostureRestricted NetworkPolicyDefaultPosture = "restricted"
)

// ParseDefaultPosture parses a posture value case-insensitively. An empty value
// resolves to PostureOpen. An unrecognized value returns an error so callers can
// fail fast instead of silently applying an unexpected default.
func ParseDefaultPosture(value string) (NetworkPolicyDefaultPosture, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", string(PostureOpen):
		return PostureOpen, nil
	case string(PostureRestricted):
		return PostureRestricted, nil
	default:
		return "", fmt.Errorf("invalid network policy default posture %q: must be %q or %q",
			value, PostureOpen, PostureRestricted)
	}
}

// hasExplicitIngressFrom reports whether the server lists ingress sources.
func hasExplicitIngressFrom(mcpServer *mcpv1.MCPServer) bool {
	return mcpServer != nil && mcpServer.Spec.Network != nil && len(mcpServer.Spec.Network.IngressFrom) > 0
}

// admitsDerivedIngressPeers reports whether the operator, gateway, and Code
// Mode peers belong on the operand NetworkPolicy. The restricted posture always
// admits them. The open posture admits them only when IngressFrom is set, so an
// empty IngressFrom stays open to any source.
func admitsDerivedIngressPeers(posture NetworkPolicyDefaultPosture, mcpServer *mcpv1.MCPServer) bool {
	return posture == PostureRestricted || hasExplicitIngressFrom(mcpServer)
}

// defaultIngressRules returns the ingress rules for an operand NetworkPolicy.
//
// When the MCPServer lists IngressFrom, those peers are copied and derivedPeers
// are appended. When IngressFrom is empty:
//   - PostureOpen emits a single rule scoped to the server port with no source
//     (historical behavior; any source may reach the port). derivedPeers must
//     be nil in that case: an empty From already admits every source.
//   - PostureRestricted emits no rule (deny-by-default), unless derivedPeers is
//     non-empty: then it emits one port-scoped rule admitting those peers. It
//     never fabricates a placeholder source such as an empty peer or a
//     universal CIDR.
//
// The caller resolves derivedPeers.
func defaultIngressRules(
	mcpServer *mcpv1.MCPServer,
	posture NetworkPolicyDefaultPosture,
	derivedPeers []networkingv1.NetworkPolicyPeer,
) []networkingv1.NetworkPolicyIngressRule {
	if hasExplicitIngressFrom(mcpServer) {
		from := append([]networkingv1.NetworkPolicyPeer{}, mcpServer.Spec.Network.DeepCopy().IngressFrom...)
		from = append(from, derivedPeers...)
		return []networkingv1.NetworkPolicyIngressRule{
			{
				Ports: ingressPorts(mcpServer),
				From:  from,
			},
		}
	}

	if posture == PostureRestricted {
		if len(derivedPeers) > 0 {
			return []networkingv1.NetworkPolicyIngressRule{
				{
					Ports: ingressPorts(mcpServer),
					From:  derivedPeers,
				},
			}
		}
		return []networkingv1.NetworkPolicyIngressRule{}
	}

	return []networkingv1.NetworkPolicyIngressRule{
		{
			Ports: ingressPorts(mcpServer),
		},
	}
}

// ingressPorts returns the single-port allow-list (server port, TCP) shared by
// every non-deny ingress rule.
func ingressPorts(mcpServer *mcpv1.MCPServer) []networkingv1.NetworkPolicyPort {
	port := intstr.FromInt32(mcpServer.Spec.Config.Port)
	protocol := corev1.ProtocolTCP
	return []networkingv1.NetworkPolicyPort{
		{
			Port:     &port,
			Protocol: &protocol,
		},
	}
}
