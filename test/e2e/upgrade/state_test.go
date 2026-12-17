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
	"encoding/json"
	"testing"

	framework "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestCleanupOwnedLeftoverNamespace(t *testing.T) {
	runID := "leftover-run"
	name := upgradeNamespaceName(runID)
	owned := &corev1.Namespace{
		Name: name, UID: "old-uid", Labels: map[string]string{runIDLabel: runLabel(runID)},
		Annotations: map[string]string{runIDAnnotation: runID, createOwnershipAnnotation: "create-token"}}
	foreign := owned.DeepCopy()
	foreign.Name = upgradeNamespaceName("foreign-run")
	client := fake.NewSimpleClientset(owned, foreign)
	if err := cleanupOwnedLeftoverNamespace(context.Background(), client, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Namespaces().Get(context.Background(), name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("owned leftover namespace remains: %v", err)
	}
	if _, err := client.CoreV1().Namespaces().Get(context.Background(), foreign.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("foreign namespace was removed: %v", err)
	}
}

func TestCleanupOwnedLeftoverNamespaceRejectsIncompleteOwnership(t *testing.T) {
	runID := "foreign-run"
	foreign := &corev1.Namespace{Name: upgradeNamespaceName(runID), UID: "foreign-uid"}
	client := fake.NewSimpleClientset(foreign)
	if err := cleanupOwnedLeftoverNamespace(context.Background(), client, runID); err == nil {
		t.Fatal("namespace without owner metadata was deleted")
	}
	if _, err := client.CoreV1().Namespaces().Get(context.Background(), foreign.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("foreign namespace was touched: %v", err)
	}
}

func TestUpgradeStateConfigMapRoundTripAndNoOverwrite(t *testing.T) {
	client := fake.NewSimpleClientset()
	want := validTestState("run-a")
	if err := SaveState(context.Background(), client, want); err != nil {
		t.Fatal(err)
	}
	got, err := LoadState(context.Background(), client, want.RunID)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(got)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("round trip state differs:\n got %s\nwant %s", gotJSON, wantJSON)
	}
	if err := SaveState(context.Background(), client, validTestState(want.RunID)); err == nil {
		t.Fatal("SaveState overwrote an existing prepared run")
	}
	if _, err := LoadState(context.Background(), client, "other-run"); err == nil {
		t.Fatal("LoadState accepted a mismatched expected run ID")
	}
}

func TestSaveStateRejectsNonDeterministicNamespace(t *testing.T) {
	state := validTestState("caller-owned")
	state.Namespace = "caller-owned"
	state.Stable.Namespace = state.Namespace
	state.Mutable.Namespace = state.Namespace
	if err := validateState(state); err != nil {
		t.Fatalf("custom in-memory namespace should remain valid: %v", err)
	}
	if err := SaveState(context.Background(), fake.NewSimpleClientset(), state); err == nil {
		t.Fatal("SaveState accepted a namespace that LoadState cannot find")
	}
}

func TestUpgradeStateRequiresMigrationProvenanceAndOriginalIntent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*State)
	}{
		{"old beta-only state", func(s *State) { s.FormatVersion = 2 }},
		{"missing provenance", func(s *State) { s.CreationAPI = "" }},
		{"wrong group", func(s *State) { s.CreationAPI = "other.example/v2" }},
		{"missing version", func(s *State) { s.CreationAPI = "mcp.x-k8s.io/" }},
		{"malformed version", func(s *State) { s.CreationAPI = "mcp.x-k8s.io/v2/extra" }},
		{"invalid version", func(s *State) { s.CreationAPI = "mcp.x-k8s.io/V2!" }},
		{"lost stable arguments", func(s *State) { s.Stable.Spec.Config.Arguments = nil }},
		{"lost mutable environment", func(s *State) { s.Mutable.Spec.Config.Env = nil }},
		{"lost metadata", func(s *State) { s.Stable.Labels = nil }},
		{"lost ownership", func(s *State) { delete(s.Mutable.Annotations, createOwnershipAnnotation) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := validTestState("migration")
			tc.mutate(&state)
			if err := SaveState(t.Context(), fake.NewSimpleClientset(), state); err == nil {
				t.Fatal("unproven/lossy migration state was saved")
			}
		})
	}
	for _, version := range []string{"v1alpha1", "v1beta1", "v1", "v2", "v2beta10", "v3alpha42"} {
		state := validTestState("migration-" + version)
		state.CreationAPI = "mcp.x-k8s.io/" + version
		// The pre-upgrade harness may use an older fixture image than this binary.
		state.Stable.Spec.Source.ContainerImage.Ref = "example.test/legacy-fixture:old"
		if err := validateState(state); err != nil {
			t.Fatalf("supported provenance rejected: %v", err)
		}
	}
}

