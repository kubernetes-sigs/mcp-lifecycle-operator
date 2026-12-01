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

package upgrade

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

func cleanupTestState(t *testing.T) (State, *fake.Clientset) {
	t.Helper()
	t.Setenv("UPGRADE_TEST_STATE_NAMESPACE", "state-ns")
	t.Setenv("UPGRADE_TEST_STATE_NAME", "state")
	state := validTestState("cleanup-diagnostics")
	state.Namespace, state.NamespaceUID = "owned", "namespace-uid"
	state.Stable.Namespace, state.Mutable.Namespace = state.Namespace, state.Namespace
	namespace := &corev1.Namespace{
		Name: state.Namespace, UID: "namespace-uid",
		Labels:      map[string]string{runIDLabel: runLabel(state.RunID)},
		Annotations: map[string]string{runIDAnnotation: state.RunID},
	}
	client := fake.NewSimpleClientset(namespace)
	if err := SaveState(t.Context(), client, state); err != nil {
		t.Fatal(err)
	}
	return state, client
}

func assertPostStateGone(t *testing.T, state State, client *fake.Clientset) {
	t.Helper()
	if _, err := client.CoreV1().Namespaces().Get(context.Background(), state.Namespace, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("namespace was not cleaned after diagnostics: %v", err)
	}
	if _, err := client.CoreV1().ConfigMaps("state-ns").Get(context.Background(), "state", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("state was not consumed after namespace deletion: %v", err)
	}
}

func TestPostFailureDiagnosticsCanRunDuringCleanup(t *testing.T) {
	state, client := cleanupTestState(t)
	// Supply explicit discovery inputs. Diagnostic Lists need not discover an
	// operator through the fake SDK's unsupported empty field selector.
	t.Setenv("MCPLO_NAMESPACE", "operator")
	t.Setenv("MCPLO_SA_NAME", "manager")
	t.Setenv("MCPLO_METRICS_SERVICE", "metrics")
	cfg := envconf.New().WithClient(klient.NewFromCRClient(crfake.NewClientBuilder().Build()))
	t.Cleanup(func() { assertPostStateGone(t, state, client) })
	registerPostUpgradeCleanup(t, client, state, func() { dumpDiagnostics(t, cfg, state.Namespace) })
	// The actual diagnostics helper must also work within a cleanup callback.
	t.Cleanup(func() { dumpDiagnostics(t, cfg, state.Namespace) })
}

func TestHookCleanupSurvivesFatalDiagnostics(t *testing.T) {
	for _, hook := range []string{"Pre", "Post"} {
		t.Run(hook, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^Test"+hook+"CleanupFatalDiagnosticsHelper$", "-test.v", "-test.count=1", "-test.timeout=30s")
			cmd.Env = append(os.Environ(), "UPGRADE_CLEANUP_HELPER=1")
			output, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("diagnostics failure unexpectedly passed: %s", output)
			}
			if !strings.Contains(string(output), "injected fatal diagnostics") || !strings.Contains(string(output), "owned cleanup completed after diagnostics") {
				t.Fatalf("diagnostics failure prevented owned cleanup: %s", output)
			}
			if strings.Contains(string(output), "panic:") {
				t.Fatalf("cleanup panicked: %s", output)
			}
		})
	}
}

func TestPreCleanupFatalDiagnosticsHelper(t *testing.T) {
	if os.Getenv("UPGRADE_CLEANUP_HELPER") != "1" {
		return
	}
	state, client := cleanupTestState(t)
	t.Cleanup(func() {
		if _, err := client.CoreV1().Namespaces().Get(context.Background(), state.Namespace, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Fatalf("failed pre-upgrade namespace was not cleaned: %v", err)
		}
		if _, err := client.CoreV1().ConfigMaps("state-ns").Get(context.Background(), "state", metav1.GetOptions{}); err != nil {
			t.Fatalf("failed pre-upgrade cleanup consumed saved state: %v", err)
		}
		t.Log("owned cleanup completed after diagnostics")
	})
	cleanupFailedPreUpgrade(t, client, state, func() { t.Fatal("injected fatal diagnostics") })
}

func TestPostCleanupFatalDiagnosticsHelper(t *testing.T) {
	if os.Getenv("UPGRADE_CLEANUP_HELPER") != "1" {
		return
	}
	state, client := cleanupTestState(t)
	t.Cleanup(func() {
		assertPostStateGone(t, state, client)
		t.Log("owned cleanup completed after diagnostics")
	})
	registerPostUpgradeCleanup(t, client, state, func() { t.Fatal("injected fatal diagnostics") })
	t.Error("injected setup failure")
}
