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

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"

	f "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework/labels/category"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework/labels/scenario"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework/labels/speed"
)

const (
	// dispatcherServicePort is the port the dispatcher Service exposes MCP on
	// (mirrors the controller's dispatcherPort; the two packages cannot share a
	// constant across the e2e build tag boundary).
	dispatcherServicePort = 8080
	// dispatcherMCPPath is the HTTP path the dispatcher serves MCP on.
	dispatcherMCPPath = "/mcp"
)

// Opt-in and configuration for the Code Mode scale-to-zero scenario. It is
// skipped by default because it requires:
//   - an OpenShell gateway that the dispatcher can reach, and the operator
//     started with --openshell-config-secret naming a Secret in the code-mode
//     namespace that holds its address and mTLS client identity,
//   - the dispatcher and OpenShell runner images built and reachable
//     (the latter wired as the operator's --runner-image), and
//   - an MCPToolset already reconciled to Ready on the cluster.
const (
	// codeModeE2EEnv, when set to a non-empty value, enables this scenario.
	codeModeE2EEnv = "CODEMODE_E2E"
	// codeModeDispatcherDeploymentEnv names the dispatcher Deployment to observe.
	// For examples/mcptoolset-ops.yaml, find it with
	// kubectl get deploy -A -l mcp.x-k8s.io/toolset=ops-toolset.
	codeModeDispatcherDeploymentEnv = "CODEMODE_DISPATCHER_DEPLOYMENT"
	// codeModeDispatcherNamespaceEnv is the dispatcher Deployment's namespace,
	// the operator's --code-mode-namespace. It defaults to the operator
	// namespace, which is also the flag's default.
	codeModeDispatcherNamespaceEnv = "CODEMODE_DISPATCHER_NAMESPACE"
	// operatorDeploymentName is the operator's controller-manager Deployment.
	operatorDeploymentName = "mcp-lifecycle-operator-controller-manager"
)

