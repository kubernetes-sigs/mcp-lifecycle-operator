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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

var _ = Describe("MCPServer Controller - NetworkPolicy Restricted Posture (ingress)", func() {
	ctx := context.Background()

	restrictedReconciler := func() *MCPServerReconciler {
		return &MCPServerReconciler{
			Client:                      k8sClient,
			Scheme:                      k8sClient.Scheme(),
			APIReader:                   k8sClient,
			NetworkPolicyDefaultPosture: PostureRestricted,
		}
	}

	// createReportedBinding creates the MCPServer's binding with the ingress
	// sources a gateway provider would report in its status.
	createReportedBinding := func(mcpServer *mcpv1.MCPServer, sources ...networkingv1.NetworkPolicyPeer) *mcpv1alpha1.MCPGatewayBinding {
		binding := &mcpv1alpha1.MCPGatewayBinding{
			Name:      gatewayBindingName(mcpServer.Name),
			Namespace: mcpServer.Namespace,
			Spec: mcpv1alpha1.MCPGatewayBindingSpec{
				MCPServerRef: mcpServer.Name,
				Provider:     mcpServer.Spec.Gateway.Provider,
				ConfigRef:    mcpServer.Spec.Gateway.ConfigRef,
			},
		}
		Expect(controllerutil.SetControllerReference(mcpServer, binding, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, binding)).To(Succeed())
		binding.Status.IngressSources = sources
		Expect(k8sClient.Status().Update(ctx, binding)).To(Succeed())
		return binding
	}

	It("should emit deny-by-default ingress when no IngressFrom is set", func() {
		mcpServer := newTestMCPServer("test-netpol-restricted-noingress")
		Expect(k8sClient.Create(ctx, mcpServer)).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(ctx, mcpServer)
		}()

		Expect(restrictedReconciler().reconcileNetworkPolicy(ctx, mcpServer)).To(Succeed())

		netpol := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{
			Name:      "test-netpol-restricted-noingress",
			Namespace: "default",
		}, netpol)).To(Succeed())

		By("Verifying ingress is empty (deny-by-default), not a source-open rule")
		Expect(netpol.Spec.Ingress).To(BeEmpty())

		By("Verifying Ingress is still declared in policyTypes")
		Expect(netpol.Spec.PolicyTypes).To(ContainElement(networkingv1.PolicyTypeIngress))

		By("Verifying no fabricated source appears anywhere in ingress")
		for _, rule := range netpol.Spec.Ingress {
			for _, peer := range rule.From {
				Expect(peer.PodSelector == nil && peer.NamespaceSelector == nil && peer.IPBlock == nil).
					To(BeFalse(), "empty ingress peer must never be fabricated")
			}
		}
	})

	It("should merge IngressFrom with the operator peer under restricted posture", func() {
		mcpServer := newTestMCPServer("test-netpol-restricted-ingress")
		mcpServer.Spec.Network = &mcpv1.NetworkConfig{
			IngressFrom: []networkingv1.NetworkPolicyPeer{
				{
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"mcp-client": "true"},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, mcpServer)).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(ctx, mcpServer)
		}()

		reconciler := restrictedReconciler()
		reconciler.OperatorNamespace = "mcp-operator-system"
		reconciler.OperatorPodLabels = map[string]string{"control-plane": "controller-manager"}
		Expect(reconciler.reconcileNetworkPolicy(ctx, mcpServer)).To(Succeed())

		netpol := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{
			Name:      "test-netpol-restricted-ingress",
			Namespace: "default",
		}, netpol)).To(Succeed())

		By("Verifying the declared source is followed by the operator peer")
		Expect(netpol.Spec.Ingress).To(HaveLen(1))
		Expect(netpol.Spec.Ingress[0].From).To(HaveLen(2))
		Expect(netpol.Spec.Ingress[0].From[0].NamespaceSelector).NotTo(BeNil())
		Expect(netpol.Spec.Ingress[0].From[0].NamespaceSelector.MatchLabels).To(
			HaveKeyWithValue("mcp-client", "true"))
		Expect(netpol.Spec.Ingress[0].From[1].NamespaceSelector.MatchLabels).To(
			HaveKeyWithValue(namespaceNameLabel, "mcp-operator-system"))
		Expect(netpol.Spec.Ingress[0].From[1].PodSelector.MatchLabels).To(
			HaveKeyWithValue("control-plane", "controller-manager"))
		Expect(netpol.Spec.Ingress[0].Ports).To(HaveLen(1))
		Expect(netpol.Spec.Ingress[0].Ports[0].Port.IntValue()).To(Equal(8080))
		Expect(*netpol.Spec.Ingress[0].Ports[0].Protocol).To(Equal(corev1.ProtocolTCP))
	})

	It("should transition from deny-by-default to honored source when IngressFrom is added", func() {
		mcpServer := newTestMCPServer("test-netpol-restricted-transition")
		Expect(k8sClient.Create(ctx, mcpServer)).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(ctx, mcpServer)
		}()

		reconciler := restrictedReconciler()

		By("Initial reconcile with no source yields deny-by-default")
		Expect(reconciler.reconcileNetworkPolicy(ctx, mcpServer)).To(Succeed())
		netpol := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{
			Name:      "test-netpol-restricted-transition",
			Namespace: "default",
		}, netpol)).To(Succeed())
		Expect(netpol.Spec.Ingress).To(BeEmpty())

		By("Adding a source and reconciling again")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(mcpServer), mcpServer)).To(Succeed())
		mcpServer.Spec.Network = &mcpv1.NetworkConfig{
			IngressFrom: []networkingv1.NetworkPolicyPeer{
				{
					PodSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"app": "agent"},
					},
				},
			},
		}
		Expect(k8sClient.Update(ctx, mcpServer)).To(Succeed())
		Expect(reconciler.reconcileNetworkPolicy(ctx, mcpServer)).To(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKey{
			Name:      "test-netpol-restricted-transition",
			Namespace: "default",
		}, netpol)).To(Succeed())
		Expect(netpol.Spec.Ingress).To(HaveLen(1))
		Expect(netpol.Spec.Ingress[0].From).To(HaveLen(1))
		Expect(netpol.Spec.Ingress[0].From[0].PodSelector).NotTo(BeNil())
	})

	It("should admit the reported gateway ingress source for a gateway-routed server with no IngressFrom", func() {
		mcpServer := newTestMCPServer("test-netpol-gw-resolvable")
		mcpServer.Spec.Gateway = &mcpv1.GatewaySpec{Provider: "httproute", ConfigRef: "gw-cfg-resolvable"}
		Expect(k8sClient.Create(ctx, mcpServer)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, mcpServer) }()
		binding := createReportedBinding(mcpServer, NamespaceNamePeer("gateway-system"))
		defer func() { _ = k8sClient.Delete(ctx, binding) }()

		Expect(restrictedReconciler().reconcileNetworkPolicy(ctx, mcpServer)).To(Succeed())

		netpol := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{
			Name:      "test-netpol-gw-resolvable",
			Namespace: "default",
		}, netpol)).To(Succeed())

		By("Verifying ingress admits the gateway namespace on the server port")
		Expect(netpol.Spec.Ingress).To(HaveLen(1))
		Expect(netpol.Spec.Ingress[0].From).To(HaveLen(1))
		Expect(netpol.Spec.Ingress[0].From[0].NamespaceSelector).NotTo(BeNil())
		Expect(netpol.Spec.Ingress[0].From[0].NamespaceSelector.MatchLabels).To(
			HaveKeyWithValue(namespaceNameLabel, "gateway-system"))
		Expect(netpol.Spec.Ingress[0].From[0].PodSelector).To(BeNil())
		Expect(netpol.Spec.Ingress[0].Ports).To(HaveLen(1))
		Expect(netpol.Spec.Ingress[0].Ports[0].Port.IntValue()).To(Equal(8080))
	})

	It("should stay deny-by-default for a gateway-routed server before the gateway reports ingress sources", func() {
		mcpServer := newTestMCPServer("test-netpol-gw-unresolvable")
		mcpServer.Spec.Gateway = &mcpv1.GatewaySpec{Provider: "httproute", ConfigRef: "gw-cfg-absent"}
		Expect(k8sClient.Create(ctx, mcpServer)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, mcpServer) }()

		Expect(restrictedReconciler().reconcileNetworkPolicy(ctx, mcpServer)).To(Succeed())

		netpol := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{
			Name:      "test-netpol-gw-unresolvable",
			Namespace: "default",
		}, netpol)).To(Succeed())

		By("Verifying ingress remains deny-by-default with Ingress still in policyTypes")
		Expect(netpol.Spec.Ingress).To(BeEmpty())
		Expect(netpol.Spec.PolicyTypes).To(ContainElement(networkingv1.PolicyTypeIngress))
	})

	It("should admit the operator's own pod for a plain server under restricted posture", func() {
		reconciler := restrictedReconciler()
		reconciler.OperatorNamespace = "mcp-operator-system"
		reconciler.OperatorPodLabels = map[string]string{"control-plane": "controller-manager"}

		mcpServer := newTestMCPServer("test-netpol-operator-peer")
		Expect(k8sClient.Create(ctx, mcpServer)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, mcpServer) }()

		Expect(reconciler.reconcileNetworkPolicy(ctx, mcpServer)).To(Succeed())

		netpol := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{
			Name:      "test-netpol-operator-peer",
			Namespace: "default",
		}, netpol)).To(Succeed())

		By("Verifying ingress admits the operator pod (namespace AND pod selector) on the server port")
		Expect(netpol.Spec.Ingress).To(HaveLen(1))
		Expect(netpol.Spec.Ingress[0].From).To(HaveLen(1))
		Expect(netpol.Spec.Ingress[0].From[0].NamespaceSelector).NotTo(BeNil())
		Expect(netpol.Spec.Ingress[0].From[0].NamespaceSelector.MatchLabels).To(
			HaveKeyWithValue(namespaceNameLabel, "mcp-operator-system"))
		Expect(netpol.Spec.Ingress[0].From[0].PodSelector).NotTo(BeNil())
		Expect(netpol.Spec.Ingress[0].From[0].PodSelector.MatchLabels).To(
			HaveKeyWithValue("control-plane", "controller-manager"))
		Expect(netpol.Spec.Ingress[0].Ports).To(HaveLen(1))
		Expect(netpol.Spec.Ingress[0].Ports[0].Port.IntValue()).To(Equal(8080))
	})

	It("should admit both the operator and the gateway for a gateway-routed server", func() {
		reconciler := restrictedReconciler()
		reconciler.OperatorNamespace = "mcp-operator-system"
		reconciler.OperatorPodLabels = map[string]string{"control-plane": "controller-manager"}

		mcpServer := newTestMCPServer("test-netpol-operator-and-gw")
		mcpServer.Spec.Gateway = &mcpv1.GatewaySpec{Provider: "httproute", ConfigRef: "gw-cfg-operator"}
		Expect(k8sClient.Create(ctx, mcpServer)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, mcpServer) }()
		binding := createReportedBinding(mcpServer, NamespaceNamePeer("gateway-system"))
		defer func() { _ = k8sClient.Delete(ctx, binding) }()

		Expect(reconciler.reconcileNetworkPolicy(ctx, mcpServer)).To(Succeed())

		netpol := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{
			Name:      "test-netpol-operator-and-gw",
			Namespace: "default",
		}, netpol)).To(Succeed())

		By("Verifying a single port-scoped rule OR's the operator and gateway peers")
		Expect(netpol.Spec.Ingress).To(HaveLen(1))
		Expect(netpol.Spec.Ingress[0].From).To(HaveLen(2))

		var operatorAdmitted, gatewayAdmitted bool
		for _, peer := range netpol.Spec.Ingress[0].From {
			if peer.NamespaceSelector == nil {
				continue
			}
			switch peer.NamespaceSelector.MatchLabels[namespaceNameLabel] {
			case "mcp-operator-system":
				operatorAdmitted = peer.PodSelector != nil &&
					peer.PodSelector.MatchLabels["control-plane"] == "controller-manager"
			case "gateway-system":
				gatewayAdmitted = true
			}
		}
		Expect(operatorAdmitted).To(BeTrue(), "operator pod peer must be present")
		Expect(gatewayAdmitted).To(BeTrue(), "gateway namespace peer must be present")
	})

	It("should merge IngressFrom with the operator and gateway peers", func() {
		reconciler := restrictedReconciler()
		reconciler.OperatorNamespace = "mcp-operator-system"
		reconciler.OperatorPodLabels = map[string]string{"control-plane": "controller-manager"}

		mcpServer := newTestMCPServer("test-netpol-ingressfrom-merge")
		mcpServer.Spec.Gateway = &mcpv1.GatewaySpec{Provider: "httproute", ConfigRef: "gw-cfg-merge"}
		mcpServer.Spec.Network = &mcpv1.NetworkConfig{
			IngressFrom: []networkingv1.NetworkPolicyPeer{
				{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "client"}}},
			},
		}
		Expect(k8sClient.Create(ctx, mcpServer)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, mcpServer) }()
		binding := createReportedBinding(mcpServer, NamespaceNamePeer("gateway-system"))
		defer func() { _ = k8sClient.Delete(ctx, binding) }()

		Expect(reconciler.reconcileNetworkPolicy(ctx, mcpServer)).To(Succeed())

		netpol := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{
			Name:      "test-netpol-ingressfrom-merge",
			Namespace: "default",
		}, netpol)).To(Succeed())

		Expect(netpol.Spec.Ingress).To(HaveLen(1))
		Expect(netpol.Spec.Ingress[0].From).To(HaveLen(3))
		Expect(netpol.Spec.Ingress[0].From[0].PodSelector.MatchLabels).To(HaveKeyWithValue("app", "client"))
		Expect(netpol.Spec.Ingress[0].From[1].PodSelector.MatchLabels).To(HaveKeyWithValue("control-plane", "controller-manager"))
		Expect(netpol.Spec.Ingress[0].From[2].NamespaceSelector.MatchLabels).To(
			HaveKeyWithValue(namespaceNameLabel, "gateway-system"))
	})
})

