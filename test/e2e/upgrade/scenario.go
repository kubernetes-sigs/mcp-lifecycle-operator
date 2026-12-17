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
	"testing"
	"time"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	framework "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/framework/disruptive"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

// Version 3 requires creation-API provenance and an intent-checked migration fixture.
const StateFormatVersion = 3

func init() {
	if err := mcpv1.AddToScheme(scheme.Scheme); err != nil {
		panic(err)
	}
}

func newScenarioReader(config *rest.Config) (*resources.Resources, error) {
	return resources.New(config)
}

func randomScenarioName(prefix string) string {
	return envconf.RandomName(prefix, 48)
}

// State is the serializable scenario baseline. It intentionally contains no
// clients, probes, contexts, or test handles.
type State struct {
	FormatVersion int                        `json:"formatVersion"`
	RunID         string                     `json:"runID"`
	Namespace     string                     `json:"namespace"`
	NamespaceUID  string                     `json:"namespaceUID"`
	OperatorImage string                     `json:"operatorImage"`
	CreationAPI   string                     `json:"creationAPI"`
	Stable        framework.UpgradeResources `json:"stable"`
	Mutable       framework.UpgradeResources `json:"mutable"`
	preAPI        framework.UpgradePhase
}

// PrepareFeature creates the stable and mutable fixtures and freezes their
// observed identities before any disruption.
func PrepareFeature(ns string, state *State) features.Feature {
	return features.New("prepare upgrade fixtures").
		Setup(func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			if state.RunID == "" {
				state.RunID = randomRunID()
			}
			state.FormatVersion = StateFormatVersion
			state.Namespace = ns
			namespace := &corev1.Namespace{}
			if err := cfg.Client().Resources().Get(ctx, ns, "", namespace); err != nil {
				t.Fatal(err)
			}
			state.NamespaceUID = string(namespace.UID)
			return ctx
		}).
		Assess("create and record workloads", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			r, err := newScenarioReader(cfg.Client().RESTConfig())
			if err != nil {
				t.Fatal(err)
			}
			creation, pre, err := discoverBaseAPIs(ctx, cfg.Client().RESTConfig())
			if err != nil {
				t.Fatal(err)
			}
			state.preAPI = pre
			stableName := randomScenarioName("upgrade-stable")
			mutableName := randomScenarioName("upgrade-mutable")
			policyClient, err := kubernetes.NewForConfig(cfg.Client().RESTConfig())
			if err != nil {
				t.Fatal(fmt.Errorf("create probe policy client: %w", err))
			}
			if err := createProbeIngressPolicy(ctx, policyClient, ns, stableName, mutableName); err != nil {
				t.Fatal(err)
			}
			for _, item := range []struct {
				name string
				dst  *framework.UpgradeResources
			}{{stableName, &state.Stable}, {mutableName, &state.Mutable}} {
				server := migrationFixture(item.name, ns, 1)
				creationAPI, err := createMCPServer(ctx, cfg, server, creation, pre)
				if err != nil {
					t.Fatal(err)
				}
				state.CreationAPI = creationAPI
				t.Logf("created migration fixture %s through base API %s", item.name, creationAPI)
				if err := waitForMCPServerReady(ctx, cfg, ns, item.name, pre); err != nil {
					t.Fatal(err)
				}
				if err := checkCreateReadback(ctx, r, server, pre); err != nil {
					t.Fatal(err)
				}
				ids, err := framework.CaptureUpgradeResources(ctx, r, ns, item.name, pre)
				if err != nil {
					t.Fatal(err)
				}
				*item.dst = ids
				if err := framework.CheckMutableReplicaState(ctx, r, ids, ids.Generation-1, 1, pre); err != nil {
					t.Fatalf("baseline workload %s is not ready at one replica: %v", item.name, err)
				}
			}
			return ctx
		}).Feature()
}

