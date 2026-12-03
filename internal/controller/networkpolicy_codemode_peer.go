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
	"maps"
	"slices"
	"strings"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

// DefaultOpenShellSandboxNamespace is the namespace an OpenShell gateway
// installed with its Helm chart in the "openshell" namespace uses for sandbox
// pods in its default shared workspace mode.
const DefaultOpenShellSandboxNamespace = "openshell"

// openShellSupervisorSelectors select the OpenShell supervisor pods, which
// open the network connections of a sandbox. The OpenShell Kubernetes driver
// runs a supervisor pod for each sandbox by default and labels it with
// openshell.ai/boundary-role=supervisor. With the experimental shared
// supervisor topology (supervisor_topology = "gateway"), a supervisor
// Deployment of the Helm chart serves many sandboxes instead. OpenShell grants
// sandbox egress with the same selectors in its own NetworkPolicies.
var openShellSupervisorSelectors = []map[string]string{
	{"openshell.ai/boundary-role": "supervisor"},
	{"app.kubernetes.io/name": "openshell-supervisor", "app.kubernetes.io/component": "supervisor"},
}

// CodeModeNetworkConfig tells the MCPServer reconciler where the Code Mode
// clients of an MCP server run, so the restricted NetworkPolicy posture can
// admit them.
type CodeModeNetworkConfig struct {
	// Enabled is true when the operator runs Code Mode dispatchers, that is,
	// when it has an OpenShell gateway configuration.
	Enabled bool
	// DispatcherNamespace is the namespace the dispatchers run in.
	DispatcherNamespace string
	// OpenShellSandboxNamespace is the namespace OpenShell creates the
	// execution sandbox pods in. Empty means sandboxes get no ingress peer.
	OpenShellSandboxNamespace string
}

// codeModeIngressPeers returns the ingress peers that let Code Mode reach an
// MCP server under the restricted default ingress posture. Two clients call
// the server of an MCPToolset: the toolset's dispatcher, for live tool
// discovery, and the runner in the OpenShell execution sandbox, for the tool
// calls of a script.
//
// For each MCPToolset in the server's namespace that lists the server, the
// result holds a peer that selects that toolset's dispatcher pods in the
// dispatcher namespace. When at least one toolset lists the server, the
// result also holds peers for the OpenShell supervisor pods in the sandbox
// namespace.
//
// The runner's tool calls leave the sandbox through its OpenShell supervisor,
// which enforces the sandbox network policy and proxies the allowed
// connections. OpenShell denies all egress of the workload pod that runs the
// runner, so only the supervisor pods need access. OpenShell labels sandbox
// pods with the sandbox ID but not with the sandbox labels that the executor
// sets, so the peers cannot select the supervisors of one toolset. The sandbox
// policy that OpenShell enforces still limits each sandbox to the servers of
// its own toolset.
//
// A toolset admits these peers as soon as it lists the server, not only once
// it is Ready. A toolset briefly leaves Ready while its dispatcher rolls, and
// executions that are still running must keep their access during that time.
// A toolset without a running dispatcher has no pods that its dispatcher peer
// could select.
//
// It returns nil when the posture is not restricted, Code Mode is disabled, or
// the server declares its own ingress sources, which are always honored and
// must then list every client.
func (r *MCPServerReconciler) codeModeIngressPeers(
	ctx context.Context,
	mcpServer *mcpv1.MCPServer,
) ([]networkingv1.NetworkPolicyPeer, error) {
	if r.NetworkPolicyDefaultPosture != PostureRestricted || !r.CodeMode.Enabled || r.CodeMode.DispatcherNamespace == "" {
		return nil, nil
	}
	if mcpServer.Spec.Network != nil && len(mcpServer.Spec.Network.IngressFrom) > 0 {
		return nil, nil
	}

	var toolsets mcpv1alpha1.MCPToolsetList
	if err := r.List(ctx, &toolsets, client.InNamespace(mcpServer.Namespace)); err != nil {
		return nil, fmt.Errorf("listing MCPToolsets for MCPServer %q: %w", mcpServer.Name, err)
	}
	// The cache returns the list in no particular order. Sorting keeps the
	// policy stable across reconciles, so it is not rewritten for nothing.
	slices.SortFunc(toolsets.Items, func(a, b mcpv1alpha1.MCPToolset) int {
		return strings.Compare(a.Name, b.Name)
	})

	var peers []networkingv1.NetworkPolicyPeer
	for i := range toolsets.Items {
		toolset := &toolsets.Items[i]
		if !toolset.DeletionTimestamp.IsZero() || !slices.Contains(toolset.Spec.Servers, mcpServer.Name) {
			continue
		}
		peer := namespaceNamePeer(r.CodeMode.DispatcherNamespace)
		peer.PodSelector = &metav1.LabelSelector{
			MatchLabels: dispatcherSelector(toolset.Namespace, toolset.Name),
		}
		peers = append(peers, peer)
	}
	if len(peers) > 0 && r.CodeMode.OpenShellSandboxNamespace != "" {
		for _, selector := range openShellSupervisorSelectors {
			peer := namespaceNamePeer(r.CodeMode.OpenShellSandboxNamespace)
			peer.PodSelector = &metav1.LabelSelector{MatchLabels: maps.Clone(selector)}
			peers = append(peers, peer)
		}
	}
	return peers, nil
}

// findMCPServersForToolset maps an MCPToolset to the MCPServers it lists, so
// their NetworkPolicies follow toolset creation, deletion, and server list
// changes. On an update the handler maps both the old and the new object, so
// a server that a toolset no longer lists is reconciled as well.
func (r *MCPServerReconciler) findMCPServersForToolset(_ context.Context, obj client.Object) []reconcile.Request {
	toolset, ok := obj.(*mcpv1alpha1.MCPToolset)
	if !ok {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(toolset.Spec.Servers))
	for _, server := range toolset.Spec.Servers {
		requests = append(requests, reconcile.Request{Namespace: toolset.Namespace, Name: server})
	}
	return requests
}
