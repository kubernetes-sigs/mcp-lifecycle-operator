//go:build e2e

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

package upgrade

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestProbeIngressPolicyIsNarrowlyScoped(t *testing.T) {
	client := fake.NewSimpleClientset()
	if err := createProbeIngressPolicy(t.Context(), client, "fixture", "stable", "mutable"); err != nil {
		t.Fatal(err)
	}
	policy, err := client.NetworkingV1().NetworkPolicies("fixture").Get(t.Context(), "upgrade-probe-ingress", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if policy.Namespace != "fixture" || policy.Spec.PodSelector.MatchExpressions == nil || len(policy.Spec.PodSelector.MatchExpressions) != 1 {
		t.Fatalf("unexpected policy target: %+v", policy.Spec.PodSelector)
	}
	target := policy.Spec.PodSelector.MatchExpressions[0]
	if target.Key != "mcp-server" || target.Operator != metav1.LabelSelectorOpIn || !reflect.DeepEqual(target.Values, []string{"stable", "mutable"}) {
		t.Errorf("policy target = %+v, want only stable and mutable server pods", target)
	}
	if !reflect.DeepEqual(policy.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}) || len(policy.Spec.Ingress) != 1 || len(policy.Spec.Egress) != 0 {
		t.Fatalf("policy must restrict ingress only: %+v", policy.Spec)
	}
	rule := policy.Spec.Ingress[0]
	if len(rule.From) != 1 || rule.From[0].PodSelector == nil || rule.From[0].NamespaceSelector != nil ||
		!reflect.DeepEqual(rule.From[0].PodSelector.MatchLabels, map[string]string{probePodLabel: "true"}) {
		t.Errorf("policy sources = %+v, want same-namespace labelled probes only", rule.From)
	}
	if len(rule.Ports) != 1 || rule.Ports[0].Protocol == nil || *rule.Ports[0].Protocol != corev1.ProtocolTCP ||
		rule.Ports[0].Port == nil || rule.Ports[0].Port.IntVal != probeMCPPort {
		t.Errorf("policy ports = %+v, want TCP %d only", rule.Ports, probeMCPPort)
	}
}
