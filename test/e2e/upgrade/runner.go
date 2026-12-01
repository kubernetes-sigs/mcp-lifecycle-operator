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
	"k8s.io/client-go/rest"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

type upgradeState struct {
	stable  framework.UpgradeResources
	mutable framework.UpgradeResources
}

func newScenarioReader(config *rest.Config, shared *resources.Resources) (*resources.Resources, error) {
	if err := mcpv1beta1.AddToScheme(shared.GetScheme()); err != nil {
		return nil, err
	}
	if err := mcpv1.AddToScheme(shared.GetScheme()); err != nil {
		return nil, err
	}
	return resources.New(config)
}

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
	r, err := newScenarioReader(cfg.Client().RESTConfig(), cfg.Client().Resources())
	if err != nil {
		t.Fatal(err)
	}

	state := upgradeState{}
	probePod := "mcp-upgrade-probe-" + envconf.RandomName("", 8)
	var probe *mcpProbe
	stableCheck := func(ctx context.Context, _ disruptive.T, _ *envconf.Config, _ string) error {
		if state.stable.Name == "" || probe == nil {
			return fmt.Errorf("stable MCPServer or in-cluster MCP probe was not prepared")
		}
		return framework.CheckUpgradeSample(ctx, r, state.stable,
			func(ctx context.Context) error {
				return probeMCP(ctx, probe, state.stable.Namespace, state.stable.Name)
			})
	}
	stableName := "upgrade-stable-" + envconf.RandomName("probe", 8)
	mutableName := "upgrade-mutable-" + envconf.RandomName("probe", 8)

	disrupt := selected.Disrupt()
	disruptWithBaselineScale := func(ctx context.Context, t *testing.T, config *envconf.Config, ns string) error {
		if err := scaleAndWait(ctx, r, state.mutable, 2, probe, mutableName); err != nil {
			return fmt.Errorf("scale mutable MCPServer to two replicas under baseline operator: %w", err)
		}
		return disrupt(ctx, t, config, ns)
	}

	disruptive.Suite{
		Base: selected.Base(),
		Pre: []disruptive.Operation{func(ctx context.Context, _ *testing.T, config *envconf.Config, ns string) error {
			stable := framework.NewMCPServer(stableName, ns, framework.WithReplicas(1))
			if err := createMCPServer(ctx, config, stable); err != nil {
				return err
			}
			if err := waitForMCPServerReady(ctx, config, ns, stableName); err != nil {
				return err
			}
			mutable := framework.NewMCPServer(mutableName, ns, framework.WithReplicas(1))
			if err := createMCPServer(ctx, config, mutable); err != nil {
				return err
			}
			if err := waitForMCPServerReady(ctx, config, ns, mutableName); err != nil {
				return err
			}
			state.stable, err = framework.CaptureUpgradeResources(ctx, r, ns, stableName)
			if err != nil {
				return err
			}
			state.mutable, err = framework.CaptureUpgradeResources(ctx, r, ns, mutableName)
			if err != nil {
				return err
			}
			if err := framework.CheckMutableReplicaState(ctx, r, state.stable, state.stable.Generation-1, 1); err != nil {
				return fmt.Errorf("stable baseline is not ready at one replica: %w", err)
			}
			if err := framework.CheckMutableReplicaState(ctx, r, state.mutable, state.mutable.Generation-1, 1); err != nil {
				return fmt.Errorf("mutable baseline is not ready at one replica: %w", err)
			}
			return nil
		}},
		Disrupt: disruptWithBaselineScale,
		Post: []disruptive.Operation{func(ctx context.Context, _ *testing.T, _ *envconf.Config, _ string) error {
			if err := scaleAndWait(ctx, r, state.mutable, 3, probe, mutableName); err != nil {
				return fmt.Errorf("scale mutable MCPServer to three replicas after operator upgrade: %w", err)
			}
			if err := framework.CheckUpgradeV1Read(ctx, r, state.stable.Namespace, state.stable.Name, state.stable.MCPServerUID); err != nil {
				return err
			}
			if err := framework.CheckUpgradeV1Read(ctx, r, state.mutable.Namespace, state.mutable.Name, state.mutable.MCPServerUID); err != nil {
				return err
			}
			return stableCheck(ctx, nil, nil, "")
		}},
		Checks: []disruptive.ContinualCheck{{
			Name: "stable MCPServer remains available and unchanged",
			Setup: func(ctx context.Context, _ *testing.T, config *envconf.Config, ns string) error {
				var err error
				probe, err = createProbePod(ctx, config, ns, probePod)
				return err
			},
			Check:    stableCheck,
			Interval: time.Second,
		}},
		Namespace: "mcp-upgrade-" + envconf.RandomName("suite", 8),
	}.Run(t, cfg)
}