// TestCodeModeOperatorOffHotPath documents and, when opted in, validates that
// the operator reconciles long-lived infrastructure only and is NOT on the
// per-execution hot path. The dispatcher calls the OpenShell gateway directly,
// so executions must keep working with the operator scaled to zero.
//
// Manual procedure:
//
//  1. Apply examples/mcptoolset-ops.yaml and wait for the MCPToolset to report
//     Ready=True; capture status.executeEndpoint.
//  2. Run an execute_code call against the endpoint and confirm
//     it returns a single combined result.
//  3. Scale the operator to zero:
//     kubectl -n <operator-ns> scale deploy mcp-lifecycle-operator-controller-manager --replicas=0
//  4. Re-run the execute_code call from step 2.
//
// Expected: the execution still succeeds, because the dispatcher data plane runs
// independently of the reconcile loop. The in-process complement (dispatcher
// running against a fake executor with no controller running) is covered by
// TestRunReturnsSingleCombinedResult in cmd/codemode-dispatcher (research R8).
//
// Set CODEMODE_E2E and CODEMODE_DISPATCHER_DEPLOYMENT to run this scenario.
// It checks that both MCP discovery and execution work with the operator stopped.
func TestCodeModeOperatorOffHotPath(t *testing.T) {
	// This scenario stops the shared operator, so it must run serially.
	feature := features.New("Code mode: operator off the execution hot path").
		WithLabel(category.Label, category.Resilience).
		WithLabel(speed.Label, speed.Slow).
		WithLabel(scenario.Label, scenario.Recovery).
		Assess("dispatcher keeps serving while the operator is scaled to zero", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			if os.Getenv(codeModeE2EEnv) == "" {
				t.Skipf("set %s=1 (and %s to a Ready toolset's dispatcher Deployment) to run the scale-to-zero scenario; "+
					"see the documented procedure on this test and the fake-executor unit test in cmd/codemode-dispatcher",
					codeModeE2EEnv, codeModeDispatcherDeploymentEnv)
			}

			dispatcherName := os.Getenv(codeModeDispatcherDeploymentEnv)
			if dispatcherName == "" {
				t.Skipf("set %s to the dispatcher Deployment to run this scenario "+
					"(kubectl get deploy -A -l mcp.x-k8s.io/toolset=ops-toolset)", codeModeDispatcherDeploymentEnv)
			}
			opRef := f.MustDiscoverOperatorOnce(ctx, cfg, t)
			dispatcherNs := dispatcherNamespace(opRef.Namespace)

			r := cfg.Client().Resources()

			// The dispatcher must be serving before we take the operator down.
			dispatcher := &appsv1.Deployment{}
			if err := r.Get(ctx, dispatcherName, dispatcherNs, dispatcher); err != nil {
				t.Fatalf("dispatcher Deployment %s/%s not found (apply examples/mcptoolset-ops.yaml first): %v",
					dispatcherNs, dispatcherName, err)
			}
			if dispatcher.Status.AvailableReplicas < 1 {
				t.Fatalf("dispatcher %s/%s has no available replicas before scale-to-zero", dispatcherNs, dispatcherName)
			}

			// Scale the operator to zero, restoring the original replica count when done.
			operator := &appsv1.Deployment{}
			if err := r.Get(ctx, operatorDeploymentName, opRef.Namespace, operator); err != nil {
				t.Fatalf("operator Deployment %s/%s not found: %v", opRef.Namespace, operatorDeploymentName, err)
			}
			original := int32(1)
			if operator.Spec.Replicas != nil {
				original = *operator.Spec.Replicas
			}
			t.Cleanup(func() {
				restoreCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				restore := &appsv1.Deployment{}
				if err := r.Get(restoreCtx, operatorDeploymentName, opRef.Namespace, restore); err != nil {
					t.Errorf("could not reload operator Deployment to restore replicas: %v", err)
					return
				}
				restore.Spec.Replicas = &original
				if err := r.Update(restoreCtx, restore); err != nil {
					t.Errorf("could not restore operator replicas to %d: %v", original, err)
					return
				}
				if err := wait.For(func(ctx context.Context) (bool, error) {
					if err := r.Get(ctx, operatorDeploymentName, opRef.Namespace, restore); err != nil {
						return false, err
					}
					return restore.Status.ObservedGeneration >= restore.Generation && restore.Status.AvailableReplicas >= original, nil
				}, wait.WithContext(restoreCtx)); err != nil {
					t.Errorf("waiting for restored operator to become available: %v", err)
				}
			})

			zero := int32(0)
			operator.Spec.Replicas = &zero
			if err := r.Update(ctx, operator); err != nil {
				t.Fatalf("scaling operator to zero: %v", err)
			}
			t.Logf("scaled operator %s/%s to zero replicas", opRef.Namespace, operatorDeploymentName)

			waitForOperatorDown(ctx, t, r, operator)

			// The dispatcher data plane must be unaffected: it keeps its available
			// replicas with no reconcile loop running.
			after := &appsv1.Deployment{}
			if err := r.Get(ctx, dispatcherName, dispatcherNs, after); err != nil {
				t.Fatalf("dispatcher Deployment %s/%s disappeared while operator was down: %v", dispatcherNs, dispatcherName, err)
			}
			if after.Status.AvailableReplicas < 1 {
				t.Fatalf("dispatcher %s/%s lost its available replicas while the operator was scaled to zero", dispatcherNs, dispatcherName)
			}
			t.Logf("dispatcher %s/%s still has %d available replica(s) with the operator scaled to zero",
				dispatcherNs, dispatcherName, after.Status.AvailableReplicas)

			// Connect to the dispatcher Service over the API-server proxy (the same
			// node-agnostic transport the MCP handshake test uses) and drive a real
			// execute_code round-trip while the operator is down.
			httpClient, dispatcherURL := f.ServiceProxyHTTPClient(t, cfg,
				dispatcherNs, dispatcherName, dispatcherServicePort, dispatcherMCPPath)
			mcpClient := mcp.NewClient(&mcp.Implementation{Name: "e2e-codemode-client", Version: "v0.0.1"}, nil)
			connectCtx, cancelConnect := context.WithTimeout(ctx, time.Minute)
			session, err := mcpClient.Connect(connectCtx,
				&mcp.StreamableClientTransport{Endpoint: dispatcherURL, HTTPClient: httpClient}, nil)
			cancelConnect()
			if err != nil {
				t.Fatalf("connecting to dispatcher %s/%s over the API-server proxy: %v", dispatcherNs, dispatcherName, err)
			}
			defer func() { _ = session.Close() }()

			// Discovery dials the allow-listed backends for their tools/list, so a
			// successful, non-empty catalog proves the dispatcher reaches a backend
			// with no operator involved.
			discoveryCtx, cancelDiscovery := context.WithTimeout(ctx, time.Minute)
			lt, err := session.CallTool(discoveryCtx, &mcp.CallToolParams{Name: "list_toolsets"})
			cancelDiscovery()
			if err != nil {
				t.Fatalf("list_toolsets while operator down: %v", err)
			}
			assertNonEmptyCodeModeCatalog(t, lt)
			t.Logf("list_toolsets succeeded with the operator down: %s", mcpResultText(lt))

			// Execute a script in a fresh sandbox and verify the single returned
			// result. This exercises the full create -> run -> delete path in the
			// data plane with the reconcile loop stopped.
			// Allow the 120-second execution plus sandbox startup, result
			// retrieval and cleanup without consuming the discovery budget.
			executeCtx, cancelExecute := context.WithTimeout(ctx, 6*time.Minute)
			defer cancelExecute()
			exec, err := session.CallTool(executeCtx, &mcp.CallToolParams{
				Name:      "execute_code",
				Arguments: map[string]any{"code": "return 6 * 7;", "toolset": after.Annotations["mcp.x-k8s.io/toolset"], "timeout": 120},
			})
			if err != nil {
				t.Fatalf("execute_code while operator down: %v", err)
			}
			if exec.IsError {
				t.Fatalf("execute_code transport error: %s", mcpResultText(exec))
			}
			out, ok := exec.StructuredContent.(map[string]any)
			if !ok {
				t.Fatalf("execute_code structured content = %T; want object (%s)", exec.StructuredContent, mcpResultText(exec))
			}
			if errObj, present := out["error"]; present && errObj != nil {
				t.Fatalf("execute_code returned an error with the operator down: %v", errObj)
			}
			// The MCP Go SDK decodes numbers in structured content as
			// json.Number, so compare the decoded text.
			if got := out["result"]; fmt.Sprint(got) != "42" {
				t.Fatalf("execute_code result = %v (%T); want 42", got, got)
			}
			t.Logf("execute_code returned 42 with the operator scaled to zero (data plane is self-sufficient)")

			return ctx
		}).
		Feature()

	testenv.Test(t, feature)
}

