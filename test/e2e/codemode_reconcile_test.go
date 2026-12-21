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
	networkingv1 "k8s.io/api/networking/v1"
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
		toolsetName   = "codemode-missing-server"
		missingServer = "no-such-mcpserver"
	)

	feature := features.New("Code mode: toolset with a missing server stays not-ready").
		WithLabel(category.Label, category.Lifecycle).
		WithLabel(speed.Label, speed.Fast).
		WithLabel(scenario.Label, scenario.Deploy).
		Setup(func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			ts := &mcpv1alpha1.MCPToolset{
				Name:      toolsetName,
				Namespace: ctx.Value(f.NsKey).(string),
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
			ts := &mcpv1alpha1.MCPToolset{Name: toolsetName, Namespace: ctx.Value(f.NsKey).(string)}

			waitForToolsetCondition(ctx, t, cfg, ts, conditionServersResolved, metav1.ConditionFalse, 2*time.Minute)

			if err := r.Get(ctx, ts.Name, ts.Namespace, ts); err != nil {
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
			ts := &mcpv1alpha1.MCPToolset{Name: toolsetName, Namespace: ctx.Value(f.NsKey).(string)}
			if deployments := dispatcherDeployments(ctx, t, cfg, ts); len(deployments) > 0 {
				t.Fatalf("dispatcher Deployment %s/%s exists but the toolset is not ready",
					deployments[0].Namespace, deployments[0].Name)
			}
			return ctx
		}).
		Teardown(func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			ts := &mcpv1alpha1.MCPToolset{Name: toolsetName, Namespace: ctx.Value(f.NsKey).(string)}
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
// (default "openshell-gateway") and with the dispatcher ServiceAccount and TLS
// Secret flags, and the dispatcher image reachable in-cluster.
// The test creates and deletes its own Secret in the dispatcher namespace.
// It skips when the Secret already exists, as in the scale-to-zero setup.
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
			namespace := dispatcherNamespace(f.MustDiscoverOperatorOnce(ctx, cfg, t).Namespace)
			name := openShellConfigSecretName()
			err := cfg.Client().Resources().Get(ctx, name, namespace, &corev1.Secret{})
			if err == nil {
				t.Skipf("gateway Secret %s/%s already exists", namespace, name)
			}
			if !apierrors.IsNotFound(err) {
				t.Fatalf("checking for existing gateway Secret %s/%s: %v", namespace, name, err)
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

			namespace := dispatcherNamespace(f.MustDiscoverOperatorOnce(ctx, cfg, t).Namespace)
			gatewayConfig := openShellConfigSecret(t, namespace)
			if err := r.Create(ctx, gatewayConfig); apierrors.IsAlreadyExists(err) {
				t.Skipf("gateway Secret %s/%s already exists", namespace, gatewayConfig.Name)
			} else if err != nil {
				t.Fatalf("creating the OpenShell gateway Secret: %v", err)
			}
			gatewayRemoved := false
			removeGateway := true
			restoreGateway := func(ctx context.Context) error {
				if !gatewayRemoved {
					return nil
				}
				restored := &corev1.Secret{Name: gatewayConfig.Name, Namespace: gatewayConfig.Namespace, Data: gatewayConfig.Data}
				if err := r.Create(ctx, restored); err != nil {
					return err
				}
				gatewayConfig = restored
				gatewayRemoved = false
				return nil
			}
			t.Cleanup(func() {
				if gatewayRemoved || !removeGateway {
					return
				}
				cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				if err := r.Delete(cleanupCtx, gatewayConfig, matchCodeModeFixtureUID(gatewayConfig)); err != nil &&
					!apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
					t.Errorf("cleaning up the OpenShell gateway Secret: %v", err)
				}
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
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
				defer cancel()
				if err := restoreGateway(cleanupCtx); err != nil {
					t.Errorf("restoring the gateway Secret for toolset cleanup: %v", err)
				}
				if err := r.Delete(cleanupCtx, ts); err != nil && !apierrors.IsNotFound(err) {
					removeGateway = false
					t.Errorf("cleaning up the MCPToolset: %v", err)
					return
				}
				if err := wait.For(conditions.New(r).ResourceDeleted(ts), wait.WithContext(cleanupCtx)); err != nil {
					removeGateway = false
					t.Errorf("waiting for MCPToolset cleanup before deleting its gateway Secret: %v", err)
				}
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
			if len(deployments) != 1 || deployments[0].Namespace != namespace {
				t.Fatalf("want one dispatcher Deployment in %s, got %d", namespace, len(deployments))
			}
			dep := &deployments[0]
			svc := &corev1.Service{}
			if err := r.Get(ctx, dep.Name, dep.Namespace, svc); err != nil {
				t.Fatalf("dispatcher Service not created: %v", err)
			}
			if !strings.Contains(ts.Status.ExecuteEndpoint, dep.Name+"."+namespace+".svc") {
				t.Fatalf("executeEndpoint %q does not name the dispatcher Service %s/%s",
					ts.Status.ExecuteEndpoint, dep.Namespace, dep.Name)
			}
			netpol := &networkingv1.NetworkPolicy{}
			if err := r.Get(ctx, dep.Name, dep.Namespace, netpol); err != nil {
				t.Fatalf("dispatcher NetworkPolicy not created: %v", err)
			}
			if len(netpol.Spec.PolicyTypes) != 1 || netpol.Spec.PolicyTypes[0] != networkingv1.PolicyTypeIngress {
				t.Fatalf("dispatcher NetworkPolicy policyTypes = %v, want Ingress only", netpol.Spec.PolicyTypes)
			}
			t.Logf("dispatcher Deployment, Service, and NetworkPolicy %s/%s exist", dep.Namespace, dep.Name)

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

			if err := r.Delete(ctx, gatewayConfig, matchCodeModeFixtureUID(gatewayConfig)); err != nil {
				t.Fatalf("deleting the OpenShell gateway Secret: %v", err)
			}
			gatewayRemoved = true
			assertStopped()

			if err := r.Delete(ctx, ts); err != nil {
				t.Fatalf("deleting the MCPToolset: %v", err)
			}
			if err := r.Get(ctx, ts.Name, ts.Namespace, ts); err != nil || ts.DeletionTimestamp.IsZero() {
				t.Fatalf("MCPToolset should remain terminating while its gateway Secret is absent: %v", err)
			}
			if err := restoreGateway(ctx); err != nil {
				t.Fatalf("restoring the OpenShell gateway Secret for finalization: %v", err)
			}
			if err := wait.For(conditions.New(r).ResourceDeleted(ts), wait.WithContext(ctx), wait.WithTimeout(3*time.Minute)); err != nil {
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

func openShellConfigSecretName() string {
	if name := os.Getenv(codeModeOpenShellConfigSecretEnv); name != "" {
		return name
	}
	return "openshell-gateway"
}

// matchCodeModeFixtureUID ensures deletion only removes the Secret created by the test.
func matchCodeModeFixtureUID(secret *corev1.Secret) resources.DeleteOption {
	return func(opts *metav1.DeleteOptions) {
		opts.Preconditions = &metav1.Preconditions{UID: &secret.UID}
	}
}

// openShellConfigSecret builds the operator-level OpenShell gateway Secret
// from the files in CODEMODE_OPENSHELL_CONFIG_DIR.
func openShellConfigSecret(t *testing.T, namespace string) *corev1.Secret {
	t.Helper()
	dir := os.Getenv(codeModeOpenShellConfigDirEnv)
	secret := &corev1.Secret{
		Name:      openShellConfigSecretName(),
		Namespace: namespace,
		Data:      map[string][]byte{},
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
