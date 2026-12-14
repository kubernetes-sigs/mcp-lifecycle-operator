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
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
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

func gatewayServer(configRef string, network *mcpv1.NetworkConfig) *mcpv1.MCPServer {
	s := postureTestServer("gw-server", network)
	s.Spec.Gateway = &mcpv1.GatewaySpec{Provider: "httproute", ConfigRef: configRef}
	return s
}

func kuadrantGatewayServer(configRef string, network *mcpv1.NetworkConfig) *mcpv1.MCPServer {
	s := postureTestServer("gw-server", network)
	s.Spec.Gateway = &mcpv1.GatewaySpec{Provider: "kuadrant", ConfigRef: configRef}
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
			server:       gatewayServer("gw-config", nil),
			posture:      PostureRestricted,
			gatewayPeers: peer,
			want: []networkingv1.NetworkPolicyIngressRule{
				{Ports: ingressPorts(gatewayServer("gw-config", nil)), From: peer},
			},
		},
		{
			name:         "restricted without a gateway peer stays deny-by-default",
			server:       gatewayServer("gw-config", nil),
			posture:      PostureRestricted,
			gatewayPeers: nil,
			want:         []networkingv1.NetworkPolicyIngressRule{},
		},
		{
			name:         "explicit IngressFrom is honored and the gateway peer is ignored",
			server:       gatewayServer("gw-config", &mcpv1.NetworkConfig{IngressFrom: userPeer}),
			posture:      PostureRestricted,
			gatewayPeers: peer,
			want: []networkingv1.NetworkPolicyIngressRule{
				{Ports: ingressPorts(gatewayServer("gw-config", nil)), From: userPeer},
			},
		},
		{
			name:         "open posture ignores the gateway peer (any source already reaches the port)",
			server:       gatewayServer("gw-config", nil),
			posture:      PostureOpen,
			gatewayPeers: peer,
			want: []networkingv1.NetworkPolicyIngressRule{
				{Ports: ingressPorts(gatewayServer("gw-config", nil))},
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
	const gwNamespace = "gateway-system"
	const extNamespace = "mcp-system"

	configMap := func(name string, data map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			Name: name, Namespace: "default",
			Data: data,
		}
	}

	tt := []struct {
		name    string
		posture NetworkPolicyDefaultPosture
		server  *mcpv1.MCPServer
		objects []client.Object
		want    []networkingv1.NetworkPolicyPeer
	}{
		{
			name:    "open posture never derives a peer",
			posture: PostureOpen,
			server:  gatewayServer("gw-config", nil),
			objects: []client.Object{configMap("gw-config", map[string]string{gatewayConfigKeyNamespace: gwNamespace})},
			want:    nil,
		},
		{
			name:    "not gateway-routed",
			posture: PostureRestricted,
			server:  postureTestServer("plain", nil),
			want:    nil,
		},
		{
			name:    "unknown provider stays deny-by-default",
			posture: PostureRestricted,
			server: func() *mcpv1.MCPServer {
				s := gatewayServer("gw-config", nil)
				s.Spec.Gateway.Provider = "unknown"
				return s
			}(),
			objects: []client.Object{configMap("gw-config", map[string]string{gatewayConfigKeyNamespace: gwNamespace})},
			want:    nil,
		},
		{
			name:    "explicit IngressFrom takes precedence over derivation",
			posture: PostureRestricted,
			server: gatewayServer("gw-config", &mcpv1.NetworkConfig{
				IngressFrom: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}},
			}),
			objects: []client.Object{configMap("gw-config", map[string]string{gatewayConfigKeyNamespace: gwNamespace})},
			want:    nil,
		},
		{
			name:    "no configRef cannot be resolved",
			posture: PostureRestricted,
			server:  gatewayServer("", nil),
			want:    nil,
		},
		{
			name:    "missing ConfigMap falls back to deny-by-default",
			posture: PostureRestricted,
			server:  gatewayServer("absent", nil),
			want:    nil,
		},
		{
			name:    "ConfigMap without the gateway-namespace key",
			posture: PostureRestricted,
			server:  gatewayServer("gw-config", nil),
			objects: []client.Object{configMap("gw-config", map[string]string{"route-hostname": "mcp.example.com"})},
			want:    nil,
		},
		{
			name:    "resolves the gateway namespace into a namespaceSelector peer",
			posture: PostureRestricted,
			server:  gatewayServer("gw-config", nil),
			objects: []client.Object{configMap("gw-config", map[string]string{gatewayConfigKeyNamespace: gwNamespace})},
			want:    gatewayNamespacePeer(gwNamespace),
		},
		{
			name:    "trims whitespace around the resolved namespace",
			posture: PostureRestricted,
			server:  gatewayServer("gw-config", nil),
			objects: []client.Object{configMap("gw-config", map[string]string{gatewayConfigKeyNamespace: "  " + gwNamespace + "  "})},
			want:    gatewayNamespacePeer(gwNamespace),
		},
		{
			name:    "kuadrant resolves extension-namespace into a peer",
			posture: PostureRestricted,
			server:  kuadrantGatewayServer("gw-config", nil),
			objects: []client.Object{configMap("gw-config", map[string]string{kuadrantConfigKeyExtensionNamespace: extNamespace})},
			want:    gatewayNamespacePeer(extNamespace),
		},
		{
			name:    "kuadrant missing ConfigMap falls back to deny-by-default",
			posture: PostureRestricted,
			server:  kuadrantGatewayServer("absent", nil),
			want:    nil,
		},
		{
			name:    "kuadrant without extension-namespace key falls back to deny-by-default",
			posture: PostureRestricted,
			server:  kuadrantGatewayServer("gw-config", nil),
			objects: []client.Object{configMap("gw-config", map[string]string{"extension-name": "my-ext"})},
			want:    nil,
		},
		{
			name:    "kuadrant ignores gateway-namespace key",
			posture: PostureRestricted,
			server:  kuadrantGatewayServer("gw-config", nil),
			objects: []client.Object{configMap("gw-config", map[string]string{gatewayConfigKeyNamespace: gwNamespace})},
			want:    nil,
		},
		{
			name:    "kuadrant explicit IngressFrom takes precedence",
			posture: PostureRestricted,
			server: kuadrantGatewayServer("gw-config", &mcpv1.NetworkConfig{
				IngressFrom: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}},
			}),
			objects: []client.Object{configMap("gw-config", map[string]string{kuadrantConfigKeyExtensionNamespace: extNamespace})},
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

