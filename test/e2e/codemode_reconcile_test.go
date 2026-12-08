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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	f "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework/labels/category"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework/labels/scenario"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework/labels/speed"
)

const (
	// codeModeOpenShellConfigDirEnv names a local directory that holds the
	// OpenShell gateway settings (address, ca.crt, tls.crt, tls.key, and an
	// optional workspace). The opt-in reconcile scenario copies them into the
	// operator-level OpenShell gateway Secret.
	codeModeOpenShellConfigDirEnv = "CODEMODE_OPENSHELL_CONFIG_DIR"
	// codeModeOpenShellConfigSecretEnv names the Secret that the operator was
	// started with in --openshell-config-secret. Defaults to
	// "openshell-gateway".
	codeModeOpenShellConfigSecretEnv = "CODEMODE_OPENSHELL_CONFIG_SECRET"
	// codeModeNamespace is the namespace the dispatchers run in. The e2e
	// operator runs without --code-mode-namespace, so it is the operator
	// namespace.
	codeModeNamespace = f.DefaultNamespace

	// conditionReady / conditionServersResolved are the MCPToolset status
	// condition types published by the controller.
	conditionReady           = "Ready"
	conditionServersResolved = "ServersResolved"
)

// dispatcherDeployments lists the dispatcher Deployments of a toolset in any
// namespace.
func dispatcherDeployments(ctx context.Context, t *testing.T, cfg *envconf.Config, ts *mcpv1alpha1.MCPToolset) []appsv1.Deployment {
	t.Helper()
	var deployments appsv1.DeploymentList
	selector := "app.kubernetes.io/component=code-mode-dispatcher,mcp.x-k8s.io/toolset=" + ts.Name +
		",mcp.x-k8s.io/toolset-namespace=" + ts.Namespace
	if err := cfg.Client().Resources().List(ctx, &deployments, resources.WithLabelSelector(selector)); err != nil {
		t.Fatalf("listing dispatcher Deployments: %v", err)
	}
	return deployments.Items
}

// toolsetHasCondition reports whether the toolset carries condType at status.
func toolsetHasCondition(ts *mcpv1alpha1.MCPToolset, condType string, status metav1.ConditionStatus) bool {
	for _, c := range ts.Status.Conditions {
		if c.Type == condType && c.Status == status {
			return true
		}
	}
	return false
}

// waitForToolsetCondition blocks until the toolset reports condType at status.
func waitForToolsetCondition(ctx context.Context, t *testing.T, cfg *envconf.Config,
	ts *mcpv1alpha1.MCPToolset, condType string, status metav1.ConditionStatus, timeout time.Duration) {
	t.Helper()
	r := cfg.Client().Resources()
	err := wait.For(
		conditions.New(r).ResourceMatch(ts, func(obj k8s.Object) bool {
			return toolsetHasCondition(obj.(*mcpv1alpha1.MCPToolset), condType, status)
		}),
		wait.WithContext(ctx),
		wait.WithTimeout(timeout),
		wait.WithInterval(2*time.Second),
	)
	if err != nil {
		t.Fatalf("MCPToolset %s/%s: timed out waiting for %s=%s: %v",
			ts.Namespace, ts.Name, condType, status, err)
	}
}