var _ = Describe("MCPServer Controller - NetworkPolicy Open Posture ingress merge", func() {
	ctx := context.Background()

	openReconciler := func() *MCPServerReconciler {
		return &MCPServerReconciler{
			Client:                      k8sClient,
			Scheme:                      k8sClient.Scheme(),
			APIReader:                   k8sClient,
			NetworkPolicyDefaultPosture: PostureOpen,
			OperatorNamespace:           "mcp-operator-system",
			OperatorPodLabels:           map[string]string{"control-plane": "controller-manager"},
		}
	}

	It("should keep a port-only rule when IngressFrom is empty", func() {
		mcpServer := newTestMCPServer("test-netpol-open-empty")
		Expect(k8sClient.Create(ctx, mcpServer)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, mcpServer) }()

		Expect(openReconciler().reconcileNetworkPolicy(ctx, mcpServer)).To(Succeed())

		netpol := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{
			Name:      "test-netpol-open-empty",
			Namespace: "default",
		}, netpol)).To(Succeed())
		Expect(netpol.Spec.Ingress).To(HaveLen(1))
		Expect(netpol.Spec.Ingress[0].From).To(BeEmpty())
	})

	It("should merge IngressFrom with the operator peer", func() {
		mcpServer := newTestMCPServer("test-netpol-open-merge")
		mcpServer.Spec.Network = &mcpv1.NetworkConfig{
			IngressFrom: []networkingv1.NetworkPolicyPeer{
				{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "client"}}},
			},
		}
		Expect(k8sClient.Create(ctx, mcpServer)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, mcpServer) }()

		Expect(openReconciler().reconcileNetworkPolicy(ctx, mcpServer)).To(Succeed())

		netpol := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{
			Name:      "test-netpol-open-merge",
			Namespace: "default",
		}, netpol)).To(Succeed())
		Expect(netpol.Spec.Ingress).To(HaveLen(1))
		Expect(netpol.Spec.Ingress[0].From).To(HaveLen(2))
		Expect(netpol.Spec.Ingress[0].From[0].PodSelector.MatchLabels).To(HaveKeyWithValue("app", "client"))
		Expect(netpol.Spec.Ingress[0].From[1].NamespaceSelector.MatchLabels).To(
			HaveKeyWithValue(namespaceNameLabel, "mcp-operator-system"))
		Expect(netpol.Spec.Ingress[0].From[1].PodSelector.MatchLabels).To(
			HaveKeyWithValue("control-plane", "controller-manager"))
	})
})
