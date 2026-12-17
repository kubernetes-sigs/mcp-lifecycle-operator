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
	runModeFeature(t, cfg, mode, func(ctx context.Context, t *testing.T, _ *envconf.Config) context.Context {
		scoped, err := newScenarioConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		switch mode {
		case ModeUpgrade:
			runFullUpgrade(t, scoped)
		case ModePreUpgrade:
			framework.RunScenarioWithPrewarm(t, framework.DefaultPrewarmPolicy,
				framework.PrewarmImages(t.Context(), scoped, framework.DefaultMCPServerImage, framework.UpgradeProbeImage),
				func() { runPreUpgrade(t, scoped) })
		case ModePostUpgrade:
			framework.RunScenarioWithPrewarm(t, framework.DefaultPrewarmPolicy,
				framework.PrewarmImages(t.Context(), scoped, framework.DefaultMCPServerImage, framework.UpgradeProbeImage),
				func() { runPostUpgrade(t, scoped) })
		}
		completed = !t.Failed()
		return ctx
	})
	if !completed {
		t.Fatal("selected upgrade mode did not execute; check profile labels and feature filters")
	}
}

func runModeFeature(t *testing.T, cfg *envconf.Config, mode string, assess func(context.Context, *testing.T, *envconf.Config) context.Context) {
	outerConfig := *cfg
	outerConfig.WithLabels(map[string][]string{ModeLabel: {mode}})
	feature := features.New("upgrade mode "+mode).
		WithLabel(ModeLabel, mode).
		Assess("complete selected upgrade mode", assess).
		Feature()
	env.NewWithConfig(&outerConfig).WithContext(t.Context()).Test(t, feature)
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
	var prewarmErr error
	if upstream, ok := selected.(*upstreamInstaller); ok {
		var err error
		prewarmErr, err = prewarmAfterPin(t.Context(), cfg, upstream.cluster, pinFreshKindClient, framework.PrewarmImages)
		if err != nil {
			t.Fatal(err)
		}
	} else {
		prewarmErr = framework.PrewarmImages(t.Context(), cfg, framework.DefaultMCPServerImage, framework.UpgradeProbeImage)
	}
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
	framework.RunScenarioWithPrewarm(t, framework.DefaultPrewarmPolicy, prewarmErr, func() {
		operations.Run(t, env.NewWithConfig(cfg))
	})
}

func prewarmAfterPin(ctx context.Context, cfg *envconf.Config, cluster string, pin func(context.Context, *envconf.Config, string) error, prewarm func(context.Context, *envconf.Config, ...string) error) (prewarmErr, pinErr error) {
	if pinErr = pin(ctx, cfg, cluster); pinErr != nil {
		return nil, pinErr
	}
	return prewarm(ctx, cfg, framework.DefaultMCPServerImage, framework.UpgradeProbeImage), nil
}