// BaselineFeature performs the monitored one-to-two mutable transition. It is
// included first in the full-run disruption sequence and in pre-upgrade hooks.
func BaselineFeature(state *State) disruptive.Operation {
	return func(_ string) features.Feature {
		return features.New("baseline mutable scale transition").
			Assess("scale from one to two replicas and verify service", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
				r, err := newScenarioReader(cfg.Client().RESTConfig())
				if err != nil {
					t.Fatal(err)
				}
				probeName := randomScenarioName("mcp-upgrade-baseline-probe")
				probe, err := createProbePod(ctx, cfg, state.Namespace, probeName)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					if err := deleteProbePod(cleanupCtx, probe); err != nil {
						t.Errorf("delete baseline probe pod: %v", err)
					}
				}()
				if err := scaleAndWait(ctx, r, state.Mutable, 2, probe, state.Mutable.Name, state.preAPI); err != nil {
					t.Fatal(fmt.Errorf("scale mutable MCPServer to two replicas under baseline operator: %w", err))
				}
				updated, err := framework.CaptureUpgradeResources(ctx, r, state.Mutable.Namespace, state.Mutable.Name, state.preAPI)
				if err != nil {
					t.Fatal(fmt.Errorf("capture mutable baseline after scale: %w", err))
				}
				expected := state.Mutable.Spec.DeepCopy()
				two := int32(2)
				expected.Runtime.Replicas = &two
				if updated.MCPServerUID != state.Mutable.MCPServerUID ||
					!sameCreateIntent(&mcpv1.MCPServer{Spec: *expected}, &mcpv1.MCPServer{Spec: updated.Spec}) {
					t.Fatal("mutable MCPServer identity or intent changed while capturing baseline")
				}
				state.Mutable = updated
				if err := validateState(*state); err != nil {
					t.Fatal(err)
				}
				return ctx
			}).Feature()
	}
}

// PostUpgradeFeature verifies the mutable transition, stable identity, v1 reads,
// and real MCP initialize requests after the external/operator upgrade.
func postUpgradeSnapshot(state *State) (framework.UpgradeResources, framework.UpgradeResources) {
	return state.Stable, state.Mutable
}

func PostUpgradeFeature(state *State) features.Feature {
	var stable, mutable framework.UpgradeResources
	return features.New("post-upgrade workload checks").
		Assess("scale to three replicas and verify stable and mutable workloads", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			stable, mutable = postUpgradeSnapshot(state)
			r, err := newScenarioReader(cfg.Client().RESTConfig())
			if err != nil {
				t.Fatal(err)
			}
			if err := checkMigrationBaseline(ctx, r, *state); err != nil {
				t.Fatal(err)
			}
			probe, err := createProbePod(ctx, cfg, mutable.Namespace, randomScenarioName("mcp-upgrade-post-probe"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := deleteProbePod(cleanupCtx, probe); err != nil {
					t.Errorf("delete post-upgrade probe pod: %v", err)
				}
			}()
			if err := scaleAndWait(ctx, r, mutable, 3, probe, mutable.Name, framework.PostUpgrade); err != nil {
				t.Fatal(fmt.Errorf("scale mutable MCPServer to three replicas after operator upgrade: %w", err))
			}
			if err := framework.CheckUpgradeSample(ctx, r, stable, func(ctx context.Context) error {
				return probeMCP(ctx, probe, stable.Namespace, stable.Name)
			}); err != nil {
				t.Fatal(err)
			}
			return ctx
		}).Feature()
}

// StableAvailabilityCheck returns a continual check that owns only its runtime
// probe. The probe is recreated in each process, never serialized in State.
// Every sample, including the final one, uses only backing Kubernetes resources
// and MCP. CR identity/spec/status are checked through v1 in PostUpgradeFeature;
// a shared CR API is not guaranteed across the base and upgraded operators.
func StableAvailabilityCheck(state *State) disruptive.ContinualCheck {
	var stable framework.UpgradeResources
	var probe *mcpProbe
	var reader *resources.Resources
	return disruptive.ContinualCheck{
		Name: "stable MCPServer remains available and unchanged",
		Setup: func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			stable = state.Stable
			var err error
			probe, err = createProbePod(ctx, cfg, stable.Namespace, randomScenarioName("mcp-upgrade-continual-probe"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := deleteProbePod(cleanupCtx, probe); err != nil {
					t.Errorf("delete continual probe pod: %v", err)
				}
			})
			reader, err = newScenarioReader(cfg.Client().RESTConfig())
			if err != nil {
				t.Fatal(err)
			}
			return ctx
		},
		Check: func(ctx context.Context, t disruptive.T, _ *envconf.Config) {
			if probe == nil || reader == nil {
				t.Errorf("stable workload probe or reader was not prepared")
				return
			}
			err := framework.CheckUpgradeBackingSample(ctx, reader, stable, func(ctx context.Context) error {
				return probeMCP(ctx, probe, stable.Namespace, stable.Name)
			})
			if err != nil {
				t.Errorf("stable workload sample failed: %v", err)
			}
		},
		Interval: time.Second,
	}
}

