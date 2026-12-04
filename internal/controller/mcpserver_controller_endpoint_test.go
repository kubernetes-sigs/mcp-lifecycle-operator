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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	acv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1/applyconfiguration/api/v1"
)

func TestWorkloadStatusConfiguration(t *testing.T) {
	t.Parallel()

	t.Run("managed workload uses deployment name and image summary", func(t *testing.T) {
		t.Parallel()
		server := &mcpv1.MCPServer{
			ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "apps", Generation: 3},
			Spec: mcpv1.MCPServerSpec{
				Source: mcpv1.Source{
					Type: mcpv1.SourceTypeContainerImage,
					ContainerImage: &mcpv1.ContainerImageSource{
						Ref: "ghcr.io/example/mcp:v1",
					},
				},
				Config: mcpv1.ServerConfig{Port: 8080},
			},
		}

		status := workloadStatusConfiguration(server, 2, 1)

		if status.ObservedGeneration == nil || *status.ObservedGeneration != 3 {
			t.Fatalf("ObservedGeneration = %v, want 3", status.ObservedGeneration)
		}
		if status.ServiceName == nil || *status.ServiceName != "demo" {
			t.Fatalf("ServiceName = %v, want demo", status.ServiceName)
		}
		if status.DeploymentName == nil || *status.DeploymentName != "demo" {
			t.Fatalf("DeploymentName = %v, want demo", status.DeploymentName)
		}
		if status.WorkloadName != nil {
			t.Fatalf("WorkloadName = %v, want nil for managed mode", status.WorkloadName)
		}
		if status.WorkloadSummary == nil || *status.WorkloadSummary != "ghcr.io/example/mcp:v1" {
			t.Fatalf("WorkloadSummary = %v, want image ref", status.WorkloadSummary)
		}
		if status.Replicas == nil || *status.Replicas != 2 {
			t.Fatalf("Replicas = %v, want 2", status.Replicas)
		}
		if status.ReadyReplicas == nil || *status.ReadyReplicas != 1 {
			t.Fatalf("ReadyReplicas = %v, want 1", status.ReadyReplicas)
		}
	})

	t.Run("BYO workload uses kind/name identity", func(t *testing.T) {
		t.Parallel()
		server := &mcpv1.MCPServer{
			ObjectMeta: metav1.ObjectMeta{Name: "byo", Namespace: "apps", Generation: 7},
			Spec: mcpv1.MCPServerSpec{
				WorkloadRef: &mcpv1.WorkloadReference{
					Kind: mcpv1.WorkloadKindDeployment,
					Name: "external-mcp",
				},
				Config: mcpv1.ServerConfig{Port: 8080},
			},
		}

		status := workloadStatusConfiguration(server, 1, 1)

		if status.DeploymentName != nil {
			t.Fatalf("DeploymentName = %v, want nil for BYO", status.DeploymentName)
		}
		if status.WorkloadName == nil || *status.WorkloadName != "Deployment/external-mcp" {
			t.Fatalf("WorkloadName = %v, want Deployment/external-mcp", status.WorkloadName)
		}
		if status.WorkloadSummary == nil || *status.WorkloadSummary != "BYO:Deployment/external-mcp" {
			t.Fatalf("WorkloadSummary = %v, want BYO:Deployment/external-mcp", status.WorkloadSummary)
		}
		if status.ServiceName == nil || *status.ServiceName != "byo" {
			t.Fatalf("ServiceName = %v, want byo", status.ServiceName)
		}
	})
}

