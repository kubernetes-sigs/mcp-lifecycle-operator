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
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

// gatewayPeerTestScheme registers the types gatewayIngressPeers reads, matching
// the manager scheme rather than mutating the shared client-go scheme.
func gatewayPeerTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := mcpv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func gatewayServer(network *mcpv1.NetworkConfig) *mcpv1.MCPServer {
	s := postureTestServer("gw-server", network)
	s.Spec.Gateway = &mcpv1.GatewaySpec{Provider: "httproute", ConfigRef: "gw-config"}
	return s
}

func gatewayNamespacePeer(namespace string) []networkingv1.NetworkPolicyPeer {
	return []networkingv1.NetworkPolicyPeer{
		{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{namespaceNameLabel: namespace},
			},
		},
	}
}

// TestDefaultIngressRulesGatewayPeer covers how a resolved gateway peer flows
// into the ingress rules. The resolution itself is covered by
// TestGatewayIngressPeers; here the peer is supplied directly.
func TestDefaultIngressRulesGatewayPeer(t *testing.T) {
	peer := gatewayNamespacePeer("gateway-system")
	userPeer := []networkingv1.NetworkPolicyPeer{
		{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "client"}}},
	}

	tt := []struct {
		name         string
		server       *mcpv1.MCPServer
		posture      NetworkPolicyDefaultPosture
		gatewayPeers []networkingv1.NetworkPolicyPeer
		want         []networkingv1.NetworkPolicyIngressRule
	}{
		{
			name:         "restricted with gateway peer admits the gateway namespace on the server port",
			server:       gatewayServer(nil),
			posture:      PostureRestricted,
			gatewayPeers: peer,
			want: []networkingv1.NetworkPolicyIngressRule{
				{Ports: ingressPorts(gatewayServer(nil)), From: peer},
			},
		},
		{
			name:         "restricted without a gateway peer stays deny-by-default",
			server:       gatewayServer(nil),
			posture:      PostureRestricted,
			gatewayPeers: nil,
			want:         []networkingv1.NetworkPolicyIngressRule{},
		},
		{
			name:         "explicit IngressFrom is merged with the gateway peer",
			server:       gatewayServer(&mcpv1.NetworkConfig{IngressFrom: userPeer}),
			posture:      PostureRestricted,
			gatewayPeers: peer,
			want: []networkingv1.NetworkPolicyIngressRule{
				{Ports: ingressPorts(gatewayServer(nil)), From: append(append([]networkingv1.NetworkPolicyPeer{}, userPeer...), peer...)},
			},
		},
		{
			name:         "open posture ignores the gateway peer (any source already reaches the port)",
			server:       gatewayServer(nil),
			posture:      PostureOpen,
			gatewayPeers: peer,
			want: []networkingv1.NetworkPolicyIngressRule{
				{Ports: ingressPorts(gatewayServer(nil))},
			},
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got := defaultIngressRules(tc.server, tc.posture, tc.gatewayPeers)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("defaultIngressRules() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestGatewayIngressPeers(t *testing.T) {
	const serverUID = types.UID("server-uid")

	server := func(network *mcpv1.NetworkConfig) *mcpv1.MCPServer {
		s := gatewayServer(network)
		s.UID = serverUID
		return s
	}
	binding := func(ownerUID types.UID, sources ...networkingv1.NetworkPolicyPeer) *mcpv1alpha1.MCPGatewayBinding {
		return &mcpv1alpha1.MCPGatewayBinding{
			Name:      gatewayBindingName("gw-server"),
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: mcpv1.GroupVersion.String(),
				Kind:       mcpv1.MCPServerKind,
				Name:       "gw-server",
				UID:        ownerUID,
				Controller: new(true),
			}},
			Status: mcpv1alpha1.MCPGatewayBindingStatus{IngressSources: sources},
		}
	}
	broker := gatewayNamespacePeer("mcp-system")[0]
	gateway := gatewayNamespacePeer("gateway-system")[0]
	proxyPods := networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{namespaceNameLabel: "envoy-gateway-system"}},
		PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/component": "proxy"}},
	}

	tt := []struct {
		name    string
		posture NetworkPolicyDefaultPosture
		server  *mcpv1.MCPServer
		objects []client.Object
		want    []networkingv1.NetworkPolicyPeer
	}{
		{
			name:    "returns the ingress sources reported on the binding",
			posture: PostureRestricted,
			server:  server(nil),
			objects: []client.Object{binding(serverUID, broker, gateway)},
			want:    []networkingv1.NetworkPolicyPeer{broker, gateway},
		},
		{
			name:    "keeps pod-level ingress sources as reported",
			posture: PostureRestricted,
			server:  server(nil),
			objects: []client.Object{binding(serverUID, proxyPods)},
			want:    []networkingv1.NetworkPolicyPeer{proxyPods},
		},
		{
			name:    "skips invalid ingress sources",
			posture: PostureRestricted,
			server:  server(nil),
			objects: []client.Object{binding(serverUID, networkingv1.NetworkPolicyPeer{}, gateway)},
			want:    []networkingv1.NetworkPolicyPeer{gateway},
		},
		{
			name:    "skips ingress sources with a selector the API server would reject",
			posture: PostureRestricted,
			server:  server(nil),
			objects: []client.Object{binding(serverUID, networkingv1.NetworkPolicyPeer{
				NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "app", Operator: "Equals", Values: []string{"x"}},
				}},
			}, gateway)},
			want: []networkingv1.NetworkPolicyPeer{gateway},
		},
		{
			name:    "open posture never derives a peer",
			posture: PostureOpen,
			server:  server(nil),
			objects: []client.Object{binding(serverUID, gateway)},
			want:    nil,
		},
		{
			name:    "not gateway-routed",
			posture: PostureRestricted,
			server:  postureTestServer("gw-server", nil),
			objects: []client.Object{binding(serverUID, gateway)},
			want:    nil,
		},
		{
			name:    "explicit IngressFrom is merged with the reported gateway source",
			posture: PostureRestricted,
			server: server(&mcpv1.NetworkConfig{
				IngressFrom: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}},
			}),
			objects: []client.Object{binding(serverUID, gateway)},
			want:    []networkingv1.NetworkPolicyPeer{gateway},
		},
		{
			name:    "open posture with IngressFrom returns the reported gateway source",
			posture: PostureOpen,
			server: server(&mcpv1.NetworkConfig{
				IngressFrom: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}},
			}),
			objects: []client.Object{binding(serverUID, gateway)},
			want:    []networkingv1.NetworkPolicyPeer{gateway},
		},
		{
			name:    "binding does not exist yet",
			posture: PostureRestricted,
			server:  server(nil),
			want:    nil,
		},
		{
			name:    "binding not controlled by this MCPServer",
			posture: PostureRestricted,
			server:  server(nil),
			objects: []client.Object{binding("other-uid", gateway)},
			want:    nil,
		},
		{
			name:    "provider has not reported ingress sources yet",
			posture: PostureRestricted,
			server:  server(nil),
			objects: []client.Object{binding(serverUID)},
			want:    nil,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().
				WithScheme(gatewayPeerTestScheme(t)).
				WithObjects(tc.objects...).
				Build()
			r := &MCPServerReconciler{Client: fakeClient, APIReader: fakeClient, NetworkPolicyDefaultPosture: tc.posture}

			got, err := r.gatewayIngressPeers(context.Background(), tc.server)
			if err != nil {
				t.Fatalf("gatewayIngressPeers() unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("gatewayIngressPeers() = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestGatewayIngressPeersWarnsAboutInvalidSources(t *testing.T) {
	const serverUID = types.UID("server-uid")
	server := gatewayServer(nil)
	server.UID = serverUID
	binding := func(sources ...networkingv1.NetworkPolicyPeer) *mcpv1alpha1.MCPGatewayBinding {
		return &mcpv1alpha1.MCPGatewayBinding{
			Name:      gatewayBindingName("gw-server"),
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: mcpv1.GroupVersion.String(),
				Kind:       mcpv1.MCPServerKind,
				Name:       "gw-server",
				UID:        serverUID,
				Controller: new(true),
			}},
			Status: mcpv1alpha1.MCPGatewayBindingStatus{IngressSources: sources},
		}
	}

	tt := []struct {
		name       string
		binding    *mcpv1alpha1.MCPGatewayBinding
		wantEvents int
	}{
		{
			name:       "emits a warning per skipped source",
			binding:    binding(networkingv1.NetworkPolicyPeer{}, gatewayNamespacePeer("gateway-system")[0]),
			wantEvents: 1,
		},
		{
			name:       "stays quiet while the provider has not reported sources yet",
			binding:    binding(),
			wantEvents: 0,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().WithScheme(gatewayPeerTestScheme(t)).WithObjects(tc.binding).Build()
			recorder := events.NewFakeRecorder(10)
			r := &MCPServerReconciler{
				Client:                      fakeClient,
				APIReader:                   fakeClient,
				Recorder:                    recorder,
				NetworkPolicyDefaultPosture: PostureRestricted,
			}

			if _, err := r.gatewayIngressPeers(context.Background(), server); err != nil {
				t.Fatalf("gatewayIngressPeers() unexpected error: %v", err)
			}
			close(recorder.Events)
			var got []string
			for e := range recorder.Events {
				got = append(got, e)
			}
			if len(got) != tc.wantEvents {
				t.Fatalf("got %d events %q, want %d", len(got), got, tc.wantEvents)
			}
			for _, e := range got {
				if !strings.HasPrefix(e, corev1.EventTypeWarning+" "+EventReasonInvalidGatewayIngressSource) {
					t.Errorf("event = %q, want a %s %s event", e, corev1.EventTypeWarning, EventReasonInvalidGatewayIngressSource)
				}
			}
		})
	}
}

