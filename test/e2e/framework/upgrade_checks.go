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
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/e2e-framework/klient/k8s"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1beta1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1beta1"
	mcpcontroller "github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/controller"
)

// ResourceGetter is the part of e2e-framework's resource client used by upgrade checks.
type ResourceGetter interface {
	Get(context.Context, string, string, k8s.Object) error
}

// UpgradeResources records identities that must survive a disruptive operation.
type UpgradeResources struct {
	Namespace        string
	Name             string
	Generation       int64
	MCPServerUID     string
	DeploymentUID    string
	ServiceUID       string
	NetworkPolicyUID string
}

// CaptureUpgradeResources reads the MCPServer and its operator-managed backing
// Deployment, Service, and NetworkPolicy before disruption.
func CaptureUpgradeResources(ctx context.Context, r ResourceGetter, namespace, name string) (UpgradeResources, error) {
	ids := UpgradeResources{Namespace: namespace, Name: name}
	server := &mcpv1beta1.MCPServer{}
	if err := r.Get(ctx, name, namespace, server); err != nil {
		return ids, fmt.Errorf("get MCPServer: %w", err)
	}
	ids.Generation = server.Generation
	ids.MCPServerUID = string(server.UID)
	dep := &appsv1.Deployment{}
	if err := r.Get(ctx, name, namespace, dep); err != nil {
		return ids, fmt.Errorf("get backing Deployment: %w", err)
	}
	ids.DeploymentUID = string(dep.UID)
	svc := &corev1.Service{}
	if err := r.Get(ctx, name, namespace, svc); err != nil {
		return ids, fmt.Errorf("get backing Service: %w", err)
	}
	ids.ServiceUID = string(svc.UID)
	netpol := &networkingv1.NetworkPolicy{}
	if err := r.Get(ctx, name, namespace, netpol); err != nil {
		return ids, fmt.Errorf("get backing NetworkPolicy: %w", err)
	}
	ids.NetworkPolicyUID = string(netpol.UID)
	return ids, nil
}

// CheckUpgradeSample returns errors instead of failing a test, so transient
// failures can be recorded without stopping a continual sampling window.
func CheckUpgradeSample(ctx context.Context, r ResourceGetter, ids UpgradeResources, probe func(context.Context) error) error {
	var errs []error
	server := &mcpv1beta1.MCPServer{}
	if err := r.Get(ctx, ids.Name, ids.Namespace, server); err != nil {
		errs = append(errs, fmt.Errorf("get MCPServer: %w", err))
	} else {
		if string(server.UID) != ids.MCPServerUID {
			errs = append(errs, fmt.Errorf("MCPServer UID changed: got %q, want %q", server.UID, ids.MCPServerUID))
		}
		// The postcheck deliberately changes spec to require a fresh reconcile.
		// A briefly stale generation during that write is not an availability loss.
		if server.Status.ObservedGeneration < ids.Generation {
			errs = append(errs, fmt.Errorf("MCPServer observed generation regressed below baseline %d: got %d", ids.Generation, server.Status.ObservedGeneration))
		}
		for _, kind := range []string{mcpcontroller.ConditionTypeAvailable, mcpcontroller.ConditionTypeAccepted} {
			condition := GetMCPServerCondition(server, kind)
			if condition == nil || condition.Status != metav1.ConditionTrue {
				errs = append(errs, fmt.Errorf("MCPServer condition %s is missing or not True", kind))
			}
		}
	}
	for _, resource := range []struct {
		kind string
		uid  string
		obj  k8s.Object
	}{
		{"Deployment", ids.DeploymentUID, &appsv1.Deployment{}},
		{"Service", ids.ServiceUID, &corev1.Service{}},
		{"NetworkPolicy", ids.NetworkPolicyUID, &networkingv1.NetworkPolicy{}},
	} {
		if err := r.Get(ctx, ids.Name, ids.Namespace, resource.obj); err != nil {
			errs = append(errs, fmt.Errorf("get backing %s: %w", resource.kind, err))
			continue
		}
		if string(resource.obj.GetUID()) != resource.uid {
			errs = append(errs, fmt.Errorf("backing %s UID changed: got %q, want %q", resource.kind, resource.obj.GetUID(), resource.uid))
		}
	}
	if probe != nil {
		if err := probe(ctx); err != nil {
			errs = append(errs, fmt.Errorf("MCP endpoint probe: %w", err))
		}
	}
	return errors.Join(errs...)
}

// MCPServerReadyAtGeneration rejects stale status left behind by the previous controller.
func MCPServerReadyAtGeneration(server *mcpv1beta1.MCPServer) bool {
	if server.Status.ObservedGeneration < server.Generation {
		return false
	}
	for _, kind := range []string{mcpcontroller.ConditionTypeAvailable, mcpcontroller.ConditionTypeAccepted} {
		condition := GetMCPServerCondition(server, kind)
		if condition == nil || condition.Status != metav1.ConditionTrue || condition.ObservedGeneration < server.Generation {
			return false
		}
	}
	return true
}

// CheckUpgradeV1Read verifies that the promoted v1 API reads the same object UID.
func CheckUpgradeV1Read(ctx context.Context, r ResourceGetter, namespace, name, uid string) error {
	server := &mcpv1.MCPServer{}
	if err := r.Get(ctx, name, namespace, server); err != nil {
		return fmt.Errorf("read upgraded MCPServer through v1: %w", err)
	}
	if string(server.UID) != uid {
		return fmt.Errorf("v1 MCPServer UID changed: got %q, want %q", server.UID, uid)
	}
	return nil
}

// ValidateMCPInitializeResponse validates a JSON-RPC initialize result in JSON or SSE form.
func ValidateMCPInitializeResponse(contentType string, body []byte) error {
	var messages [][]byte
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		var data []string
		for rawLine := range strings.SplitSeq(string(body), "\n") {
			line := strings.TrimSuffix(rawLine, "\r")
			if after, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimSpace(after))
			} else if line == "" && len(data) > 0 {
				messages = append(messages, []byte(strings.Join(data, "\n")))
				data = nil
			}
		}
		if len(data) > 0 {
			messages = append(messages, []byte(strings.Join(data, "\n")))
		}
	} else {
		messages = append(messages, body)
	}
	var parseErr error
	for _, message := range messages {
		var response struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Result  struct {
				ServerInfo struct {
					Name    string  `json:"name"`
					Version *string `json:"version"`
				} `json:"serverInfo"`
			} `json:"result"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(message, &response); err != nil {
			parseErr = err
			continue
		}
		var id int
		if err := json.Unmarshal(response.ID, &id); err != nil || id != 1 {
			continue
		}
		if response.JSONRPC != "2.0" || len(response.Error) > 0 || response.Result.ServerInfo.Name == "" || response.Result.ServerInfo.Version == nil {
			return fmt.Errorf("initialize JSON-RPC response is an error or has no valid serverInfo: %s", message)
		}
		return nil
	}
	if parseErr != nil {
		return fmt.Errorf("decode initialize response: %w", parseErr)
	}
	return fmt.Errorf("initialize response has no matching JSON-RPC result (id 1): %s", strconv.Quote(string(body)))
}
