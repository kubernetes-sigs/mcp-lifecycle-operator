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
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	appsv1 "k8s.io/api/apps/v1"
	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
	f "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
)

func TestCodeModeDispatcherAuthorization(t *testing.T) {
	if os.Getenv("CODEMODE_AUTH_E2E") == "" {
		t.Skip("set CODEMODE_AUTH_E2E=1 with an authenticated Code Mode dispatcher deployed")
	}
	feature := features.New("Code Mode dispatcher authorization").
		Assess("enforces toolset permissions on discovery and execution", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			name := os.Getenv(codeModeDispatcherDeploymentEnv)
			if name == "" {
				t.Fatalf("set %s to a Ready toolset's dispatcher Deployment", codeModeDispatcherDeploymentEnv)
			}
			ns := dispatcherNamespace(f.MustDiscoverOperatorOnce(ctx, cfg, t).Namespace)
			var deployment appsv1.Deployment
			if err := cfg.Client().Resources().Get(ctx, name, ns, &deployment); err != nil {
				t.Fatalf("getting fixture dispatcher: %v", err)
			}
			verifyDispatcherAccess(ctx, t, cfg, &deployment)
			return ctx
		}).Feature()
	testenv.Test(t, feature)
}

func verifyDispatcherAccess(ctx context.Context, t *testing.T, cfg *envconf.Config, deployment *appsv1.Deployment) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	httpClient, endpoint := forwardCodeModeDispatcher(ctx, t, cfg, deployment)
	kube := codeModeKubeClient(t, cfg)
	namespace, toolset := codeModeOwner(t, deployment)
	allowed := createCodeModeCaller(ctx, t, kube, namespace, toolset)
	otherToolset := "other-" + allowed
	denied := createCodeModeCaller(ctx, t, kube, namespace, otherToolset)

	for _, trial := range []struct {
		name  string
		token string
		want  int
	}{
		{name: "missing token", want: http.StatusUnauthorized},
		{name: "invalid token", token: "invalid-test-token", want: http.StatusUnauthorized},
		{name: "wrong audience", token: mintCodeModeToken(ctx, t, kube, namespace, allowed, "different-audience"), want: http.StatusUnauthorized},
		{name: "permission on another toolset", token: mintCodeModeToken(ctx, t, kube, namespace, denied, codemode.DispatcherAudience), want: http.StatusForbidden},
	} {
		t.Run(trial.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(
				`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"codemode-auth-test","version":"1"}}}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Content-Type", "application/json")
			if trial.token != "" {
				req.Header.Set("Authorization", "Bearer "+trial.token)
			}
			res, err := httpClient.Do(req)
			if err != nil {
				t.Fatalf("sending MCP request: %v", err)
			}
			defer res.Body.Close()
			if res.StatusCode != trial.want {
				t.Fatalf("status = %d, want %d", res.StatusCode, trial.want)
			}
		})
	}

	authorized := codeModeBearerClient(httpClient, mintCodeModeToken(ctx, t, kube, namespace, allowed, codemode.DispatcherAudience))
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "codemode-auth-test", Version: "1"}, nil)
	session, err := mcpClient.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: endpoint, HTTPClient: authorized, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connecting as authorized caller: %v", err)
	}
	defer func() { _ = session.Close() }()
	catalog, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_toolsets"})
	if err != nil || catalog.IsError {
		t.Fatalf("authorized discovery failed: %v", err)
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "execute_code", Arguments: map[string]any{"toolset": toolset, "code": "return 42;"},
	})
	if err != nil || res.IsError {
		t.Fatalf("authorized execution failed: %v", err)
	}
	out, ok := res.StructuredContent.(map[string]any)
	if !ok || out["error"] != nil || fmt.Sprint(out["result"]) != "42" {
		t.Fatalf("authorized execution result = %v, want 42", res.StructuredContent)
	}
}

func codeModeKubeClient(t *testing.T, cfg *envconf.Config) kubernetes.Interface {
	t.Helper()
	kube, err := kubernetes.NewForConfig(cfg.Client().RESTConfig())
	if err != nil {
		t.Fatalf("creating Kubernetes client: %v", err)
	}
	return kube
}

func codeModeOwner(t *testing.T, deployment *appsv1.Deployment) (string, string) {
	t.Helper()
	ns := deployment.Annotations["mcp.x-k8s.io/toolset-namespace"]
	name := deployment.Annotations["mcp.x-k8s.io/toolset"]
	if ns == "" || name == "" {
		t.Fatal("fixture dispatcher has no owning toolset annotations")
	}
	return ns, name
}

func createCodeModeCaller(ctx context.Context, t *testing.T, kube kubernetes.Interface, ns, toolset string) string {
	t.Helper()
	accounts := kube.CoreV1().ServiceAccounts(ns)
	roles := kube.RbacV1().Roles(ns)
	bindings := kube.RbacV1().RoleBindings(ns)
	sa, err := accounts.Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "codemode-e2e-caller-"},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating caller ServiceAccount: %v", err)
	}
	registerCodeModeCleanup(t, accounts.Delete, sa.Name)
	role, err := roles.Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: sa.Name},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{"mcp.x-k8s.io"}, Resources: []string{"mcptoolsets/execute"},
			Verbs: []string{"create"}, ResourceNames: []string{toolset},
		}},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating caller Role: %v", err)
	}
	registerCodeModeCleanup(t, roles.Delete, role.Name)
	binding, err := bindings.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: sa.Name},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: ns, Name: sa.Name}},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating caller RoleBinding: %v", err)
	}
	registerCodeModeCleanup(t, bindings.Delete, binding.Name)
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
		review, err := kube.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authzv1.SubjectAccessReview{
			Spec: authzv1.SubjectAccessReviewSpec{
				User: "system:serviceaccount:" + ns + ":" + sa.Name,
				ResourceAttributes: &authzv1.ResourceAttributes{
					Group: "mcp.x-k8s.io", Resource: "mcptoolsets", Subresource: "execute", Verb: "create", Namespace: ns, Name: toolset,
				},
			},
		}, metav1.CreateOptions{})
		return err == nil && review.Status.Allowed, err
	}); err != nil {
		t.Fatalf("waiting for caller's RoleBinding: %v", err)
	}
	return sa.Name
}

func registerCodeModeCleanup(t *testing.T, deleteResource func(context.Context, string, metav1.DeleteOptions) error, name string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := deleteResource(ctx, name, metav1.DeleteOptions{}); err != nil {
			t.Errorf("deleting caller fixture %s: %v", name, err)
		}
	})
}

func mintCodeModeToken(ctx context.Context, t *testing.T, kube kubernetes.Interface, ns, account, audience string) string {
	t.Helper()
	token, err := kube.CoreV1().ServiceAccounts(ns).CreateToken(ctx, account, &authnv1.TokenRequest{
		Spec: authnv1.TokenRequestSpec{Audiences: []string{audience}, ExpirationSeconds: new(int64(600))},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal("could not mint caller token")
	}
	return token.Status.Token
}

func authorizedCodeModeClient(ctx context.Context, t *testing.T, cfg *envconf.Config, deployment *appsv1.Deployment) (*http.Client, string) {
	t.Helper()
	httpClient, endpoint := forwardCodeModeDispatcher(ctx, t, cfg, deployment)
	kube := codeModeKubeClient(t, cfg)
	ns, toolset := codeModeOwner(t, deployment)
	name := createCodeModeCaller(ctx, t, kube, ns, toolset)
	return codeModeBearerClient(httpClient, mintCodeModeToken(ctx, t, kube, ns, name, codemode.DispatcherAudience)), endpoint
}

type codeModeBearerTransport struct {
	base  http.RoundTripper
	token string
}

func (b codeModeBearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(req)
}

func codeModeBearerClient(base *http.Client, token string) *http.Client {
	return &http.Client{Transport: codeModeBearerTransport{base: base.Transport, token: token}, CheckRedirect: base.CheckRedirect}
}

func forwardCodeModeDispatcher(ctx context.Context, t *testing.T, cfg *envconf.Config, deployment *appsv1.Deployment) (*http.Client, string) {
	t.Helper()
	caFile := os.Getenv("CODEMODE_DISPATCHER_CA_FILE")
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatalf("set CODEMODE_DISPATCHER_CA_FILE to the PEM CA for dispatcher HTTPS: %v", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("dispatcher CA file contains no certificates")
	}
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		t.Fatalf("reading dispatcher pod selector: %v", err)
	}
	kube := codeModeKubeClient(t, cfg)
	pods, err := kube.CoreV1().Pods(deployment.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		t.Fatalf("listing dispatcher pods: %v", err)
	}
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning {
			return forwardCodeModePod(ctx, t, cfg, deployment, pod.Name, roots)
		}
	}
	t.Fatal("dispatcher has no running Pod")
	return nil, ""
}

func forwardCodeModePod(ctx context.Context, t *testing.T, cfg *envconf.Config, deployment *appsv1.Deployment, pod string, roots *x509.CertPool) (*http.Client, string) {
	t.Helper()
	restConfig := cfg.Client().RESTConfig()
	transport, upgrader, err := spdy.RoundTripperFor(restConfig)
	if err != nil {
		t.Fatalf("creating dispatcher port-forward transport: %v", err)
	}
	path := fmt.Sprintf("%s/api/v1/namespaces/%s/pods/%s/portforward", restConfig.Host, deployment.Namespace, pod)
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, http.MethodPost, mustParseURL(t, path))
	stop, ready := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(stop) })
	forward, err := portforward.New(dialer, []string{fmt.Sprintf("0:%d", dispatcherServicePort)}, stop, ready, nil, nil)
	if err != nil {
		t.Fatalf("creating dispatcher port-forward: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- forward.ForwardPorts() }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("dispatcher port-forward failed: %v", err)
	case <-ctx.Done():
		t.Fatalf("waiting for dispatcher port-forward: %v", ctx.Err())
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for dispatcher port-forward")
	}
	ports, err := forward.GetPorts()
	if err != nil || len(ports) != 1 {
		t.Fatalf("getting dispatcher port-forward: %v", err)
	}
	tlsTransport := &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: roots, ServerName: deployment.Name + "." + deployment.Namespace + ".svc", MinVersion: tls.VersionTLS12,
	}}
	t.Cleanup(tlsTransport.CloseIdleConnections)
	return &http.Client{
		Transport:     tlsTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, fmt.Sprintf("https://127.0.0.1:%d%s", ports[0].Local, dispatcherMCPPath)
}
