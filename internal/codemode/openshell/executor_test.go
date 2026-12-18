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
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	openv1 "github.com/ai-openshell/sdk-go/openshell/v1"
	pb "github.com/ai-openshell/sdk-go/proto/openshellv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

func TestSandboxPolicy(t *testing.T) {
	policy, err := sandboxPolicy([]codemode.Endpoint{
		{Server: "first", URL: "http://allowed.codemode-os.svc.cluster.local:8080/mcp"},
		{Server: "duplicate", URL: "http://allowed.codemode-os.svc.cluster.local:8080/another"},
		{Server: "shared-http", URL: "http://second.codemode-os.svc.cluster.local:443/mcp"},
		{Server: "second", URL: "https://second.codemode-os.svc.cluster.local/mcp"},
		{Server: "shared-http-later", URL: "http://second.codemode-os.svc.cluster.local:443/another"},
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
		rule.Endpoints[0].Port != 8080 || rule.Endpoints[0].TLS != openv1.NetworkTLSModeUnspecified ||
		rule.Endpoints[1].Port != 443 || rule.Endpoints[1].TLS != openv1.NetworkTLSModeSkip {
		t.Fatalf("unexpected permitted endpoints: %+v", rule.Endpoints)
	}
}

func TestSandboxPolicyRejectsUnsafeEndpoints(t *testing.T) {
	for _, url := range []string{
		"http://*.svc/mcp", "http://172.30.1.2/mcp", "http://user:pass@backend.svc/mcp", "http://backend.svc:0",
		"http://backend.svc:invalid/mcp", "ftp://backend.svc/mcp",
	} {
		if err := ValidateEndpoints([]codemode.Endpoint{{Server: "backend", URL: url}}); err == nil {
			t.Errorf("accepted unsafe endpoint %q", url)
		}
	}
}

func TestSandboxPolicyWithoutEndpoints(t *testing.T) {
	policy, err := sandboxPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(policy.NetworkPolicies) != 0 {
		t.Fatalf("unexpected network rules without endpoints: %v", policy.NetworkPolicies)
	}
}

type recordingGateway struct {
	pb.UnimplementedOpenShellServer
	creates chan *pb.CreateSandboxRequest
}

func (s *recordingGateway) GetCurrentUser(context.Context, *pb.GetCurrentUserRequest) (*pb.GetCurrentUserResponse, error) {
	return &pb.GetCurrentUserResponse{Subject: "dispatcher"}, nil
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
	dir := t.TempDir()
	writeGatewayConfig(t, dir, "address", listener.Addr().String()+"\n")
	writeGatewayConfig(t, dir, "workspace", " ops \n")
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(gatewayTestTLS(t, dir))))
	t.Cleanup(server.Stop)
	gw := &recordingGateway{creates: make(chan *pb.CreateSandboxRequest, 1)}
	pb.RegisterOpenShellServer(server, gw)
	go func() { _ = server.Serve(listener) }()
	e, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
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
	if workspace := created.GetWorkspaceScope().GetWorkspace(); workspace != "ops" {
		t.Fatalf("workspace = %q, want ops", workspace)
	}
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

func writeGatewayConfig(t *testing.T, dir, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

// gatewayTestTLS sets up both sides of a loopback-only mTLS connection. The
// same self-signed certificate serves as the test trust anchor and both peers.
func gatewayTestTLS(t *testing.T, dir string) *tls.Config {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IsCA:         true, BasicConstraintsValid: true,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, cert, cert, publicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	writeGatewayConfig(t, dir, "ca.crt", string(certPEM))
	writeGatewayConfig(t, dir, "tls.crt", string(certPEM))
	writeGatewayConfig(t, dir, "tls.key", string(keyPEM))
	identity, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(identity.Leaf)
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{identity},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    roots,
	}
}

// TestExecuteDeletesSandbox checks that Execute removes the sandbox it created
// when the execution fails, including after the caller's context is done.
func TestExecuteDeletesSandbox(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := newTestClient(t, func(execCtx context.Context, _ execCall) (*openv1.ExecResult, error) {
		cancel()
		return nil, execCtx.Err()
	})
	e := &Executor{gateway: client, workspace: defaultWorkspace}
	if _, err := e.Execute(ctx, testSpec("return 1;")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute error = %v; want context cancellation", err)
	}
	if len(client.exec.calls) != 1 || client.sandboxes.deleted == "" {
		t.Fatal("expected sandbox execution followed by deletion with a live context")
	}
	sandboxes, err := client.Sandboxes().ListAll(t.Context(), defaultWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(sandboxes) != 0 {
		t.Fatalf("Execute left %d sandboxes behind", len(sandboxes))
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

func TestNewRejectsIncompleteGatewayConfig(t *testing.T) {
	for _, tt := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{name: "missing address", want: "reading gateway address"},
		{
			name: "invalid address", files: map[string]string{"address": "gateway.test"},
			want: "OpenShell gateway address must be host:port",
		},
		{
			name: "blank workspace", files: map[string]string{"address": "gateway.test:443", "workspace": "\n"},
			want: "OpenShell workspace is empty",
		},
		{
			name: "missing certificate", files: map[string]string{"address": "gateway.test:443"},
			want: "configuring OpenShell gateway client",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, value := range tt.files {
				writeGatewayConfig(t, dir, name, value)
			}
			if _, err := New(dir); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("New error = %v, want %q", err, tt.want)
			}
		})
	}
}

// TestOpenShellExecution requires the temporary cluster and its MCP fixtures.
func TestOpenShellExecution(t *testing.T) {
	config, image := os.Getenv("MCPCODEMODE_OPENSHELL_CONFIG"), os.Getenv("MCPCODEMODE_OPENSHELL_IMAGE")
	if config == "" || image == "" {
		t.Skip("requires a live OpenShell gateway and runner image")
	}
	e, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	allowed := codemode.Endpoint{Server: "allowed", URL: "http://allowed.codemode-os.svc.cluster.local:8080/mcp"}
	other := codemode.Endpoint{Server: "other", URL: "http://other.codemode-os.svc.cluster.local:8080/mcp"}
	spec := codemode.RunnerSpec{
		Namespace: "codemode-os", Toolset: "openshell-proof", RunnerImage: image,
		AllowedEndpoints: []codemode.Endpoint{allowed}, Timeout: 45 * time.Second,
	}
	control := spec
	control.AllowedEndpoints = []codemode.Endpoint{allowed, other}
	control.Code = `var allowed = tools.allowed.namespaces_list({});
		var other = tools.other.namespaces_list({});
		return {called: allowed !== null && other !== null};`
	raw, err := e.Execute(ctx, control)
	if err != nil {
		t.Fatal(err)
	}
	var output struct {
		Result struct{ Called bool }
	}
	if err := json.Unmarshal(raw, &output); err != nil || !output.Result.Called {
		t.Fatalf("runner did not reach both MCP fixtures with the control policy: %s (%v)", raw, err)
	}
	t.Log("both MCP fixtures are reachable from the runner when permitted")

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
			if _, err := e.deleteSandbox(cleanup, name); err != nil {
				t.Errorf("deleting sandbox: %v", err)
			}
		}
	})
	if _, err := e.gateway.Sandboxes().WaitReady(ctx, e.workspace, name); err != nil {
		t.Fatal(err)
	}

	// Give this runner the known-reachable fixture so the test exercises the
	// OpenShell policy independently of the runner's endpoint check.
	denyEndpoints, err := codemode.MarshalEndpoints([]codemode.Endpoint{other})
	if err != nil {
		t.Fatal(err)
	}
	result, err := e.run(ctx, name, scriptCommand(
		`try { tools.other.namespaces_list({}); }
		 catch (e) { return e.name; } return 'unexpected success';`),
		map[string]string{codemode.EnvEndpoints: denyEndpoints, codemode.EnvTimeoutSeconds: "8"})
	if err != nil {
		t.Fatalf("probing the denied fixture: %v", err)
	}
	var denied struct{ Result string }
	if err := json.Unmarshal(result.Stdout, &denied); result.ExitCode != 0 || err != nil || denied.Result != "ToolUnavailable" {
		t.Fatalf("probe did not report blocked transport: exit %d, output %s (%v)", result.ExitCode, result.Stdout, err)
	}
	t.Log("OpenShell blocked the reachable fixture when the policy omitted it")
	result, err = e.gateway.Exec().Run(ctx, e.workspace, name,
		[]string{"/usr/bin/curl", "--max-time", "4", "--silent", allowed.URL}, openv1.ExecOptions{NoLoginShell: true})
	if err != nil {
		t.Fatalf("probing allowed endpoint from a different binary: %v", err)
	}
	if result.ExitCode != 6 && result.ExitCode != 7 && result.ExitCode != 28 {
		t.Fatalf("curl exit code = %d, want a DNS or connection failure", result.ExitCode)
	}
	t.Log("curl could not reach the runner's allowed destination")
}
