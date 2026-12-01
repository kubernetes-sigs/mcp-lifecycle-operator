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

package framework

import (
	"context"
	"errors"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1beta1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1beta1"
	mcpcontroller "github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/controller"
)

type sampleClient struct {
	server      mcpv1beta1.MCPServer
	v1          mcpv1.MCPServer
	dep         appsv1.Deployment
	svc         corev1.Service
	netpol      networkingv1.NetworkPolicy
	err         error
	failAt      int
	gets        int
	pods        corev1.PodList
	listOptions []metav1.ListOptions
}

func (c *sampleClient) Get(_ context.Context, name, namespace string, obj k8s.Object) error {
	c.gets++
	if c.err != nil && (c.failAt == 0 || c.gets == c.failAt) {
		return c.err
	}
	switch out := obj.(type) {
	case *mcpv1beta1.MCPServer:
		*out = *c.server.DeepCopy()
	case *mcpv1.MCPServer:
		*out = *c.v1.DeepCopy()
	case *appsv1.Deployment:
		*out = *c.dep.DeepCopy()
	case *corev1.Service:
		*out = *c.svc.DeepCopy()
	case *networkingv1.NetworkPolicy:
		*out = *c.netpol.DeepCopy()
	default:
		return errors.New("unexpected object")
	}
	return nil
}

func (c *sampleClient) List(_ context.Context, obj k8s.ObjectList, options ...resources.ListOption) error {
	if out, ok := obj.(*corev1.PodList); ok {
		listOptions := &metav1.ListOptions{}
		for _, option := range options {
			option(listOptions)
		}
		c.listOptions = append(c.listOptions, *listOptions)
		fieldSelector, err := fields.ParseSelector(listOptions.FieldSelector)
		if err != nil {
			return err
		}
		labelSelector, err := labels.Parse(listOptions.LabelSelector)
		if err != nil {
			return err
		}
		out.Items = nil
		for _, pod := range c.pods.Items {
			if fieldSelector.Matches(fields.Set{"metadata.namespace": pod.Namespace}) && labelSelector.Matches(labels.Set(pod.Labels)) {
				out.Items = append(out.Items, *pod.DeepCopy())
			}
		}
		return nil
	}
	return errors.New("unexpected list")
}

func assertPodListSelectors(t *testing.T, options metav1.ListOptions) {
	t.Helper()
	if options.FieldSelector != "metadata.namespace=ns" || options.LabelSelector != "app=server" {
		t.Fatalf("pod list selectors = field %q, label %q", options.FieldSelector, options.LabelSelector)
	}
}