// getErrorClient wraps a client so every Get returns a fixed error, letting the
// test exercise the transient-read-failure path without the interceptor package
// (which this repo does not vendor).
type getErrorClient struct {
	client.Client
	err error
}

func (c getErrorClient) Get(
	ctx context.Context,
	key client.ObjectKey,
	obj client.Object,
	opts ...client.GetOption,
) error {
	return c.err
}

// TestGatewayIngressPeersPropagatesGetError verifies that a non-NotFound failure
// to read the binding is propagated instead of collapsing to deny-by-default, so
// a transient read blip cannot overwrite an existing gateway-allowing policy.
func TestGatewayIngressPeersPropagatesGetError(t *testing.T) {
	base := fake.NewClientBuilder().WithScheme(gatewayPeerTestScheme(t)).Build()
	errClient := getErrorClient{Client: base, err: errors.New("boom")}
	r := &MCPServerReconciler{
		Client:                      errClient,
		APIReader:                   errClient,
		NetworkPolicyDefaultPosture: PostureRestricted,
	}

	got, err := r.gatewayIngressPeers(context.Background(), gatewayServer(nil))
	if err == nil {
		t.Fatalf("gatewayIngressPeers() expected an error, got peers %#v", got)
	}
	if got != nil {
		t.Fatalf("gatewayIngressPeers() expected nil peers on error, got %#v", got)
	}
}