func TestSaveStateRequiresObservedOperatorImage(t *testing.T) {
	state := validTestState("missing-image")
	state.OperatorImage = ""
	if err := SaveState(context.Background(), fake.NewSimpleClientset(), state); err == nil {
		t.Fatal("state without a pre-upgrade operator image was saved")
	}
}

func TestSaveStateAcceptsAmbiguousCreateOnlyAfterExactReadback(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		cm := action.(ktesting.CreateAction).GetObject().(*corev1.ConfigMap)
		if err := client.Tracker().Create(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, cm, cm.Namespace); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewTimeoutError("response lost after write", 1)
	})
	if err := SaveState(context.Background(), client, validTestState("run-a")); err != nil {
		t.Fatalf("exact own-write readback was not accepted: %v", err)
	}
}

func TestLoadStateRejectsMalformedAndUnsupportedRecords(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{"malformed", "{"},
		{"old beta-only version", `{"version":2,"state":{"formatVersion":2}}`},
		{"incomplete baseline", `{"version":1,"state":{"formatVersion":1,"runID":"run-a","namespace":"ns","namespaceUID":"uid"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metadata := metav1.ObjectMeta{Namespace: upgradeNamespaceName("run-a"), Name: defaultStateName, Annotations: map[string]string{runIDAnnotation: "run-a"}}
			client := fake.NewSimpleClientset(&corev1.ConfigMap{
				ObjectMeta: metadata,
				Data:       map[string]string{stateDataKey: tc.payload},
			})
			if _, err := LoadState(context.Background(), client, "run-a"); err == nil {
				t.Fatal("invalid state was accepted")
			}
		})
	}
}

func TestCreateOwnedNamespaceRecoversOnlyItsAmbiguousCreate(t *testing.T) {
	for _, persistOwn := range []bool{true, false} {
		t.Run(map[bool]string{true: "own persisted write", false: "competing invocation"}[persistOwn], func(t *testing.T) {
			client := fake.NewSimpleClientset()
			deletes := 0
			client.PrependReactor("create", "namespaces", func(action ktesting.Action) (bool, runtime.Object, error) {
				created := action.(ktesting.CreateAction).GetObject().(*corev1.Namespace).DeepCopy()
				created.UID = "created-uid"
				if !persistOwn {
					created.Annotations[createOwnershipAnnotation] = "another-invocation"
				}
				if err := client.Tracker().Create(schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}, created, ""); err != nil {
					return true, nil, err
				}
				return true, nil, apierrors.NewTimeoutError("response lost after write", 1)
			})
			client.PrependReactor("delete", "namespaces", func(ktesting.Action) (bool, runtime.Object, error) {
				deletes++
				return true, nil, nil
			})
			ns, err := createOwnedNamespace(context.Background(), client, "same-run")
			if persistOwn {
				if err != nil || ns.Annotations[createOwnershipAnnotation] == "" || ns.UID != "created-uid" {
					t.Fatalf("own persisted create was not recovered: ns=%v err=%v", ns, err)
				}
			} else if err == nil {
				t.Fatal("competing invocation namespace was adopted")
			}
			if deletes != 0 {
				t.Fatalf("competing create recovery issued %d deletes", deletes)
			}
		})
	}
}

func TestDeleteOwnedNamespaceRefusesUIDMismatch(t *testing.T) {
	state := validTestState("run-a")
	metadata := metav1.ObjectMeta{
		Name: state.Namespace, UID: types.UID("replacement-uid"),
		Labels:      map[string]string{runIDLabel: runLabel("run-a")},
		Annotations: map[string]string{runIDAnnotation: "run-a", createOwnershipAnnotation: "token"},
	}
	client := fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metadata})
	state.NamespaceUID = "old-uid"
	if err := deleteOwnedNamespace(context.Background(), client, state); err == nil {
		t.Fatal("UID-mismatched namespace was deleted")
	}
	if _, err := client.CoreV1().Namespaces().Get(context.Background(), state.Namespace, metav1.GetOptions{}); err != nil {
		t.Fatalf("replacement namespace was touched: %v", err)
	}
}

func TestStateFormat3SpecRemainsBetaJSONCompatible(t *testing.T) {
	state := validTestState("legacy-format3")
	for _, ids := range []framework.UpgradeResources{state.Stable, state.Mutable} {
		// Reconstruct the original beta fixture independently of the v1 builder.
		base := framework.NewMCPServer(ids.Name, ids.Namespace,
			framework.WithPort(probeMCPPort), framework.WithPath("/mcp"), framework.WithReplicas(ids.DeploymentReplicas),
			framework.WithExtraLabels(map[string]string{fixtureMetadataKey: ids.Name}),
			framework.WithExtraAnnotations(map[string]string{fixtureMetadataKey: legacyIntent}))
		base.Spec.Source.ContainerImage.PullPolicy = corev1.PullIfNotPresent
		base.Spec.Config.Env = []corev1.EnvVar{{Name: "UPGRADE_MIGRATION_FIXTURE", Value: ids.Name}}
		legacyJSON, err := json.Marshal(base.Spec)
		if err != nil {
			t.Fatal(err)
		}
		currentJSON, err := json.Marshal(ids.Spec)
		if err != nil {
			t.Fatal(err)
		}
		if StateFormatVersion != 3 || !bytes.Equal(legacyJSON, currentJSON) {
			t.Fatalf("format 3 spec JSON changed: beta=%s v1=%s", legacyJSON, currentJSON)
		}
	}
}

func validTestState(runID string) State {
	ids := framework.UpgradeResources{
		Namespace: upgradeNamespaceName(runID), Name: "server", Generation: 1,
		MCPServerUID: "server-uid", DeploymentUID: "deployment-uid", DeploymentReplicas: 1,
		DeploymentTemplate: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "server"}}}},
		ServiceUID:         "service-uid", NetworkPolicyUID: "networkpolicy-uid",
		Pods: map[string]framework.PodIdentity{"server-0": {UID: "pod-uid", Restarts: map[string]int32{"server": 0}}},
	}
	stable, mutable := ids, ids
	stable.Name, stable.MCPServerUID = "stable", "stable-uid"
	stable.DeploymentUID, stable.ServiceUID, stable.NetworkPolicyUID = "stable-deployment", "stable-service", "stable-netpol"
	stable.Pods = map[string]framework.PodIdentity{"stable-0": {UID: "stable-pod", Restarts: map[string]int32{}}}
	mutable.Name, mutable.MCPServerUID = "mutable", "mutable-uid"
	mutable.DeploymentUID, mutable.ServiceUID, mutable.NetworkPolicyUID = "mutable-deployment", "mutable-service", "mutable-netpol"
	for _, item := range []struct {
		ids      *framework.UpgradeResources
		replicas int32
	}{{&stable, 1}, {&mutable, 2}} {
		fixture := migrationFixture(item.ids.Name, item.ids.Namespace, item.replicas)
		item.ids.Spec = fixture.Spec
		item.ids.Labels = fixture.Labels
		item.ids.Annotations = fixture.Annotations
		item.ids.Annotations[createOwnershipAnnotation] = "own-create-token"
	}
	mutable.DeploymentReplicas = 2
	mutable.Generation = 2
	mutable.Pods = map[string]framework.PodIdentity{
		"mutable-0": {UID: "mutable-pod-0", Restarts: map[string]int32{}},
		"mutable-1": {UID: "mutable-pod-1", Restarts: map[string]int32{}},
	}
	return State{FormatVersion: StateFormatVersion, CreationAPI: "mcp.x-k8s.io/v1alpha1", RunID: runID, Namespace: upgradeNamespaceName(runID), NamespaceUID: "namespace-uid", OperatorImage: "operator:v1", Stable: stable, Mutable: mutable}
}