// TestCodeModeToolsetMissingServerNotReady validates the controller's not-ready
// path on a live cluster: a toolset referencing a server that does not exist must
// report ServersResolved=False (naming the missing server) and Ready=False, and
// must NOT deploy a dispatcher against an unready toolset. This reaches the server
// resolver and returns before the dispatcher is deployed, so it needs only the
// operator and the MCPToolset CRD; it does not require OpenShell or built images.
func TestCodeModeToolsetMissingServerNotReady(t *testing.T) {
	t.Parallel()
	const (
		ns            = "default"
		toolsetName   = "codemode-missing-server"
		missingServer = "no-such-mcpserver"
	)

	feature := features.New("Code mode: toolset with a missing server stays not-ready").
		WithLabel(category.Label, category.Lifecycle).
		WithLabel(speed.Label, speed.Fast).
		WithLabel(scenario.Label, scenario.Deploy).
		Setup(func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			ts := &mcpv1alpha1.MCPToolset{
				ObjectMeta: metav1.ObjectMeta{Name: toolsetName, Namespace: ns},
				Spec: mcpv1alpha1.MCPToolsetSpec{
					Servers: []string{missingServer},
				},
			}
			if err := cfg.Client().Resources().Create(ctx, ts); err != nil {
				t.Fatalf("creating MCPToolset: %v", err)
			}
			return ctx
		}).
		Assess("reports ServersResolved=False naming the missing server and Ready=False", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			r := cfg.Client().Resources()
			ts := &mcpv1alpha1.MCPToolset{ObjectMeta: metav1.ObjectMeta{Name: toolsetName, Namespace: ns}}

			waitForToolsetCondition(ctx, t, cfg, ts, conditionServersResolved, metav1.ConditionFalse, 2*time.Minute)

			if err := r.Get(ctx, toolsetName, ns, ts); err != nil {
				t.Fatalf("get MCPToolset: %v", err)
			}
			if !toolsetHasCondition(ts, conditionReady, metav1.ConditionFalse) {
				t.Fatalf("toolset conditions = %+v; want Ready=False", ts.Status.Conditions)
			}
			var resolved *metav1.Condition
			for i := range ts.Status.Conditions {
				if ts.Status.Conditions[i].Type == conditionServersResolved {
					resolved = &ts.Status.Conditions[i]
				}
			}
			if resolved == nil || !strings.Contains(resolved.Message, missingServer) {
				t.Fatalf("ServersResolved message = %q; want it to name %q", func() string {
					if resolved == nil {
						return "<absent>"
					}
					return resolved.Message
				}(), missingServer)
			}
			t.Logf("toolset not ready as expected: %s", resolved.Message)
			return ctx
		}).
		Assess("no dispatcher is deployed against an unready toolset", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			ts := &mcpv1alpha1.MCPToolset{ObjectMeta: metav1.ObjectMeta{Name: toolsetName, Namespace: ns}}
			if deployments := dispatcherDeployments(ctx, t, cfg, ts); len(deployments) > 0 {
				t.Fatalf("dispatcher Deployment %s/%s exists but the toolset is not ready",
					deployments[0].Namespace, deployments[0].Name)
			}
			return ctx
		}).
		Teardown(func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			ts := &mcpv1alpha1.MCPToolset{ObjectMeta: metav1.ObjectMeta{Name: toolsetName, Namespace: ns}}
			if err := cfg.Client().Resources().Delete(ctx, ts); err != nil && !apierrors.IsNotFound(err) {
				t.Logf("deleting MCPToolset: %v", err)
			}
			return ctx
		}).
		Feature()

	testenv.Test(t, feature)
}

