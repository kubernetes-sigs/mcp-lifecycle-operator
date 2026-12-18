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
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	framework "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

const createOwnershipAnnotation = "upgrade-test.mcp.x-k8s.io/create-token"

const (
	fixtureMetadataKey = "upgrade-test.mcp.x-k8s.io/fixture"
	legacyIntent       = "legacy-intent"
)

func migrationFixture(name, namespace string, replicas int32) *mcpv1.MCPServer {
	return &mcpv1.MCPServer{
		Name: name, Namespace: namespace,
		Labels: map[string]string{fixtureMetadataKey: name}, Annotations: map[string]string{fixtureMetadataKey: legacyIntent},
		Spec: mcpv1.MCPServerSpec{
			Source: mcpv1.Source{Type: mcpv1.SourceTypeContainerImage,
				ContainerImage: &mcpv1.ContainerImageSource{Ref: framework.DefaultMCPServerImage, PullPolicy: corev1.PullIfNotPresent}},
			Config: mcpv1.ServerConfig{Port: probeMCPPort, Path: "/mcp", Arguments: []string{"--port", "8080", "--read-only"},
				Env: []corev1.EnvVar{{Name: "UPGRADE_MIGRATION_FIXTURE", Value: name}}},
			Runtime:     mcpv1.RuntimeConfig{Replicas: &replicas},
			ExtraLabels: map[string]string{fixtureMetadataKey: name}, ExtraAnnotations: map[string]string{fixtureMetadataKey: legacyIntent},
		},
	}
}

// Discover only versions actually serving namespaced MCPServers. Historical APIs
// stay unstructured so removing their Go packages cannot break this upgrade test.
func discoverBaseAPIs(ctx context.Context, config *rest.Config) (schema.GroupVersionKind, framework.UpgradePhase, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(config)
	if err != nil {
		return schema.GroupVersionKind{}, "", err
	}
	group := &metav1.APIGroup{}
	if err := dc.RESTClient().Get().AbsPath("/apis/mcp.x-k8s.io").Do(ctx).Into(group); err != nil {
		return schema.GroupVersionKind{}, "", fmt.Errorf("discover base MCP API group: %w", err)
	}
	var served []string
	for _, gv := range group.Versions {
		list, err := dc.ServerResourcesForGroupVersionWithContext(ctx, gv.GroupVersion)
		if err != nil {
			return schema.GroupVersionKind{}, "", fmt.Errorf("discover base resources %s: %w", gv.GroupVersion, err)
		}
		for _, resource := range list.APIResources {
			if resource.Kind == "MCPServer" && resource.Namespaced && resource.Name != "" && !strings.Contains(resource.Name, "/") {
				served = append(served, gv.Version)
				break
			}
		}
	}
	if len(served) == 0 {
		return schema.GroupVersionKind{}, "", fmt.Errorf("base serves no namespaced MCPServer API")
	}
	slices.SortFunc(served, version.CompareKubeAwareVersionStrings)
	oldest := schema.GroupVersionKind{Group: "mcp.x-k8s.io", Version: served[0], Kind: "MCPServer"}
	latest := framework.UpgradePhase("mcp.x-k8s.io/" + served[len(served)-1])
	return oldest, latest, nil
}