func TestCheckUpgradeSampleContinuesByReturningErrors(t *testing.T) {
	client := &sampleClient{
		server: mcpv1beta1.MCPServer{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "ns", UID: "server-uid"}, Status: mcpv1beta1.MCPServerStatus{Conditions: []metav1.Condition{
			{Type: mcpcontroller.ConditionTypeAvailable, Status: metav1.ConditionTrue},
			{Type: mcpcontroller.ConditionTypeAccepted, Status: metav1.ConditionTrue},
			{Type: "Verified", Status: metav1.ConditionTrue},
		}}},
		v1:  mcpv1.MCPServer{ObjectMeta: metav1.ObjectMeta{UID: "server-uid"}},
		dep: appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", UID: "dep-uid"}, Spec: appsv1.DeploymentSpec{Replicas: new(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "server"}}}},
		pods: corev1.PodList{Items: []corev1.Pod{
			//nolint:modernize // Keep keyed fields for external Kubernetes API structs.
			{ObjectMeta: metav1.ObjectMeta{Name: "server-0", Namespace: "ns", UID: "pod-uid", Labels: map[string]string{"app": "server"}}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "server", RestartCount: 0}}}},
			//nolint:modernize // Keep keyed fields for external Kubernetes API structs.
			{ObjectMeta: metav1.ObjectMeta{Name: "server-0", Namespace: "other-ns", UID: "other-pod-uid", Labels: map[string]string{"app": "server"}}},
		}},
		svc:    corev1.Service{ObjectMeta: metav1.ObjectMeta{UID: "svc-uid"}},
		netpol: networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{UID: "netpol-uid"}},
	}
	captured, err := CaptureUpgradeResources(context.Background(), client, "ns", "server")
	if err != nil {
		t.Fatal(err)
	}
	ids := captured
	if ids.Namespace != "ns" || ids.Name != "server" || ids.MCPServerUID != "server-uid" || ids.DeploymentUID != "dep-uid" || ids.ServiceUID != "svc-uid" || ids.NetworkPolicyUID != "netpol-uid" || len(ids.Pods) != 1 || ids.Pods["server-0"].UID != "pod-uid" {
		t.Fatalf("captured baseline = %+v", ids)
	}
	assertPodListSelectors(t, client.listOptions[0])
	if err := CheckUpgradeSample(context.Background(), client, ids, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	assertPodListSelectors(t, client.listOptions[1])
	client.server.ResourceVersion = "changed"
	client.server.Status.Replicas = 1
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err != nil {
		t.Fatalf("bookkeeping status update was rejected: %v", err)
	}
	client.pods.Items[0].UID = "replacement"
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err == nil || !strings.Contains(err.Error(), "UID changed") {
		t.Fatalf("stable pod replacement was accepted: %v", err)
	}
	client.pods.Items[0].UID = "pod-uid"
	client.pods.Items[0].Status.ContainerStatuses[0].RestartCount++
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err == nil || !strings.Contains(err.Error(), "restart counts changed") {
		t.Fatalf("stable pod restart was accepted: %v", err)
	}
	client.pods.Items[0].Status.ContainerStatuses[0].RestartCount--
	client.dep.Spec.Template.Labels = map[string]string{"changed": "true"}
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err == nil || !strings.Contains(err.Error(), "template changed") {
		t.Fatalf("stable template change was accepted: %v", err)
	}
	client.dep.Spec.Template.Labels = nil
	client.dep.Spec.Replicas = new(int32(2))
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err == nil || !strings.Contains(err.Error(), "desired replicas changed") {
		t.Fatalf("stable Deployment replica change was accepted: %v", err)
	}
	client.dep.Spec.Replicas = new(int32(1))
	client.server.Generation++
	client.server.Spec.ExtraAnnotations = map[string]string{"changed": "true"}
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err == nil || !strings.Contains(err.Error(), "desired state changed") {
		t.Fatalf("stable desired state change was accepted: %v", err)
	}
	client.server.Generation--
	client.server.Spec.ExtraAnnotations = nil
	probeErr := errors.New("temporarily unavailable")
	calls := 0
	if err := CheckUpgradeSample(context.Background(), client, ids, func(context.Context) error { calls++; return probeErr }); !errors.Is(err, probeErr) {
		t.Fatalf("probe error not returned: %v", err)
	}
	if calls != 1 {
		t.Fatalf("availability probe retried an outage: calls=%d", calls)
	}
	if err := CheckUpgradeV1Read(context.Background(), client, "ns", "server", "server-uid"); err != nil {
		t.Fatalf("same object not readable through v1: %v", err)
	}
	client.v1.UID = "replacement"
	if err := CheckUpgradeV1Read(context.Background(), client, "ns", "server", "server-uid"); err == nil {
		t.Fatal("replacement v1 resource was accepted")
	}
	client.err = errors.New("API temporarily unavailable")
	for failAt := 1; failAt <= 4; failAt++ {
		client.gets, client.failAt = 0, failAt
		if _, err := CaptureUpgradeResources(context.Background(), client, "ns", "server"); !errors.Is(err, client.err) {
			t.Fatalf("baseline capture ignored resource lookup %d failure: %v", failAt, err)
		}
	}
	client.failAt = 0
	if err := CheckUpgradeV1Read(context.Background(), client, "ns", "server", "server-uid"); !errors.Is(err, client.err) {
		t.Fatalf("v1 API error not returned: %v", err)
	}
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err == nil {
		t.Fatal("API error not returned")
	}
}

func TestCheckMutableReplicaStateRequiresFreshGenerationAndReadyDeployment(t *testing.T) {
	replicas := int32(3)
	client := &sampleClient{
		server: mcpv1beta1.MCPServer{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "ns", UID: "server-uid", Generation: 2}, Spec: mcpv1beta1.MCPServerSpec{Runtime: mcpv1beta1.RuntimeConfig{Replicas: &replicas}}, Status: mcpv1beta1.MCPServerStatus{ObservedGeneration: 2, Conditions: []metav1.Condition{
			{Type: mcpcontroller.ConditionTypeAvailable, Status: metav1.ConditionTrue, ObservedGeneration: 2},
			{Type: mcpcontroller.ConditionTypeAccepted, Status: metav1.ConditionTrue, ObservedGeneration: 2},
		}}},
		dep:    appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{UID: "dep-uid", Generation: 2}, Spec: appsv1.DeploymentSpec{Replicas: &replicas}, Status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 3, ReadyReplicas: 3, AvailableReplicas: 3}},
		svc:    corev1.Service{ObjectMeta: metav1.ObjectMeta{UID: "svc-uid"}},
		netpol: networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{UID: "netpol-uid"}},
	}
	ids := UpgradeResources{Namespace: "ns", Name: "server", MCPServerUID: "server-uid", DeploymentUID: "dep-uid", ServiceUID: "svc-uid", NetworkPolicyUID: "netpol-uid"}
	if err := CheckMutableReplicaState(context.Background(), client, ids, 1, 3); err != nil {
		t.Fatal(err)
	}
	client.server.Status.ObservedGeneration = 1
	if err := CheckMutableReplicaState(context.Background(), client, ids, 1, 3); err == nil {
		t.Fatal("stale MCPServer generation was accepted")
	}
	client.server.Status.ObservedGeneration = 2
	client.dep.Status.ReadyReplicas = 2
	if err := CheckMutableReplicaState(context.Background(), client, ids, 1, 3); err == nil {
		t.Fatal("Deployment below desired ready replicas was accepted")
	}
}