// TestCodeModeToolsetBecomesReady validates the full reconcile output on a live
// cluster: a toolset referencing a Ready MCPServer reaches Ready=True, publishes
// status.executeEndpoint, and has its dispatcher Deployment and Service created.
// Unlike the envtest integration test, this runs a real dispatcher that must
// authenticate to an OpenShell gateway, so it is opt-in: it requires a
// reachable gateway, its settings in CODEMODE_OPENSHELL_CONFIG_DIR, an operator
// started with --openshell-config-secret set to CODEMODE_OPENSHELL_CONFIG_SECRET
// (default "openshell-gateway"), and the dispatcher image reachable in-cluster.
// The test creates that Secret in the operator namespace and deletes it again.
func TestCodeModeToolsetBecomesReady(t *testing.T) {
	t.Parallel()
	feature := features.New("Code mode: toolset publishes and withdraws the execute endpoint").
		WithLabel(category.Label, category.Lifecycle).
		WithLabel(speed.Label, speed.Slow).
		WithLabel(scenario.Label, scenario.Deploy).
		Setup(func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			if os.Getenv(codeModeE2EEnv) == "" {
				t.Skipf("set %s=1 to run the toolset-reconcile scenario; it requires an OpenShell gateway "+
					"and the dispatcher image reachable in-cluster", codeModeE2EEnv)
			}
			if os.Getenv(codeModeOpenShellConfigDirEnv) == "" {
				t.Fatalf("%s must name a directory with the OpenShell gateway settings", codeModeOpenShellConfigDirEnv)
			}
			// Reuse the MCPServer fixture so the toolset references a real, Ready
			// server in the same namespace.
			return f.SetupMCPServer(ctx, t, cfg, "codemode-backend", false)
		}).
		Assess("toolset reaches Ready and publishes the execute endpoint", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			server := f.ServerFromContext(ctx)
			r := cfg.Client().Resources()
			f.WaitForMCPServerReconciledAndReady(ctx, t, r, server)

			gatewayConfig := openShellConfigSecret(t)
			if err := r.Create(ctx, gatewayConfig); err != nil {
				t.Fatalf("creating the OpenShell gateway Secret: %v", err)
			}
			t.Cleanup(func() {
				_ = r.Delete(context.Background(), gatewayConfig)
			})

			ts := &mcpv1alpha1.MCPToolset{
				ObjectMeta: metav1.ObjectMeta{Name: "codemode-ready", Namespace: server.Namespace},
				Spec: mcpv1alpha1.MCPToolsetSpec{
					Servers: []string{server.Name},
				},
			}
			if err := r.Create(ctx, ts); err != nil {
				t.Fatalf("creating MCPToolset: %v", err)
			}
			t.Cleanup(func() {
				_ = r.Delete(context.Background(), ts)
			})

			waitForToolsetCondition(ctx, t, cfg, ts, conditionReady, metav1.ConditionTrue, 3*time.Minute)

			if err := r.Get(ctx, ts.Name, ts.Namespace, ts); err != nil {
				t.Fatalf("get MCPToolset: %v", err)
			}
			if ts.Status.ExecuteEndpoint == "" {
				t.Fatalf("Ready=True but status.executeEndpoint is empty")
			}
			t.Logf("toolset Ready; executeEndpoint=%s", ts.Status.ExecuteEndpoint)

			deployments := dispatcherDeployments(ctx, t, cfg, ts)
			if len(deployments) != 1 || deployments[0].Namespace != codeModeNamespace {
				t.Fatalf("want one dispatcher Deployment in %s, got %d", codeModeNamespace, len(deployments))
			}
			dep := &deployments[0]
			svc := &corev1.Service{}
			if err := r.Get(ctx, dep.Name, dep.Namespace, svc); err != nil {
				t.Fatalf("dispatcher Service not created: %v", err)
			}
			if !strings.Contains(ts.Status.ExecuteEndpoint, dep.Name+"."+codeModeNamespace+".svc") {
				t.Fatalf("executeEndpoint %q does not name the dispatcher Service %s/%s",
					ts.Status.ExecuteEndpoint, dep.Namespace, dep.Name)
			}
			t.Logf("dispatcher Deployment and Service %s/%s exist", dep.Namespace, dep.Name)

			assertStopped := func() {
				t.Helper()
				for _, obj := range []k8s.Object{svc, dep} {
					if err := wait.For(conditions.New(r).ResourceDeleted(obj), wait.WithContext(ctx), wait.WithTimeout(2*time.Minute)); err != nil {
						t.Fatalf("waiting for dispatcher %T deletion: %v", obj, err)
					}
				}
				waitForToolsetCondition(ctx, t, cfg, ts, conditionReady, metav1.ConditionFalse, 2*time.Minute)
				if err := r.Get(ctx, ts.Name, ts.Namespace, ts); err != nil {
					t.Fatalf("get MCPToolset: %v", err)
				}
				if ts.Status.ExecuteEndpoint != "" || ts.Status.ObservedGeneration != ts.Generation {
					t.Fatalf("expected current status with execute endpoint withdrawn, got %+v", ts.Status)
				}
			}

			ts.Spec.Servers = []string{"missing-replacement"}
			if err := r.Update(ctx, ts); err != nil {
				t.Fatalf("replacing the backend with an unresolved server: %v", err)
			}
			assertStopped()

			ts.Spec.Servers = []string{server.Name}
			if err := r.Update(ctx, ts); err != nil {
				t.Fatalf("restoring the original backend: %v", err)
			}
			waitForToolsetCondition(ctx, t, cfg, ts, conditionReady, metav1.ConditionTrue, 3*time.Minute)
			if err := r.Get(ctx, ts.Name, ts.Namespace, ts); err != nil {
				t.Fatalf("get restored MCPToolset: %v", err)
			}

			if err := r.Delete(ctx, gatewayConfig); err != nil {
				t.Fatalf("deleting the OpenShell gateway Secret: %v", err)
			}
			assertStopped()

			if err := r.Delete(ctx, ts); err != nil {
				t.Fatalf("deleting the MCPToolset: %v", err)
			}
			if err := wait.For(conditions.New(r).ResourceDeleted(ts), wait.WithContext(ctx), wait.WithTimeout(2*time.Minute)); err != nil {
				t.Fatalf("waiting for the finalizer to release the MCPToolset: %v", err)
			}
			sa := &corev1.ServiceAccount{}
			if err := r.Get(ctx, dep.Name, dep.Namespace, sa); !apierrors.IsNotFound(err) {
				t.Fatalf("dispatcher ServiceAccount %s/%s survived the MCPToolset: %v", dep.Namespace, dep.Name, err)
			}
			return ctx
		}).
		Teardown(func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			return f.TeardownMCPServer(ctx, t, cfg)
		}).
		Feature()

	testenv.Test(t, feature)
}

// openShellConfigSecret builds the operator-level OpenShell gateway Secret
// from the files in CODEMODE_OPENSHELL_CONFIG_DIR.
func openShellConfigSecret(t *testing.T) *corev1.Secret {
	t.Helper()
	name := os.Getenv(codeModeOpenShellConfigSecretEnv)
	if name == "" {
		name = "openshell-gateway"
	}
	dir := os.Getenv(codeModeOpenShellConfigDirEnv)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: codeModeNamespace},
		Data:       map[string][]byte{},
	}
	for _, key := range []string{"address", "ca.crt", "tls.crt", "tls.key", "workspace"} {
		value, err := os.ReadFile(filepath.Join(dir, key))
		if err != nil {
			if key == "workspace" && os.IsNotExist(err) {
				continue
			}
			t.Fatalf("reading %s from %s: %v", key, codeModeOpenShellConfigDirEnv, err)
		}
		secret.Data[key] = value
	}
	return secret
}
