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

package openshell

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"testing"
	"time"

	openv1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"github.com/ai-openshell/sdk-go/openshell/v1/fake"
	pb "github.com/ai-openshell/sdk-go/proto/openshellv1"
	"google.golang.org/grpc"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

func TestSandboxPolicy(t *testing.T) {
	policy, err := sandboxPolicy([]codemode.Endpoint{
		{Server: "first", URL: "http://allowed.codemode-os.svc.cluster.local:8080/mcp"},
		{Server: "duplicate", URL: "http://allowed.codemode-os.svc.cluster.local:8080/another"},
		{Server: "second", URL: "https://second.codemode-os.svc.cluster.local/mcp"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if policy.Landlock.Compatibility != "hard_requirement" || len(policy.NetworkPolicies) != 1 {
		t.Fatalf("unexpected filesystem or network policy: %+v", policy)
	}
	rule := policy.NetworkPolicies["mcp_allowed"]
	if len(rule.Binaries) != 1 || rule.Binaries[0].Path != runnerPath {
		t.Fatalf("unexpected permitted binaries: %+v", rule.Binaries)
	}
	if len(rule.Endpoints) != 2 || rule.Endpoints[0].Host != "allowed.codemode-os.svc.cluster.local" ||
		rule.Endpoints[0].Port != 8080 || rule.Endpoints[1].Port != 443 {
		t.Fatalf("unexpected permitted endpoints: %+v", rule.Endpoints)
	}
}

func TestSandboxPolicyRejectsUnsafeEndpoints(t *testing.T) {
	for _, url := range []string{
		"http://*.svc/mcp", "http://172.30.1.2/mcp", "http://user:pass@backend.svc/mcp", "http://backend.svc:0",
	} {
		if _, err := sandboxPolicy([]codemode.Endpoint{{Server: "backend", URL: url}}); err == nil {
			t.Errorf("accepted unsafe endpoint %q", url)
		}
	}
}

type recordingGateway struct {
	pb.UnimplementedOpenShellServer
	creates chan *pb.CreateSandboxRequest
}

func (s *recordingGateway) CreateSandbox(_ context.Context, req *pb.CreateSandboxRequest) (*pb.SandboxResponse, error) {
	s.creates <- req
	return &pb.SandboxResponse{}, nil
}

func TestCreateSandboxSendsHardenedPolicy(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	t.Cleanup(server.Stop)
	gw := &recordingGateway{creates: make(chan *pb.CreateSandboxRequest, 1)}
	pb.RegisterOpenShellServer(server, gw)
	go func() { _ = server.Serve(listener) }()
	client, err := openv1.NewClient(openv1.Config{
		Address: "http://" + listener.Addr().String(), Auth: openv1.NoAuth(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	e := &Executor{gateway: client, workspace: defaultWorkspace}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	name, err := e.createSandbox(ctx, codemode.RunnerSpec{
		RunnerImage: "example.test/runner:v1", Code: "return 1;",
		AllowedEndpoints: []codemode.Endpoint{{Server: "test", URL: "http://allowed.ns.svc.cluster.local:8080/mcp"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	created := <-gw.creates
	if name != created.GetName() || len(name) > 19 {
		t.Fatalf("unexpected sandbox name: %q", name)
	}
	spec := created.GetSpec()
	rule := spec.GetPolicy().GetNetworkPolicies()["mcp_allowed"]
	if spec.GetPolicy().GetLandlock().GetCompatibility() != "hard_requirement" || len(rule.GetBinaries()) != 1 ||
		rule.GetBinaries()[0].GetPath() != runnerPath ||
		len(rule.GetEndpoints()) != 1 || rule.GetEndpoints()[0].GetPort() != 8080 {
		t.Fatalf("unexpected policy sent to gateway: %v", spec.GetPolicy())
	}
	if len(spec.GetEnvironment()) != 0 {
		t.Fatal("runner inputs must stay out of the persistent sandbox spec")
	}
}

// TestExecuteDeletesSandbox checks that Execute removes the sandbox it created
// when the execution fails, including after the caller's context is done.
func TestExecuteDeletesSandbox(t *testing.T) {
	spec := codemode.RunnerSpec{
		RunnerImage: "example.test/runner:v1", Code: "return 1;", Timeout: time.Minute,
		AllowedEndpoints: []codemode.Endpoint{{Server: "test", URL: "http://allowed.ns.svc.cluster.local:8080/mcp"}},
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for name, ctx := range map[string]context.Context{
		// The fake gateway does not implement exec, so the run step fails.
		"exec fails":        t.Context(),
		"context cancelled": cancelled,
	} {
		t.Run(name, func(t *testing.T) {
			client := fake.NewClient()
			t.Cleanup(func() { _ = client.Close() })
			e := &Executor{gateway: client, workspace: defaultWorkspace}
			if _, err := e.Execute(ctx, spec); err == nil {
				t.Fatal("Execute succeeded; want an error")
			}
			sandboxes, err := client.Sandboxes().ListAll(t.Context(), defaultWorkspace)
			if err != nil {
				t.Fatal(err)
			}
			if len(sandboxes) != 0 {
				t.Fatalf("Execute left %d sandboxes behind", len(sandboxes))
			}
		})
	}
}

func TestExecuteRequiresConfiguration(t *testing.T) {
	if _, err := (&Executor{}).Execute(t.Context(), codemode.RunnerSpec{}); err == nil {
		t.Fatal("Execute succeeded without a gateway client")
	}
}

func TestNewRequiresGatewayConfig(t *testing.T) {
	if _, err := New(""); err == nil {
		t.Fatal("New accepted an empty gateway configuration directory")
	}
}

// TestOpenShiftExecution requires the temporary cluster and its MCP fixtures.
func TestOpenShiftExecution(t *testing.T) {
	config, image := os.Getenv("MCPCODEMODE_OPENSHIFT_CONFIG"), os.Getenv("MCPCODEMODE_OPENSHIFT_IMAGE")
	if config == "" || image == "" {
		t.Skip("requires a live OpenShell gateway and runner image")
	}
	e, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.gateway.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	allowed := codemode.Endpoint{Server: "allowed", URL: "http://allowed.codemode-os.svc.cluster.local:8080/mcp"}
	spec := codemode.RunnerSpec{
		Namespace: "codemode-os", Toolset: "openshell-proof", RunnerImage: image,
		AllowedEndpoints: []codemode.Endpoint{allowed}, Timeout: 45 * time.Second,
		Code: `var result = tools.allowed.namespaces_list({});
			return {called: result !== null};`,
	}
	raw, err := e.Execute(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	var output struct {
		Result struct{ Called bool }
	}
	if err := json.Unmarshal(raw, &output); err != nil || !output.Result.Called {
		t.Fatalf("runner did not complete the allowed MCP call: %s (%v)", raw, err)
	}
	t.Log("allowed MCP call returned through the runner")

	// Probe the policy boundary in a sandbox that stays up across several runs.
	name, err := e.createSandbox(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("created OpenShell sandbox %s", name)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), cleanupTimeout)
		defer stop()
		for range 2 {
			if err := e.deleteSandbox(cleanup, name); err != nil {
				t.Errorf("deleting sandbox: %v", err)
			}
		}
	})
	if _, err := e.gateway.Sandboxes().WaitReady(ctx, e.workspace, name); err != nil {
		t.Fatal(err)
	}

	// Inject extra endpoints into the runner startup only so these calls reach
	// the OpenShell policy boundary independently of the runner allow-list.
	denyEndpoints, err := codemode.MarshalEndpoints([]codemode.Endpoint{
		{Server: "other", URL: "http://other.codemode-os.svc.cluster.local:8080/mcp"},
		{Server: "external", URL: "https://example.com/mcp"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, server := range []string{"other", "external"} {
		result, err := e.run(ctx, name, scriptCommand(
			`try { tools.call('`+server+`','namespaces_list',{}); }
				catch (e) { return e.name; } return 'unexpected success';`),
			map[string]string{codemode.EnvEndpoints: denyEndpoints, codemode.EnvTimeoutSeconds: "8"})
		if err != nil {
			t.Fatalf("probe for %s: %v", server, err)
		}
		var denied struct{ Result string }
		if err := json.Unmarshal(result.Stdout, &denied); err != nil || denied.Result != "ToolUnavailable" {
			t.Fatalf("probe for %s did not report blocked transport: %s (%v)", server, result.Stdout, err)
		}
		t.Logf("%s destination was blocked", server)
	}
	result, err := e.gateway.Exec().Run(ctx, e.workspace, name,
		[]string{"/usr/bin/curl", "--max-time", "4", "--silent", allowed.URL}, openv1.ExecOptions{NoLoginShell: true})
	if err != nil {
		t.Fatalf("probing allowed endpoint from a different binary: %v", err)
	}
	if result.ExitCode != 6 && result.ExitCode != 7 && result.ExitCode != 28 {
		t.Fatalf("curl exit code = %d, want a DNS or connection failure", result.ExitCode)
	}
	t.Log("curl could not reach the runner's allowed destination")
}