func TestWithAddressWhenVerified(t *testing.T) {
	t.Parallel()

	url := "http://demo.apps.svc.cluster.local:8080/mcp"
	newStatus := func() *acv1.MCPServerStatusApplyConfiguration {
		return acv1.MCPServerStatus().WithObservedGeneration(1)
	}

	t.Run("verified true publishes address", func(t *testing.T) {
		t.Parallel()
		status := withAddressWhenVerified(newStatus(), metav1.Condition{
			Type:   ConditionTypeVerified,
			Status: metav1.ConditionTrue,
			Reason: ReasonVerified,
		}, url)
		if status.Address == nil || status.Address.URL == nil || *status.Address.URL != url {
			t.Fatalf("Address = %+v, want URL %q", status.Address, url)
		}
	})

	t.Run("auth skipped still publishes address", func(t *testing.T) {
		t.Parallel()
		status := withAddressWhenVerified(newStatus(), metav1.Condition{
			Type:   ConditionTypeVerified,
			Status: metav1.ConditionTrue,
			Reason: ReasonAuthSkipped,
		}, url)
		if status.Address == nil || status.Address.URL == nil || *status.Address.URL != url {
			t.Fatalf("Address = %+v, want URL %q for AuthSkipped", status.Address, url)
		}
	})

	t.Run("verified false omits address", func(t *testing.T) {
		t.Parallel()
		status := withAddressWhenVerified(newStatus(), metav1.Condition{
			Type:   ConditionTypeVerified,
			Status: metav1.ConditionFalse,
			Reason: "HandshakeFailed",
		}, url)
		if status.Address != nil {
			t.Fatalf("Address = %+v, want nil when Verified is False", status.Address)
		}
	})
}

func TestServerInfoToAC(t *testing.T) {
	t.Parallel()

	t.Run("empty info", func(t *testing.T) {
		t.Parallel()
		si := serverInfoToAC(&mcpv1.MCPServerInfo{})
		if si.Name != nil || si.Version != nil || si.ProtocolVersion != nil || si.Instructions != nil || si.Capabilities != nil {
			t.Fatalf("expected empty apply config, got %+v", si)
		}
	})

	t.Run("full info with capabilities", func(t *testing.T) {
		t.Parallel()
		si := serverInfoToAC(&mcpv1.MCPServerInfo{
			Name:            "demo",
			Version:         "1.2.3",
			ProtocolVersion: "2024-11-05",
			Instructions:    "use tools carefully",
			Capabilities: &mcpv1.MCPServerCapabilities{
				Tools:       true,
				Resources:   true,
				Prompts:     false,
				Completions: true,
			},
		})
		if si.Name == nil || *si.Name != "demo" {
			t.Fatalf("Name = %v, want demo", si.Name)
		}
		if si.Version == nil || *si.Version != "1.2.3" {
			t.Fatalf("Version = %v, want 1.2.3", si.Version)
		}
		if si.ProtocolVersion == nil || *si.ProtocolVersion != "2024-11-05" {
			t.Fatalf("ProtocolVersion = %v, want 2024-11-05", si.ProtocolVersion)
		}
		if si.Instructions == nil || *si.Instructions != "use tools carefully" {
			t.Fatalf("Instructions = %v", si.Instructions)
		}
		if si.Capabilities == nil {
			t.Fatal("Capabilities is nil")
		}
		if si.Capabilities.Tools == nil || !*si.Capabilities.Tools {
			t.Fatalf("Tools = %v, want true", si.Capabilities.Tools)
		}
		if si.Capabilities.Resources == nil || !*si.Capabilities.Resources {
			t.Fatalf("Resources = %v, want true", si.Capabilities.Resources)
		}
		if si.Capabilities.Prompts == nil || *si.Capabilities.Prompts {
			t.Fatalf("Prompts = %v, want false", si.Capabilities.Prompts)
		}
		if si.Capabilities.Completions == nil || !*si.Capabilities.Completions {
			t.Fatalf("Completions = %v, want true", si.Capabilities.Completions)
		}
	})
}

func TestMCPServiceURLScheme(t *testing.T) {
	t.Parallel()

	server := &mcpv1.MCPServer{
		ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "apps"},
		Spec: mcpv1.MCPServerSpec{
			Config: mcpv1.ServerConfig{Port: 8443},
			Transport: &mcpv1.TransportConfig{
				TLS: &mcpv1.TLSClientConfig{Enabled: true},
			},
		},
	}
	got := mcpServiceURL(server, ServiceEndpoint{Name: "server", Port: 8443}, "cluster.local", "/mcp")
	want := "https://server.apps.svc.cluster.local:8443/mcp"
	if got != want {
		t.Fatalf("mcpServiceURL() = %q, want %q", got, want)
	}
}