func TestGatewayIngressPeersBoundGatewayNamespace(t *testing.T) {
	const (
		gwNamespace  = "gateway-system"
		extNamespace = "mcp-system"
		serverUID    = types.UID("server-uid")
	)

	kuadrantServer := func() *mcpv1.MCPServer {
		s := kuadrantGatewayServer("gw-config", nil)
		s.UID = serverUID
		return s
	}
	httprouteServer := func() *mcpv1.MCPServer {
		s := gatewayServer("gw-config", nil)
		s.UID = serverUID
		return s
	}
	configMap := func(data map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{Name: "gw-config", Namespace: "default", Data: data}
	}
	extConfig := configMap(map[string]string{kuadrantConfigKeyExtensionNamespace: extNamespace})
	binding := func(gatewayRef string, ownerUID types.UID) *mcpv1alpha1.MCPGatewayBinding {
		b := &mcpv1alpha1.MCPGatewayBinding{
			Name:      gatewayBindingName("gw-server"),
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: mcpv1.GroupVersion.String(),
				Kind:       mcpv1.MCPServerKind,
				Name:       "gw-server",
				UID:        ownerUID,
				Controller: new(true),
			}},
		}
		if gatewayRef != "" {
			b.Annotations = map[string]string{gatewayRefAnnotation: gatewayRef}
		}
		return b
	}
	peers := func(namespaces ...string) []networkingv1.NetworkPolicyPeer {
		out := make([]networkingv1.NetworkPolicyPeer, 0, len(namespaces))
		for _, ns := range namespaces {
			out = append(out, namespaceNamePeer(ns))
		}
		return out
	}

	tt := []struct {
		name    string
		server  *mcpv1.MCPServer
		objects []client.Object
		want    []networkingv1.NetworkPolicyPeer
	}{
		{
			name:    "admits the broker and the Gateway namespace recorded on the binding",
			server:  kuadrantServer(),
			objects: []client.Object{extConfig, binding(gwNamespace+"/mcp-gateway", serverUID)},
			want:    peers(extNamespace, gwNamespace),
		},
		{
			name:    "deduplicates when the Gateway shares the extension namespace",
			server:  kuadrantServer(),
			objects: []client.Object{extConfig, binding(extNamespace+"/mcp-gateway", serverUID)},
			want:    peers(extNamespace),
		},
		{
			name:    "admits only the broker until the binding exists",
			server:  kuadrantServer(),
			objects: []client.Object{extConfig},
			want:    peers(extNamespace),
		},
		{
			name:    "admits only the broker until the provider records the Gateway",
			server:  kuadrantServer(),
			objects: []client.Object{extConfig, binding("", serverUID)},
			want:    peers(extNamespace),
		},
		{
			name:    "ignores a binding not controlled by this MCPServer",
			server:  kuadrantServer(),
			objects: []client.Object{extConfig, binding(gwNamespace+"/mcp-gateway", "other-uid")},
			want:    peers(extNamespace),
		},
		{
			name:    "ignores a gateway-ref without a namespace separator",
			server:  kuadrantServer(),
			objects: []client.Object{extConfig, binding("mcp-gateway", serverUID)},
			want:    peers(extNamespace),
		},
		{
			name:    "ignores a gateway-ref with an empty namespace",
			server:  kuadrantServer(),
			objects: []client.Object{extConfig, binding("/mcp-gateway", serverUID)},
			want:    peers(extNamespace),
		},
		{
			name:    "ignores a gateway-ref with an invalid namespace",
			server:  kuadrantServer(),
			objects: []client.Object{extConfig, binding("Not_A_Namespace/mcp-gateway", serverUID)},
			want:    peers(extNamespace),
		},
		{
			name:    "admits the Gateway namespace even without extension-namespace",
			server:  kuadrantServer(),
			objects: []client.Object{configMap(map[string]string{"extension-name": "my-ext"}), binding(gwNamespace+"/mcp-gateway", serverUID)},
			want:    peers(gwNamespace),
		},
		{
			name:   "httproute deduplicates the recorded Gateway namespace with gateway-namespace",
			server: httprouteServer(),
			objects: []client.Object{
				configMap(map[string]string{gatewayConfigKeyNamespace: gwNamespace}),
				binding(gwNamespace+"/mcp-gateway", serverUID),
			},
			want: peers(gwNamespace),
		},
		{
			name:   "httproute admits a recorded Gateway namespace that differs",
			server: httprouteServer(),
			objects: []client.Object{
				configMap(map[string]string{gatewayConfigKeyNamespace: gwNamespace}),
				binding("other-ns/mcp-gateway", serverUID),
			},
			want: peers(gwNamespace, "other-ns"),
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().
				WithScheme(gatewayPeerTestScheme(t)).
				WithObjects(tc.objects...).
				Build()
			r := &MCPServerReconciler{Client: fakeClient, APIReader: fakeClient, NetworkPolicyDefaultPosture: PostureRestricted}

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

// bindingGetErrorClient fails only Gets of MCPGatewayBinding, so the ConfigMap
// read succeeds and the binding read path is exercised in isolation.
type bindingGetErrorClient struct {
	client.Client
	err error
}

func (c bindingGetErrorClient) Get(
	ctx context.Context,
	key client.ObjectKey,
	obj client.Object,
	opts ...client.GetOption,
) error {
	if _, ok := obj.(*mcpv1alpha1.MCPGatewayBinding); ok {
		return c.err
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestGatewayIngressPeersPropagatesBindingGetError(t *testing.T) {
	base := fake.NewClientBuilder().
		WithScheme(gatewayPeerTestScheme(t)).
		WithObjects(&corev1.ConfigMap{
			Name: "gw-config", Namespace: "default",
			Data: map[string]string{kuadrantConfigKeyExtensionNamespace: "mcp-system"},
		}).
		Build()
	errClient := bindingGetErrorClient{Client: base, err: errors.New("boom")}
	r := &MCPServerReconciler{Client: errClient, APIReader: base, NetworkPolicyDefaultPosture: PostureRestricted}

	got, err := r.gatewayIngressPeers(context.Background(), kuadrantGatewayServer("gw-config", nil))
	if err == nil {
		t.Fatalf("gatewayIngressPeers() expected an error, got peers %#v", got)
	}
	if got != nil {
		t.Fatalf("gatewayIngressPeers() expected nil peers on error, got %#v", got)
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
// to read the gateway ConfigMap is propagated instead of collapsing to
// deny-by-default, so a transient read blip cannot overwrite an existing
// gateway-allowing policy.
func TestGatewayIngressPeersPropagatesGetError(t *testing.T) {
	base := fake.NewClientBuilder().WithScheme(gatewayPeerTestScheme(t)).Build()
	errClient := getErrorClient{Client: base, err: errors.New("boom")}
	r := &MCPServerReconciler{
		Client:                      errClient,
		APIReader:                   errClient,
		NetworkPolicyDefaultPosture: PostureRestricted,
	}

	got, err := r.gatewayIngressPeers(context.Background(), gatewayServer("gw-config", nil))
	if err == nil {
		t.Fatalf("gatewayIngressPeers() expected an error, got peers %#v", got)
	}
	if got != nil {
		t.Fatalf("gatewayIngressPeers() expected nil peers on error, got %#v", got)
	}
}
