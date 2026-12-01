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
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"testing"
	"time"

	framework "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/framework/disruptive"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/env"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

const ModeLabel = framework.UpgradeModeLabel

const (
	ModeUpgrade     = "upgrade"
	ModePreUpgrade  = "pre-upgrade"
	ModePostUpgrade = "post-upgrade"
)

var installers disruptive.Registry

// RegisterInstaller registers vendor or platform mechanics for the reusable scenario.
func RegisterInstaller(tier disruptive.Tier, installer disruptive.Installer) error {
	return installers.Register(tier, installer)
}

func selectedMode() (string, error) {
	profile := ""
	if f := flag.Lookup("profile"); f != nil {
		profile = f.Value.String()
	}
	return classifyMode(profile, framework.ResolveProfile())
}

func classifyMode(profile string, labels map[string][]string) (string, error) {
	reserved := map[string]bool{ModeUpgrade: true, ModePreUpgrade: true, ModePostUpgrade: true}
	values := labels[ModeLabel]
	if reserved[profile] && (len(values) != 1 || values[0] != profile) {
		return "", fmt.Errorf("profile %q must select exactly %s=%s", profile, ModeLabel, profile)
	}
	if len(values) == 0 {
		return "", nil
	}
	if len(values) != 1 || !reserved[values[0]] {
		return "", fmt.Errorf("profile %q has invalid %s labels %v", profile, ModeLabel, values)
	}
	return values[0], nil
}

// RunSelected is the common entry for all live modes. A mode profile selects
// its labeled outer Feature; inner work uses an independent, unfiltered config.
func RunSelected(t *testing.T, cfg *envconf.Config, mode string) {
	t.Helper()
	selected, err := selectedMode()
	if err != nil {
		t.Fatal(err)
	}
	if selected != mode {
		t.Skipf("upgrade scenario requires profile labels %s=%s", ModeLabel, mode)
	}
	if err := validateLiveInvocation(mode, cfg); err != nil {
		t.Fatal(err)
	}
	completed := false
	feature := features.New("upgrade mode "+mode).
		WithLabel(ModeLabel, mode).
		Assess("complete selected upgrade mode", func(ctx context.Context, t *testing.T, _ *envconf.Config) context.Context {
			scoped, err := newScenarioConfig(cfg)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case ModeUpgrade:
				runFullUpgrade(t, scoped)
			case ModePreUpgrade:
				runPreUpgrade(t, scoped)
			case ModePostUpgrade:
				runPostUpgrade(t, scoped)
			}
			completed = !t.Failed()
			return ctx
		}).Feature()
	env.NewWithConfig(cfg).Test(t, feature)
	if !completed {
		t.Fatal("selected upgrade mode did not execute; check profile labels and feature filters")
	}
}

func runFullUpgrade(t *testing.T, cfg *envconf.Config) {
	cluster := os.Getenv("KIND_CLUSTER")
	if cluster == "" {
		cluster = "mcp-lifecycle-operator-upgrade"
	}
	selected, err := installers.Resolve()
	if err != nil {
		selected = newUpstreamInstaller(cluster)
	}
	if upstream, ok := selected.(*upstreamInstaller); ok {
		if err := pinFreshKindClient(t.Context(), cfg, upstream.cluster); err != nil {
			t.Fatal(err)
		}
	}
	prewarmImages(t, cfg)
	state := State{FormatVersion: StateFormatVersion, RunID: randomRunID()}
	operations := disruptive.Suite{
		Installations: disruptive.Installations{
			Base:    []disruptive.Operation{selected.Base()},
			Disrupt: []disruptive.Operation{BaselineFeature(&state), selected.Disrupt()},
		},
		Tests: disruptive.Tests{
			PreDisrupt:  []disruptive.Operation{func(ns string) features.Feature { return PrepareFeature(ns, &state) }},
			PostDisrupt: []disruptive.Operation{func(string) features.Feature { return PostUpgradeFeature(&state) }},
			Continual:   []disruptive.ContinualCheck{StableAvailabilityCheck(&state)},
		},
	}
	operations.Run(t, env.NewWithConfig(cfg))
}

