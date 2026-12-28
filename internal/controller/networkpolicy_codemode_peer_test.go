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
	"reflect"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

func codeModeTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, mcpv1.AddToScheme, mcpv1alpha1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatalf("building scheme: %v", err)
		}
	}
	return s
}

func TestCodeModeIngressPeers(t *testing.T) {
	const (
		dispatcherNamespace = "mcplo-system"
		sandboxNamespace    = "openshell"
	)
	enabled := CodeModeNetworkConfig{
		Enabled: true, DispatcherNamespace: dispatcherNamespace, OpenShellSandboxNamespace: sandboxNamespace,
	}
	toolset := func(name string, servers ...string) *mcpv1alpha1.MCPToolset {
		return &mcpv1alpha1.MCPToolset{
			Name: name, Namespace: "default",
			Spec: mcpv1alpha1.MCPToolsetSpec{Servers: servers},
		}
	}
	dispatcherPeer := func(name string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{namespaceNameLabel: dispatcherNamespace},
			},
			PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
				labelComponent:        dispatcherComponent,
				labelToolset:          name,
				labelToolsetNamespace: "default",
			}},
		}
	}
	supervisorPeer := func(labels map[string]string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{namespaceNameLabel: sandboxNamespace},
			},
			PodSelector: &metav1.LabelSelector{MatchLabels: labels},
		}
	}
	// The sandbox namespace is admitted only for the OpenShell supervisor
	// pods: the per-sandbox supervisors and the shared supervisor Deployment.
	supervisorPeers := []networkingv1.NetworkPolicyPeer{
		supervisorPeer(map[string]string{"openshell.ai/boundary-role": "supervisor"}),
		supervisorPeer(map[string]string{
			"app.kubernetes.io/name": "openshell-supervisor", "app.kubernetes.io/component": "supervisor",
		}),
	}

	tests := []struct {
		name     string
		posture  NetworkPolicyDefaultPosture
		codeMode CodeModeNetworkConfig
		server   *mcpv1.MCPServer
		objects  []client.Object
		want     []networkingv1.NetworkPolicyPeer
	}{
		{
			name:     "open posture never derives a peer",
			posture:  PostureOpen,
			codeMode: enabled,
			server:   postureTestServer("backend", nil),
			objects:  []client.Object{toolset("ops", "backend")},
		},
		{
			name:    "disabled Code Mode derives no peer",
			posture: PostureRestricted,
			server:  postureTestServer("backend", nil),
			objects: []client.Object{toolset("ops", "backend")},
		},
		{
			name:     "a server that no toolset lists gets no peer",
			posture:  PostureRestricted,
			codeMode: enabled,
			server:   postureTestServer("backend", nil),
			objects:  []client.Object{toolset("ops", "other")},
		},
		{
			name:     "explicit IngressFrom is merged with the Code Mode peers",
			posture:  PostureRestricted,
			codeMode: enabled,
			server: postureTestServer("backend", &mcpv1.NetworkConfig{
				IngressFrom: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}},
			}),
			objects: []client.Object{toolset("ops", "backend")},
			want:    append([]networkingv1.NetworkPolicyPeer{dispatcherPeer("ops")}, supervisorPeers...),
		},
		{
			name:     "open posture with IngressFrom returns the Code Mode peers",
			posture:  PostureOpen,
			codeMode: enabled,
			server: postureTestServer("backend", &mcpv1.NetworkConfig{
				IngressFrom: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}},
			}),
			objects: []client.Object{toolset("ops", "backend")},
			want:    append([]networkingv1.NetworkPolicyPeer{dispatcherPeer("ops")}, supervisorPeers...),
		},
		{
			name:     "admits the dispatcher of every listing toolset and the OpenShell supervisors once",
			posture:  PostureRestricted,
			codeMode: enabled,
			server:   postureTestServer("backend", nil),
			objects: []client.Object{
				toolset("zeta", "backend"), toolset("alpha", "other", "backend"), toolset("unrelated", "other"),
			},
			want: append([]networkingv1.NetworkPolicyPeer{dispatcherPeer("alpha"), dispatcherPeer("zeta")}, supervisorPeers...),
		},
		{
			name:    "an empty sandbox namespace admits only the dispatcher",
			posture: PostureRestricted,
			codeMode: CodeModeNetworkConfig{
				Enabled: true, DispatcherNamespace: dispatcherNamespace,
			},
			server:  postureTestServer("backend", nil),
			objects: []client.Object{toolset("ops", "backend")},
			want:    []networkingv1.NetworkPolicyPeer{dispatcherPeer("ops")},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().WithScheme(codeModeTestScheme(t)).WithObjects(tc.objects...).Build()
			r := &MCPServerReconciler{Client: fakeClient, NetworkPolicyDefaultPosture: tc.posture, CodeMode: tc.codeMode}
			got, err := r.codeModeIngressPeers(context.Background(), tc.server)
			if err != nil {
				t.Fatalf("codeModeIngressPeers() unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("codeModeIngressPeers() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

// TestRestrictedNetworkPolicyAdmitsCodeModePeers checks that the derived Code
// Mode peers reach the operand NetworkPolicy next to the operator peer.
func TestRestrictedNetworkPolicyAdmitsCodeModePeers(t *testing.T) {
	server := postureTestServer("backend", nil)
	toolset := &mcpv1alpha1.MCPToolset{
		Name: "ops", Namespace: "default",
		Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"backend"}},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(codeModeTestScheme(t)).WithObjects(server, toolset).Build()
	r := &MCPServerReconciler{
		Client: fakeClient, APIReader: fakeClient, Scheme: fakeClient.Scheme(),
		NetworkPolicyDefaultPosture: PostureRestricted,
		OperatorNamespace:           "mcplo-system",
		OperatorPodLabels:           map[string]string{"control-plane": "controller-manager"},
		CodeMode: CodeModeNetworkConfig{
			Enabled: true, DispatcherNamespace: "mcplo-system", OpenShellSandboxNamespace: "openshell",
		},
	}
	netpol, err := r.ensureNetworkPolicy(context.Background(), server)
	if err != nil {
		t.Fatalf("ensureNetworkPolicy() unexpected error: %v", err)
	}
	if len(netpol.Spec.Ingress) != 1 {
		t.Fatalf("ingress rules = %#v, want one rule", netpol.Spec.Ingress)
	}
	from := netpol.Spec.Ingress[0].From
	if len(from) != 4 {
		t.Fatalf("ingress peers = %#v, want the operator, dispatcher, and two supervisor peers", from)
	}
	if got := from[1].PodSelector.MatchLabels[labelToolset]; got != "ops" {
		t.Fatalf("dispatcher peer selects toolset %q, want ops", got)
	}
	for _, peer := range from[2:] {
		if got := peer.NamespaceSelector.MatchLabels[namespaceNameLabel]; got != "openshell" {
			t.Fatalf("supervisor peer selects namespace %q, want openshell", got)
		}
		if peer.PodSelector == nil || len(peer.PodSelector.MatchLabels) == 0 {
			t.Fatalf("supervisor peer %#v admits every pod in the sandbox namespace", peer)
		}
	}
}

func TestFindMCPServersForToolset(t *testing.T) {
	r := &MCPServerReconciler{}
	toolset := &mcpv1alpha1.MCPToolset{
		Name: "ops", Namespace: "team-a",
		Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"a", "b"}},
	}
	want := []reconcile.Request{
		{Namespace: "team-a", Name: "a"},
		{Namespace: "team-a", Name: "b"},
	}
	if got := r.findMCPServersForToolset(context.Background(), toolset); !reflect.DeepEqual(got, want) {
		t.Fatalf("findMCPServersForToolset() = %#v, want %#v", got, want)
	}
}