func createMCPServer(ctx context.Context, cfg *envconf.Config, server *mcpv1.MCPServer, creation schema.GroupVersionKind, pre framework.UpgradePhase) (string, error) {
	r := cfg.Client().Resources()
	// Copy common JSON fixture fields, not the production conversion under test.
	intent, err := json.Marshal(server)
	if err != nil {
		return "", err
	}
	request := &unstructured.Unstructured{}
	if err := json.Unmarshal(intent, &request.Object); err != nil {
		return "", err
	}
	request.SetGroupVersionKind(creation)
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", fmt.Errorf("create MCPServer ownership token: %w", err)
	}
	if server.Annotations == nil {
		server.Annotations = map[string]string{}
	}
	server.Annotations[createOwnershipAnnotation] = hex.EncodeToString(token[:])
	ownershipToken := server.Annotations[createOwnershipAnnotation]
	request.SetAnnotations(server.Annotations)
	var lastErr error
	err = wait.For(func(ctx context.Context) (bool, error) {
		// Keep the original intent independent of the CREATE response/defaulting.
		lastErr = r.Create(ctx, request.DeepCopy())
		if lastErr == nil {
			return true, nil
		}
		if apierrors.IsAlreadyExists(lastErr) {
			persisted, err := framework.ReadUpgradeMCPServer(ctx, r, server.Namespace, server.Name, pre)
			if err != nil {
				return false, fmt.Errorf("read MCPServer after AlreadyExists: %w", err)
			}
			if persisted.Annotations[createOwnershipAnnotation] != ownershipToken || !sameCreateIntent(server, persisted) {
				return false, fmt.Errorf("MCPServer %s/%s already exists but is not this create request", server.Namespace, server.Name)
			}
			return true, nil
		}
		if apierrors.IsInternalError(lastErr) || apierrors.IsServiceUnavailable(lastErr) ||
			apierrors.IsTimeout(lastErr) || apierrors.IsServerTimeout(lastErr) {
			return false, nil
		}
		return false, lastErr
	}, wait.WithContext(ctx), wait.WithTimeout(2*time.Minute), wait.WithInterval(time.Second))
	if err != nil {
		return "", fmt.Errorf("wait for MCPServer create: %w (last API error: %v)", err, lastErr)
	}
	return creation.GroupVersion().String(), nil
}

func checkCreateReadback(ctx context.Context, r framework.ResourceGetter, want *mcpv1.MCPServer, pre framework.UpgradePhase) error {
	got, err := framework.ReadUpgradeMCPServer(ctx, r, want.Namespace, want.Name, pre)
	if err != nil {
		return fmt.Errorf("read created MCPServer through %s: %w", pre, err)
	}
	if got.UID == "" || !sameCreateIntent(want, got) {
		return fmt.Errorf("created MCPServer %s/%s lost original spec intent", want.Namespace, want.Name)
	}
	for key, value := range want.Labels {
		if actual, ok := got.Labels[key]; !ok || actual != value {
			return fmt.Errorf("created MCPServer lost label %q", key)
		}
	}
	for key, value := range want.Annotations {
		if actual, ok := got.Annotations[key]; !ok || actual != value {
			return fmt.Errorf("created MCPServer lost annotation %q", key)
		}
	}
	return nil
}

func sameCreateIntent(want, got *mcpv1.MCPServer) bool {
	wantSpec, gotSpec := *want.DeepCopy(), *got.DeepCopy()
	applyMCPServerDefaults(&wantSpec)
	applyMCPServerDefaults(&gotSpec)
	wantJSON, err := json.Marshal(wantSpec.Spec)
	if err != nil {
		return false
	}
	gotJSON, err := json.Marshal(gotSpec.Spec)
	return err == nil && bytes.Equal(wantJSON, gotJSON)
}

func applyMCPServerDefaults(server *mcpv1.MCPServer) {
	if server.Spec.Config.Path == "" {
		server.Spec.Config.Path = "/mcp"
	}
	for i := range server.Spec.Config.Storage {
		if server.Spec.Config.Storage[i].Permissions == "" {
			server.Spec.Config.Storage[i].Permissions = mcpv1.MountPermissionsReadOnly
		}
	}
}

func waitForMCPServerReady(ctx context.Context, cfg *envconf.Config, namespace, name string, pre framework.UpgradePhase) error {
	return wait.For(func(ctx context.Context) (bool, error) {
		current, err := framework.ReadUpgradeMCPServer(ctx, cfg.Client().Resources(namespace), namespace, name, pre)
		if err != nil {
			return false, err
		}
		verified := meta.FindStatusCondition(current.Status.Conditions, "Verified")
		return framework.MCPServerReadyAtGeneration(current) && verified != nil && verified.Status == metav1.ConditionTrue, nil
	}, wait.WithContext(ctx), wait.WithTimeout(5*time.Minute), wait.WithInterval(time.Second))
}
func scaleAndWait(ctx context.Context, r *resources.Resources, ids framework.UpgradeResources, replicas int32, probe *mcpProbe, service string, phase framework.UpgradePhase) error {
	previousGeneration, err := requestReplicaTransition(ctx, r, ids, replicas, phase, &ids)
	if err != nil {
		return err
	}
	var lastErr error
	if err := wait.For(func(ctx context.Context) (bool, error) {
		lastErr = framework.CheckMutableReplicaState(ctx, r, ids, previousGeneration, replicas, phase)
		return lastErr == nil, nil
	}, wait.WithContext(ctx), wait.WithTimeout(5*time.Minute), wait.WithInterval(time.Second)); err != nil {
		return fmt.Errorf("wait for MCPServer and Deployment at %d replicas: %w (last check: %v)", replicas, err, lastErr)
	}
	if err := probeMCP(ctx, probe, ids.Namespace, service); err != nil {
		return fmt.Errorf("probe MCP endpoint after settling at %d replicas: %w", replicas, err)
	}
	return nil
}