func runPreUpgrade(t *testing.T, cfg *envconf.Config) {
	runID := os.Getenv("UPGRADE_TEST_RUN_ID")
	if runID == "" {
		t.Fatal("UPGRADE_TEST_RUN_ID is required for pre-upgrade mode")
	}
	client, err := kubernetes.NewForConfig(cfg.Client().RESTConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureStateAvailable(t.Context(), client); err != nil {
		t.Fatal(err)
	}
	prewarmImages(t, cfg)
	namespace, err := createOwnedNamespace(t.Context(), client, runID)
	if err != nil {
		t.Fatal(err)
	}
	state := State{FormatVersion: StateFormatVersion, RunID: runID, Namespace: namespace.Name, NamespaceUID: string(namespace.UID)}
	cleanupFailedPre := func() {
		cleanupFailedPreUpgrade(t, client, state, func() { dumpDiagnostics(t, cfg, state.Namespace) })
	}
	if !runFeature(t, "prepare fixtures", cfg, PrepareFeature(namespace.Name, &state)) {
		cleanupFailedPre()
		return
	}
	if !runFeature(t, "baseline transition", cfg, BaselineFeature(&state)(namespace.Name)) {
		cleanupFailedPre()
		return
	}
	if err := validateState(state); err != nil {
		t.Errorf("prepared upgrade baseline is incomplete: %v", err)
		cleanupFailedPre()
		return
	}
	if err := SaveState(t.Context(), client, state); err != nil {
		t.Errorf("save prepared upgrade baseline: %v", err)
		cleanupFailedPre()
		return
	}
	t.Logf("retained upgrade fixtures in namespace %s for run %s", state.Namespace, state.RunID)
}

func cleanupFailedPreUpgrade(t *testing.T, client kubernetes.Interface, state State, diagnostics func()) {
	t.Helper()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := deleteOwnedNamespace(ctx, client, state); err != nil {
			t.Errorf("clean up failed pre-upgrade namespace: %v", err)
		}
	}()
	diagnostics()
}

func runPostUpgrade(t *testing.T, cfg *envconf.Config) {
	runID := os.Getenv("UPGRADE_TEST_RUN_ID")
	if runID == "" {
		t.Fatal("UPGRADE_TEST_RUN_ID is required for post-upgrade mode")
	}
	client, err := kubernetes.NewForConfig(cfg.Client().RESTConfig())
	if err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(t.Context(), client, runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyOwnedNamespace(t.Context(), client, state); err != nil {
		t.Fatal(err)
	}
	registerPostUpgradeCleanup(t, client, state, func() { dumpDiagnostics(t, cfg, state.Namespace) })
	prewarmImages(t, cfg)
	_ = runFeature(t, "post-upgrade checks", cfg, PostUpgradeFeature(&state))
}

func registerPostUpgradeCleanup(t *testing.T, client kubernetes.Interface, state State, diagnostics func()) {
	t.Cleanup(func() {
		if err := postUpgradeCleanup(client, state); err != nil {
			t.Errorf("clean up retained upgrade state: %v", err)
		}
	})
	// Separate callbacks keep owned cleanup active even if diagnostics fail.
	t.Cleanup(func() {
		if t.Failed() {
			diagnostics()
		}
	})
}

func postUpgradeCleanup(client kubernetes.Interface, state State) error {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := deleteOwnedNamespace(cleanupCtx, client, state); err != nil {
		return fmt.Errorf("delete retained namespace: %w", err)
	}
	if err := deleteOwnedState(cleanupCtx, client, state); err != nil {
		return fmt.Errorf("delete consumed state: %w", err)
	}
	return nil
}

func verifyOwnedNamespace(ctx context.Context, client kubernetes.Interface, state State) error {
	ns, err := client.CoreV1().Namespaces().Get(ctx, state.Namespace, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("verify retained upgrade namespace: %w", err)
	}
	if string(ns.UID) != state.NamespaceUID || ns.Annotations[runIDAnnotation] != state.RunID || ns.Labels[runIDLabel] != runLabel(state.RunID) {
		return fmt.Errorf("retained upgrade namespace %q does not match saved ownership and UID", state.Namespace)
	}
	return nil
}

func dumpDiagnostics(t *testing.T, cfg *envconf.Config, namespace string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	framework.DumpDiagnostics(ctx, t, cfg, namespace)
}

func prewarmImages(t *testing.T, cfg *envconf.Config) {
	t.Helper()
	if _, err := framework.PrewarmImages(framework.DefaultMCPServerImage, framework.UpgradeProbeImage)(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
}

func runFeature(parent *testing.T, name string, cfg *envconf.Config, feature features.Feature) bool {
	parent.Helper()
	return parent.Run(name, func(t *testing.T) {
		env.NewWithConfig(cfg).Test(t, feature)
	})
}

func newScenarioConfig(cfg *envconf.Config) (*envconf.Config, error) {
	client, err := klient.New(cfg.Client().RESTConfig())
	if err != nil {
		return nil, fmt.Errorf("create independent scenario client: %w", err)
	}
	return envconf.New().WithClient(client).WithKubeconfigFile(cfg.KubeconfigFile()), nil
}

func randomRunID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