func runPreUpgrade(t *testing.T, cfg *envconf.Config) {
	testDeadline, hasDeadline := t.Deadline()
	ctx, cancel := hookWorkContext(t.Context(), testDeadline, hasDeadline)
	defer cancel()
	runID, err := resolveRunID()
	if err != nil {
		t.Fatal(err)
	}
	client, err := kubernetes.NewForConfig(cfg.Client().RESTConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := cleanupOwnedLeftoverNamespace(ctx, client, runID); err != nil {
		t.Fatal(err)
	}
	namespace, err := createOwnedNamespace(ctx, client, runID)
	if err != nil {
		t.Fatal(err)
	}
	state := State{FormatVersion: StateFormatVersion, RunID: runID, Namespace: namespace.Name, NamespaceUID: string(namespace.UID)}
	retain := registerPreUpgradeCleanup(t, client, state, func() { dumpDiagnostics(t, cfg, state.Namespace) })
	state.OperatorImage, err = ObserveOperatorImage(ctx, cfg)
	if err != nil {
		t.Fatal(fmt.Errorf("observe pre-upgrade operator image: %w", err))
	}
	if !runFeature(t, "prepare fixtures", cfg, PrepareFeature(namespace.Name, &state)) {
		return
	}
	if !runFeature(t, "baseline transition", cfg, BaselineFeature(&state)(namespace.Name)) {
		return
	}
	if err := validateState(state); err != nil {
		t.Errorf("prepared upgrade baseline is incomplete: %v", err)
		return
	}
	if err := SaveState(ctx, client, state); err != nil {
		t.Errorf("save prepared upgrade baseline: %v", err)
		return
	}
	retain()
	t.Logf("retained upgrade fixtures in namespace %s for run %s", state.Namespace, state.RunID)
}

func registerPreUpgradeCleanup(t *testing.T, client kubernetes.Interface, state State, diagnostics func()) func() {
	t.Helper()
	retained := false
	t.Cleanup(func() {
		if retained {
			return
		}
		ctx, cancel := hookCleanupContext(t)
		defer cancel()
		if err := deleteOwnedNamespace(ctx, client, state); err != nil {
			t.Errorf("clean up failed pre-upgrade namespace: %v", err)
		}
	})
	t.Cleanup(func() {
		if !retained && t.Failed() {
			diagnostics()
		}
	})
	return func() { retained = true }
}

func runPostUpgrade(t *testing.T, cfg *envconf.Config) {
	testDeadline, hasDeadline := t.Deadline()
	ctx, cancel := hookWorkContext(t.Context(), testDeadline, hasDeadline)
	defer cancel()
	runID, err := resolveRunID()
	if err != nil {
		t.Fatal(err)
	}
	client, err := kubernetes.NewForConfig(cfg.Client().RESTConfig())
	if err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(ctx, client, runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyOwnedNamespace(ctx, client, state); err != nil {
		t.Fatal(err)
	}
	registerPostUpgradeCleanup(t, client, state, func() { dumpDiagnostics(t, cfg, state.Namespace) })
	image, err := ObserveOperatorImage(ctx, cfg)
	if err != nil {
		t.Fatal(fmt.Errorf("observe post-upgrade operator image: %w", err))
	}
	if err := ValidateImageTransition(state.OperatorImage, image); err != nil {
		t.Fatal(fmt.Errorf("verify operator image transition: %w", err))
	}
	_ = runFeature(t, "post-upgrade checks", cfg, PostUpgradeFeature(&state))
}

func registerPostUpgradeCleanup(t *testing.T, client kubernetes.Interface, state State, diagnostics func()) {
	t.Cleanup(func() {
		if err := postUpgradeCleanup(t, client, state); err != nil {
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

func postUpgradeCleanup(t *testing.T, client kubernetes.Interface, state State) error {
	cleanupCtx, cancel := hookCleanupContext(t)
	defer cancel()
	if err := deleteOwnedNamespace(cleanupCtx, client, state); err != nil {
		return fmt.Errorf("delete retained namespace: %w", err)
	}
	return nil
}

func verifyOwnedNamespace(ctx context.Context, client kubernetes.Interface, state State) error {
	ns, err := client.CoreV1().Namespaces().Get(ctx, state.Namespace, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("verify retained upgrade namespace: %w", err)
	}
	if state.Namespace != upgradeNamespaceName(state.RunID) || string(ns.UID) != state.NamespaceUID || !namespaceOwnedBy(ns, state.RunID) {
		return fmt.Errorf("retained upgrade namespace %q does not match saved ownership and UID", state.Namespace)
	}
	return nil
}

func dumpDiagnostics(t *testing.T, cfg *envconf.Config, namespace string) {
	t.Helper()
	ctx, cancel := hookDiagnosticContext(t)
	defer cancel()
	framework.DumpDiagnostics(ctx, t, cfg, namespace)
}

func runFeature(parent *testing.T, name string, cfg *envconf.Config, feature features.Feature) bool {
	parent.Helper()
	return parent.Run(name, func(t *testing.T) {
		testDeadline, hasDeadline := t.Deadline()
		ctx, cancel := hookWorkContext(t.Context(), testDeadline, hasDeadline)
		defer cancel()
		runFeatureWithContext(t, cfg, feature, ctx)
	})
}

func runFeatureWithContext(t *testing.T, cfg *envconf.Config, feature features.Feature, ctx context.Context) {
	env.NewWithConfig(cfg).WithContext(ctx).Test(t, feature)
}

func hookWorkContext(parent context.Context, testDeadline time.Time, hasDeadline bool) (context.Context, context.CancelFunc) {
	if !hasDeadline {
		return context.WithCancel(parent)
	}
	remaining := time.Until(testDeadline)
	if remaining > 0 {
		reserve := min(30*time.Second, remaining/3)
		testDeadline = testDeadline.Add(-reserve)
	}
	return context.WithDeadline(parent, testDeadline)
}

func hookCleanupContext(t *testing.T) (context.Context, context.CancelFunc) {
	return boundedHookContext(t, 2*time.Minute, false)
}

func hookDiagnosticContext(t *testing.T) (context.Context, context.CancelFunc) {
	return boundedHookContext(t, 45*time.Second, true)
}

func boundedHookContext(t *testing.T, timeout time.Duration, leaveCleanupTime bool) (context.Context, context.CancelFunc) {
	testDeadline, hasDeadline := t.Deadline()
	deadline := boundedHookDeadline(time.Now(), testDeadline, hasDeadline, timeout, leaveCleanupTime)
	return context.WithDeadline(context.Background(), deadline)
}

func boundedHookDeadline(now, testDeadline time.Time, hasDeadline bool, timeout time.Duration, leaveCleanupTime bool) time.Time {
	deadline := now.Add(timeout)
	if hasDeadline {
		goDeadline := testDeadline.Add(-time.Second)
		if leaveCleanupTime {
			remaining := goDeadline.Sub(now)
			if remaining > 0 {
				goDeadline = goDeadline.Add(-min(30*time.Second, remaining/3))
			}
		}
		if goDeadline.Before(deadline) {
			deadline = goDeadline
		}
	}
	return deadline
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
