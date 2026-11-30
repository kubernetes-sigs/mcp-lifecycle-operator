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
	"fmt"
	"os"
	"testing"
	"time"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1beta1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1beta1"
	framework "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/framework/disruptive"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

type upgradeState struct{ ids framework.UpgradeResources }

var installers disruptive.Registry

// RegisterInstaller registers vendor or platform mechanics for the reusable scenario.
func RegisterInstaller(tier disruptive.Tier, installer disruptive.Installer) error {
	return installers.Register(tier, installer)
}

// Run executes the upgrade scenario with the highest-priority registered installer.
// If none is registered, it uses the upstream release-to-working-tree installer.
func Run(t *testing.T, cfg *envconf.Config) {
	t.Helper()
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
	if _, err := framework.PrewarmImages(framework.DefaultMCPServerImage, framework.UpgradeProbeImage)(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	r := cfg.Client().Resources()
	if err := mcpv1beta1.AddToScheme(r.GetScheme()); err != nil {
		t.Fatal(err)
	}
	if err := mcpv1.AddToScheme(r.GetScheme()); err != nil {
		t.Fatal(err)
	}

	state := upgradeState{}
	probePod := "mcp-upgrade-probe-" + envconf.RandomName("", 8)
	var probe *mcpProbe
	check := func(ctx context.Context, _ disruptive.T, _ *envconf.Config, _ string) error {
		if state.ids.Name == "" {
			return fmt.Errorf("MCPServer baseline was not captured")
		}
		if probe == nil {
			return fmt.Errorf("in-cluster MCP probe was not prepared")
		}
		return framework.CheckUpgradeSample(ctx, r, state.ids,
			func(ctx context.Context) error { return probeMCP(ctx, probe, state.ids.Namespace, state.ids.Name) })
	}
	name := "upgrade-" + envconf.RandomName("probe", 8)

	disruptive.Suite{
		Base: selected.Base(),
		Pre: []disruptive.Operation{func(ctx context.Context, _ *testing.T, config *envconf.Config, ns string) error {
			server := framework.NewMCPServer(name, ns, framework.WithReplicas(1))
			if err := createMCPServer(ctx, config, server); err != nil {
				return err
			}
			if err := waitForMCPServerReady(ctx, config, ns, name); err != nil {
				return err
			}
			ids, err := framework.CaptureUpgradeResources(ctx, config.Client().Resources(), ns, name)
			if err != nil {
				return err
			}
			state.ids = ids
			return nil
		}},
		Disrupt: selected.Disrupt(),
		Post: []disruptive.Operation{func(ctx context.Context, _ *testing.T, _ *envconf.Config, _ string) error {
			server := &mcpv1beta1.MCPServer{}
			if err := waitForAPIWrite(ctx, func(ctx context.Context) error {
				if err := r.Get(ctx, state.ids.Name, state.ids.Namespace, server); err != nil {
					return err
				}
				if string(server.UID) != state.ids.MCPServerUID {
					return fmt.Errorf("MCPServer UID changed before post-upgrade reconciliation: got %q, want %q", server.UID, state.ids.MCPServerUID)
				}
				if server.Spec.ExtraAnnotations == nil {
					server.Spec.ExtraAnnotations = map[string]string{}
				}
				server.Spec.ExtraAnnotations["upgrade-test.mcp.x-k8s.io/reconcile"] = time.Now().UTC().Format(time.RFC3339Nano)
				return r.Update(ctx, server)
			}); err != nil {
				return fmt.Errorf("request post-upgrade MCPServer reconciliation: %w", err)
			}
			if err := wait.For(conditions.New(r).ResourceMatch(server, func(obj k8s.Object) bool {
				current := obj.(*mcpv1beta1.MCPServer)
				return current.Generation > state.ids.Generation && framework.MCPServerReadyAtGeneration(current)
			}), wait.WithContext(ctx), wait.WithTimeout(5*time.Minute), wait.WithInterval(time.Second)); err != nil {
				return fmt.Errorf("wait for post-upgrade MCPServer reconciliation: %w", err)
			}
			if err := framework.CheckUpgradeV1Read(ctx, r, state.ids.Namespace, state.ids.Name, state.ids.MCPServerUID); err != nil {
				return err
			}
			return framework.CheckUpgradeSample(ctx, r, state.ids,
				func(ctx context.Context) error { return probeMCP(ctx, probe, state.ids.Namespace, state.ids.Name) })
		}},
		Checks: []disruptive.ContinualCheck{{
			Name: "MCPServer remains available and functional",
			Setup: func(ctx context.Context, _ *testing.T, config *envconf.Config, ns string) error {
				var err error
				probe, err = createProbePod(ctx, config, ns, probePod)
				return err
			},
			Check:    check,
			Interval: time.Second,
		}},
		Namespace: "mcp-upgrade-" + envconf.RandomName("suite", 8),
	}.Run(t, cfg)
}
