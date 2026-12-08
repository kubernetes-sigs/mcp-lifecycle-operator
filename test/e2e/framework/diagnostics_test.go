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
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	"k8s.io/client-go/rest"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/env"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/types"
)

func TestNamespaceCleanupAfterDiagnosticLogError(t *testing.T) {
	const childEnv = "MCPLO_TEST_FAILED_DIAGNOSTICS"
	if os.Getenv(childEnv) == "1" {
		runFailedTestWithDiagnostics(t)
		return
	}

	// The child intentionally fails so the real AfterEachTest hook collects
	// diagnostics. Inspect its output without failing the parent test.
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestNamespaceCleanupAfterDiagnosticLogError$")
	cmd.Env = append(os.Environ(), childEnv+"=1")
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("expected the original test failure, got %v\n%s", err, output)
	}
	remaining := string(output)
	for _, want := range []string{
		"original test failure",
		"cannot collect logs for pod operator/controller container broken: log unavailable",
		"healthy container log",
		"=== END DIAGNOSTICS ===",
		"deleted test namespace",
	} {
		_, after, found := strings.Cut(remaining, want)
		if !found {
			t.Fatalf("expected %q in order in output:\n%s", want, output)
		}
		remaining = after
	}
	if strings.Contains(string(output), "namespace cleanup hook returned an error") {
		t.Fatalf("diagnostic log error escaped the cleanup hook:\n%s", output)
	}
}

type namespaceTestEnvironment struct {
	types.Environment
	afterTest types.TestEnvFunc
}

func (e *namespaceTestEnvironment) AfterEachTest(hooks ...types.TestEnvFunc) types.Environment {
	e.afterTest = hooks[0]
	return e
}

func runFailedTestWithDiagnostics(t *testing.T) {
	Register(Explicit, func(context.Context, *envconf.Config) (OperatorRef, error) {
		return OperatorRef{Namespace: "operator", ServiceAccountName: "controller", MetricsServiceName: "metrics"}, nil
	})
	client, err := klient.New(&rest.Config{
		Host:      "https://kubernetes.test",
		Transport: diagnosticAPI{t: t},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := envconf.New().WithClient(client)
	testenv := &namespaceTestEnvironment{Environment: env.NewWithConfig(cfg)}
	WithNamespaceManagement(testenv, "test")

	t.Error("original test failure")
	ctx := context.WithValue(t.Context(), NsKey, "test-namespace")
	if _, err := testenv.afterTest(ctx, cfg, t); err != nil {
		t.Errorf("namespace cleanup hook returned an error: %v", err)
	}
}

type diagnosticAPI struct {
	t *testing.T
}

func (api diagnosticAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	status := http.StatusOK
	body := `{}`
	switch req.URL.Path {
	case "/api":
		body = `{"kind":"APIVersions","apiVersion":"v1","versions":["v1"]}`
	case "/apis":
		body = `{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`
	case "/api/v1":
		body = `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"v1","resources":[
			{"name":"pods","namespaced":true,"kind":"Pod"},
			{"name":"events","namespaced":true,"kind":"Event"},
			{"name":"namespaces","namespaced":false,"kind":"Namespace"}]}`
	case "/api/v1/namespaces/operator/pods":
		body = `{"kind":"PodList","apiVersion":"v1","items":[{
			"metadata":{"name":"controller","namespace":"operator"},
			"spec":{"containers":[{"name":"broken"},{"name":"healthy"}]},
			"status":{"phase":"Running"}}]}`
	case "/api/v1/namespaces/operator/pods/controller/log":
		query := req.URL.Query()
		switch {
		case query.Get("tailLines") != "50":
			return nil, errors.New("expected logs to be limited to 50 lines")
		case query.Get("container") == "broken":
			status = http.StatusBadRequest
			body = `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"log unavailable","code":400}`
		case query.Get("container") == "healthy":
			body = "healthy container log"
		default:
			return nil, errors.New("expected a named container")
		}
	case "/api/v1/namespaces/test-namespace":
		if req.Method != http.MethodDelete {
			return nil, errors.New("expected a namespace deletion")
		}
		api.t.Log("deleted test namespace")
		body = `{"kind":"Status","apiVersion":"v1","status":"Success"}`
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}