func checkMigrationBaseline(ctx context.Context, r framework.ResourceGetter, state State) error {
	if err := validateState(state); err != nil {
		return err
	}
	for _, ids := range []framework.UpgradeResources{state.Stable, state.Mutable} {
		if err := framework.CheckUpgradeV1Read(ctx, r, ids); err != nil {
			return fmt.Errorf("verify %s-created migration baseline before writes: %w", state.CreationAPI, err)
		}
	}
	return nil
}

func validateState(state State) error {
	if state.FormatVersion != StateFormatVersion {
		return fmt.Errorf("unsupported upgrade state version %d", state.FormatVersion)
	}
	gv, err := schema.ParseGroupVersion(state.CreationAPI)
	if err != nil || gv.Group != "mcp.x-k8s.io" || len(validation.IsDNS1035Label(gv.Version)) != 0 {
		return fmt.Errorf("upgrade state requires valid creation API provenance, got %q", state.CreationAPI)
	}
	if state.RunID == "" || state.Namespace == "" || state.NamespaceUID == "" {
		return fmt.Errorf("upgrade state requires run ID, namespace, and namespace UID")
	}
	if state.Stable.Name == state.Mutable.Name {
		return fmt.Errorf("upgrade state stable and mutable workload names must differ")
	}
	for kind, item := range map[string]struct {
		ids      framework.UpgradeResources
		replicas int32
	}{"stable": {state.Stable, 1}, "mutable": {state.Mutable, 2}} {
		if err := validateWorkloadBaseline(kind, state.Namespace, item.ids, item.replicas); err != nil {
			return err
		}
	}
	return nil
}

func validateWorkloadBaseline(kind, namespace string, ids framework.UpgradeResources, replicas int32) error {
	if ids.Name == "" || ids.Namespace != namespace || ids.Generation < 1 || ids.MCPServerUID == "" ||
		ids.Spec.Source.Type != mcpv1.SourceTypeContainerImage || ids.Spec.Source.ContainerImage == nil || ids.Spec.Source.ContainerImage.Ref == "" ||
		ids.Spec.Config.Port <= 0 || ids.Spec.Runtime.Replicas == nil || *ids.Spec.Runtime.Replicas != replicas ||
		ids.DeploymentUID == "" || ids.DeploymentReplicas != replicas || len(ids.DeploymentTemplate.Spec.Containers) == 0 ||
		ids.ServiceUID == "" || ids.NetworkPolicyUID == "" || len(ids.Pods) != int(replicas) {
		return fmt.Errorf("upgrade state %s baseline is incomplete", kind)
	}
	if len(ids.Spec.Config.Arguments) == 0 || ids.Spec.Config.Path == "" || len(ids.Spec.Config.Env) == 0 ||
		ids.Spec.ExtraLabels[fixtureMetadataKey] != ids.Name || ids.Spec.ExtraAnnotations[fixtureMetadataKey] != legacyIntent ||
		ids.Labels[fixtureMetadataKey] != ids.Name || ids.Annotations[fixtureMetadataKey] != legacyIntent ||
		ids.Annotations[createOwnershipAnnotation] == "" {
		return fmt.Errorf("upgrade state %s baseline lost original migration intent or ownership", kind)
	}
	for podName, pod := range ids.Pods {
		if podName == "" || pod.UID == "" || pod.Restarts == nil {
			return fmt.Errorf("upgrade state %s baseline has incomplete pod identity", kind)
		}
	}
	return nil
}