type replicaClient interface {
	Get(context.Context, string, string, k8s.Object) error
	Update(context.Context, k8s.Object, ...resources.UpdateOption) error
}

func requestReplicaTransition(ctx context.Context, r replicaClient, ids framework.UpgradeResources, replicas int32, phase framework.UpgradePhase, baseline ...*framework.UpgradeResources) (int64, error) {
	var expected *framework.UpgradeResources
	if len(baseline) > 0 {
		expected = baseline[0]
	}
	var previousGeneration int64
	transitionStarted := false
	var lastErr error
	err := wait.For(func(ctx context.Context) (bool, error) {
		server, readErr := framework.ReadUpgradeMCPServer(ctx, r, ids.Namespace, ids.Name, phase)
		lastErr = readErr
		if lastErr != nil {
			if retryableAPIWrite(lastErr) {
				return false, nil
			}
			return false, lastErr
		}
		if string(server.UID) != ids.MCPServerUID {
			return false, fmt.Errorf("MCPServer UID changed: got %q, want %q", server.UID, ids.MCPServerUID)
		}
		currentReplicas := server.Spec.Runtime.Replicas
		if !transitionStarted {
			if expected != nil {
				if server.Generation != expected.Generation || expected.Spec.Runtime.Replicas == nil || currentReplicas == nil || *currentReplicas != *expected.Spec.Runtime.Replicas ||
					!reflect.DeepEqual(server.Spec, expected.Spec) {
					return false, fmt.Errorf("MCPServer does not match saved transition baseline (generation/spec/replicas)")
				}
			}
			if currentReplicas != nil && *currentReplicas == replicas {
				return false, fmt.Errorf("MCPServer already has desired replica count %d before transition", replicas)
			}
			previousGeneration = server.Generation
			transitionStarted = true
		}
		if currentReplicas != nil && *currentReplicas == replicas {
			if server.Generation <= previousGeneration {
				return false, fmt.Errorf("MCPServer already has desired replica count %d without a generation transition", replicas)
			}
			return true, nil
		}
		server.Spec.Runtime.Replicas = &replicas
		if phase != framework.PostUpgrade {
			// PUT the base API explicitly. The v1 representation above is only common fixture data.
			base := &unstructured.Unstructured{}
			data, err := json.Marshal(server)
			if err != nil {
				return false, err
			}
			if err := json.Unmarshal(data, &base.Object); err != nil {
				return false, err
			}
			base.SetGroupVersionKind(schema.FromAPIVersionAndKind(string(phase), "MCPServer"))
			lastErr = r.Update(ctx, base)
		} else {
			lastErr = r.Update(ctx, server)
		}
		if lastErr == nil {
			return true, nil
		}
		if retryableAPIWrite(lastErr) {
			return false, nil
		}
		return false, lastErr
	}, wait.WithContext(ctx), wait.WithTimeout(2*time.Minute), wait.WithInterval(time.Second))
	if err != nil {
		if lastErr != nil {
			return 0, fmt.Errorf("update MCPServer replicas to %d: %w (last API error: %v)", replicas, err, lastErr)
		}
		return 0, fmt.Errorf("update MCPServer replicas to %d: %w", replicas, err)
	}
	return previousGeneration, nil
}

func retryableAPIWrite(err error) bool {
	return apierrors.IsConflict(err) || apierrors.IsInternalError(err) || apierrors.IsServiceUnavailable(err) ||
		apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err)
}