func assertNonEmptyCodeModeCatalog(t *testing.T, res *mcp.CallToolResult) {
	t.Helper()
	if res.IsError {
		t.Fatalf("list_toolsets reported an error: %s", mcpResultText(res))
	}
	var catalog struct {
		Toolsets []struct {
			Servers []struct {
				Tools []json.RawMessage `json:"tools"`
			} `json:"servers"`
		} `json:"toolsets"`
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("encoding list_toolsets content: %v", err)
	}
	if err := json.Unmarshal(data, &catalog); err != nil {
		t.Fatalf("decoding list_toolsets content: %v", err)
	}
	for _, toolset := range catalog.Toolsets {
		for _, server := range toolset.Servers {
			if len(server.Tools) > 0 {
				return
			}
		}
	}
	t.Fatalf("list_toolsets returned no backend tools: %s", mcpResultText(res))
}

func dispatcherNamespace(operatorNamespace string) string {
	if namespace := os.Getenv(codeModeDispatcherNamespaceEnv); namespace != "" {
		return namespace
	}
	return operatorNamespace
}

// mcpResultText concatenates the text content of an MCP tool result, for logging
// and error messages.
func mcpResultText(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var b []byte
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b = append(b, tc.Text...)
		}
	}
	return string(b)
}

// waitForOperatorDown waits for the Deployment to observe the scale-down and
// for all its pods, including terminating ones, to disappear.
func waitForOperatorDown(ctx context.Context, t *testing.T, r *resources.Resources, operator *appsv1.Deployment) {
	t.Helper()
	selector, err := metav1.LabelSelectorAsSelector(operator.Spec.Selector)
	if err != nil || selector.String() == "" {
		t.Fatalf("operator Deployment %s/%s has no usable pod selector: %v", operator.Namespace, operator.Name, err)
	}
	if err := wait.For(func(ctx context.Context) (bool, error) {
		var current appsv1.Deployment
		if err := r.Get(ctx, operator.Name, operator.Namespace, &current); err != nil {
			return false, err
		}
		if current.Status.ObservedGeneration < current.Generation || current.Status.Replicas != 0 ||
			current.Spec.Replicas == nil || *current.Spec.Replicas != 0 {
			return false, nil
		}
		var pods corev1.PodList
		if err := r.List(ctx, &pods, resources.WithFieldSelector("metadata.namespace="+operator.Namespace),
			resources.WithLabelSelector(selector.String())); err != nil {
			return false, err
		}
		return len(pods.Items) == 0, nil
	}, wait.WithContext(ctx), wait.WithTimeout(2*time.Minute), wait.WithInterval(5*time.Second), wait.WithImmediate()); err != nil {
		t.Fatalf("waiting for operator %s/%s to scale down and remove its pods: %v", operator.Namespace, operator.Name, err)
	}
	t.Logf("operator %s/%s reports 0 replicas and has no pods", operator.Namespace, operator.Name)
}