func TestMCPServerReadyAtGeneration(t *testing.T) {
	server := &mcpv1beta1.MCPServer{Generation: 3, Status: mcpv1beta1.MCPServerStatus{
		ObservedGeneration: 3,
		Conditions: []metav1.Condition{
			{Type: mcpcontroller.ConditionTypeAvailable, Status: metav1.ConditionTrue, ObservedGeneration: 3},
			{Type: mcpcontroller.ConditionTypeAccepted, Status: metav1.ConditionTrue, ObservedGeneration: 3},
			{Type: "Verified", Status: metav1.ConditionTrue, ObservedGeneration: 3},
		},
	}}
	if !MCPServerReadyAtGeneration(server) {
		t.Fatal("current True conditions were rejected")
	}
	server.Status.ObservedGeneration = 2
	if MCPServerReadyAtGeneration(server) {
		t.Fatal("stale observed generation was accepted")
	}
	server.Status.ObservedGeneration = 3
	server.Status.Conditions[0].ObservedGeneration = 2
	if MCPServerReadyAtGeneration(server) {
		t.Fatal("stale condition generation was accepted")
	}
}

func TestValidateMCPInitializeResponse(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body string
		wantErr                 bool
	}{
		{"json", "application/json", `{"jsonrpc":"2.0","id":1,"result":{"serverInfo":{"name":"server","version":"1"}}}`, false},
		{"sse", "text/event-stream", `event: message
data: {"jsonrpc":"2.0","id":1,"result":{"serverInfo":{"name":"server","version":"1"}}}

`, false},
		{"empty version", "application/json", `{"jsonrpc":"2.0","id":1,"result":{"serverInfo":{"name":"server","version":""}}}`, false},
		{"missing version", "application/json", `{"jsonrpc":"2.0","id":1,"result":{"serverInfo":{"name":"server"}}}`, true},
		{"wrong id", "application/json", `{"jsonrpc":"2.0","id":2,"result":{"serverInfo":{"name":"server","version":"1"}}}`, true},
		{"error result", "application/json", `{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"failed"}}`, true},
		{"malformed", "application/json", `{"result":{"serverInfo":`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateMCPInitializeResponse(tc.contentType, []byte(tc.body)); (err != nil) != tc.wantErr {
				t.Fatalf("ValidateMCPInitializeResponse() error = %v", err)
			}
		})
	}
}

func TestCheckUpgradeSampleRejectsLostConditionAndChangedUID(t *testing.T) {
	client := &sampleClient{
		server: mcpv1beta1.MCPServer{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "ns", UID: "replacement"}, Status: mcpv1beta1.MCPServerStatus{Conditions: []metav1.Condition{{Type: mcpcontroller.ConditionTypeAccepted, Status: metav1.ConditionTrue}}}},
		dep:    appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{UID: "dep-uid"}},
		svc:    corev1.Service{ObjectMeta: metav1.ObjectMeta{UID: "svc-uid"}},
		netpol: networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{UID: "replacement"}},
	}
	ids := UpgradeResources{Namespace: "ns", Name: "server", MCPServerUID: "server-uid", DeploymentUID: "dep-uid", ServiceUID: "svc-uid", NetworkPolicyUID: "netpol-uid"}
	probed := false
	err := CheckUpgradeSample(context.Background(), client, ids, func(context.Context) error { probed = true; return nil })
	if err == nil || !strings.Contains(err.Error(), "UID changed") || !strings.Contains(err.Error(), "Available") || !strings.Contains(err.Error(), "NetworkPolicy") || !probed {
		t.Fatalf("expected collected status/identity failures and endpoint probe, got %v (probed=%v)", err, probed)
	}
}
