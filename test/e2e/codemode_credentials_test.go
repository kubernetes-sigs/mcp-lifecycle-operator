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
	"os"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	appsv1 "k8s.io/api/apps/v1"

	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"

	f "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework/labels/category"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework/labels/scenario"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework/labels/speed"
)

// TestCodeModeBackendCredentials expects two toolsets for the auth-backend
// fixture, bound to providers containing a valid and invalid token respectively.
func TestCodeModeBackendCredentials(t *testing.T) {
	if os.Getenv("CODEMODE_CREDENTIALS_E2E") == "" {
		t.Skip("set CODEMODE_CREDENTIALS_E2E=1 with the OpenShell credential fixture deployed")
	}
	feature := features.New("Code Mode: backend credentials").
		WithLabel(category.Label, category.Lifecycle).
		WithLabel(speed.Label, speed.Slow).
		WithLabel(scenario.Label, scenario.Deploy).
		Assess("authenticates discovery and invocation using the bound OpenShell provider", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			ns := os.Getenv(codeModeDispatcherNamespaceEnv)
			if ns == "" {
				ns = f.MustDiscoverOperatorOnce(ctx, cfg, t).Namespace
			}
			for _, tc := range []struct {
				env     string
				allowed bool
			}{
				{env: "CODEMODE_CREDENTIALS_ALLOWED_DEPLOYMENT", allowed: true},
				{env: "CODEMODE_CREDENTIALS_DENIED_DEPLOYMENT"},
			} {
				t.Run(tc.env, func(t *testing.T) {
					name := os.Getenv(tc.env)
					if name == "" {
						t.Fatalf("set %s to the fixture dispatcher Deployment name", tc.env)
					}
					var deployment appsv1.Deployment
					if err := cfg.Client().Resources().Get(ctx, name, ns, &deployment); err != nil {
						t.Fatalf("getting fixture dispatcher: %v", err)
					}
					toolset := deployment.Annotations["mcp.x-k8s.io/toolset"]
					if toolset == "" {
						t.Fatal("fixture dispatcher has no toolset annotation")
					}
					checkCredentialedDispatcher(ctx, t, cfg, ns, name, toolset, tc.allowed)
				})
			}
			return ctx
		}).Feature()
	testenv.Test(t, feature)
}

func checkCredentialedDispatcher(ctx context.Context, t *testing.T, cfg *envconf.Config, namespace, name, toolset string, allowed bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	httpClient, endpoint := f.ServiceProxyHTTPClient(t, cfg, namespace, name, dispatcherServicePort, dispatcherMCPPath)
	client := mcp.NewClient(&mcp.Implementation{Name: "credential-e2e", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: endpoint, HTTPClient: httpClient, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connecting to dispatcher: %v", err)
	}
	defer func() { _ = session.Close() }()
	catalog, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_toolsets"})
	if err != nil || catalog.IsError {
		t.Fatalf("list_toolsets failed: %v", err)
	}
	var tools struct {
		Toolsets []struct {
			Servers []struct {
				Name  string
				Tools []struct{ Name string }
				Error string
			}
		}
	}
	raw, err := json.Marshal(catalog.StructuredContent)
	if err != nil {
		t.Fatalf("encoding catalog: %v", err)
	}
	if err := json.Unmarshal(raw, &tools); err != nil {
		t.Fatalf("decoding catalog: %v", err)
	}
	if len(tools.Toolsets) != 1 || len(tools.Toolsets[0].Servers) != 1 || tools.Toolsets[0].Servers[0].Name != "auth-backend" {
		t.Fatal("catalog should contain one toolset with the auth-backend fixture")
	}
	server := tools.Toolsets[0].Servers[0]
	if allowed {
		if server.Error != "" || len(server.Tools) != 1 || server.Tools[0].Name != "probe" {
			t.Fatalf("credentialed discovery did not return the probe tool: %s", server.Error)
		}
	} else if server.Error == "" || len(server.Tools) != 0 {
		t.Fatal("discovery should deny the invalid credential")
	}

	execution, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "execute_code",
		Arguments: map[string]any{
			"toolset": toolset, "code": `return tools.call("auth-backend", "probe", {});`,
		},
	})
	if err != nil {
		t.Fatalf("calling execute_code: %v", err)
	}
	if execution.IsError != !allowed {
		t.Fatalf("execute_code IsError = %t, want %t", execution.IsError, !allowed)
	}
	out, ok := execution.StructuredContent.(map[string]any)
	if !ok {
		t.Fatal("expected an execute_code envelope")
	}
	if allowed {
		result, ok := out["result"].(map[string]any)
		if out["error"] != nil || !ok || result["ok"] != true {
			t.Fatalf("credentialed execution did not return ok: %v", out)
		}
	} else if out["error"] == nil || out["result"] != nil {
		t.Fatal("execution should deny the invalid credential")
	}
}
