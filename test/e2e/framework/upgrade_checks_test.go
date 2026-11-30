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
	"sigs.k8s.io/e2e-framework/klient/k8s"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1beta1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1beta1"
	mcpcontroller "github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/controller"
)

type sampleClient struct {
	server mcpv1beta1.MCPServer
	v1     mcpv1.MCPServer
	dep    appsv1.Deployment
	svc    corev1.Service
	netpol networkingv1.NetworkPolicy
	err    error
	failAt int
	gets   int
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

func TestCheckUpgradeSampleContinuesByReturningErrors(t *testing.T) {
	client := &sampleClient{
		server: mcpv1beta1.MCPServer{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "ns", UID: "server-uid"}, Status: mcpv1beta1.MCPServerStatus{Conditions: []metav1.Condition{
			{Type: mcpcontroller.ConditionTypeAvailable, Status: metav1.ConditionTrue},
			{Type: mcpcontroller.ConditionTypeAccepted, Status: metav1.ConditionTrue},
			{Type: "Verified", Status: metav1.ConditionTrue},
		}}},
		v1:     mcpv1.MCPServer{ObjectMeta: metav1.ObjectMeta{UID: "server-uid"}},
		dep:    appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{UID: "dep-uid"}},
		svc:    corev1.Service{ObjectMeta: metav1.ObjectMeta{UID: "svc-uid"}},
		netpol: networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{UID: "netpol-uid"}},
	}
	ids := UpgradeResources{Namespace: "ns", Name: "server", MCPServerUID: "server-uid", DeploymentUID: "dep-uid", ServiceUID: "svc-uid", NetworkPolicyUID: "netpol-uid"}
	captured, err := CaptureUpgradeResources(context.Background(), client, "ns", "server")
	if err != nil || captured != ids {
		t.Fatalf("captured baseline = %+v, error %v; want %+v", captured, err, ids)
	}
	if err := CheckUpgradeSample(context.Background(), client, ids, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	// An intentional post-upgrade spec update must not manufacture an outage
	// merely because the healthy status still describes the baseline generation.
	client.server.Generation = 1
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err != nil {
		t.Fatalf("healthy server awaiting postcheck reconciliation was rejected: %v", err)
	}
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
