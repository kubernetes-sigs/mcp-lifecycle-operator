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

func TestEnsureStateAvailable(t *testing.T) {
	t.Setenv("UPGRADE_TEST_STATE_NAMESPACE", "state-ns")
	t.Setenv("UPGRADE_TEST_STATE_NAME", "state")
	client := fake.NewSimpleClientset()
	if err := ensureStateAvailable(context.Background(), client); err != nil {
		t.Fatalf("empty state location rejected: %v", err)
	}
	metadata := metav1.ObjectMeta{Name: "state"}
	_, err := client.CoreV1().ConfigMaps("state-ns").Create(context.Background(), &corev1.ConfigMap{ObjectMeta: metadata}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureStateAvailable(context.Background(), client); err == nil {
		t.Fatal("occupied state location accepted")
	}
}

func TestUpgradeStateConfigMapRoundTripAndNoOverwrite(t *testing.T) {
	t.Setenv("UPGRADE_TEST_STATE_NAMESPACE", "state-ns")
	t.Setenv("UPGRADE_TEST_STATE_NAME", "state")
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
	if err := SaveState(context.Background(), client, validTestState("run-b")); err == nil {
		t.Fatal("SaveState overwrote an existing prepared run")
	}
	if _, err := LoadState(context.Background(), client, "other-run"); err == nil {
		t.Fatal("LoadState accepted a mismatched expected run ID")
	}
}

func TestSaveStateAcceptsAmbiguousCreateOnlyAfterExactReadback(t *testing.T) {
	t.Setenv("UPGRADE_TEST_STATE_NAMESPACE", "state-ns")
	t.Setenv("UPGRADE_TEST_STATE_NAME", "state")
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		cm := action.(ktesting.CreateAction).GetObject().(*corev1.ConfigMap)
		if err := client.Tracker().Create(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, cm, "state-ns"); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewTimeoutError("response lost after write", 1)
	})
	if err := SaveState(context.Background(), client, validTestState("run-a")); err != nil {
		t.Fatalf("exact own-write readback was not accepted: %v", err)
	}
}

func TestLoadStateRejectsMalformedAndUnsupportedRecords(t *testing.T) {
	t.Setenv("UPGRADE_TEST_STATE_NAMESPACE", "state-ns")
	t.Setenv("UPGRADE_TEST_STATE_NAME", "state")
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{"malformed", "{"},
		{"wrong version", `{"version":2,"state":{"formatVersion":2}}`},
		{"incomplete baseline", `{"version":1,"state":{"formatVersion":1,"runID":"run-a","namespace":"ns","namespaceUID":"uid"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metadata := metav1.ObjectMeta{Namespace: "state-ns", Name: "state", Annotations: map[string]string{runIDAnnotation: "run-a"}}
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
				if err != nil || ns.Annotations[createOwnershipAnnotation] == "" {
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
	metadata := metav1.ObjectMeta{
		Name: "owned", UID: types.UID("replacement-uid"),
		Labels:      map[string]string{runIDLabel: runLabel("run-a")},
		Annotations: map[string]string{runIDAnnotation: "run-a"},
	}
	client := fake.NewSimpleClientset(&corev1.Namespace{ObjectMeta: metadata})
	state := validTestState("run-a")
	state.Namespace, state.NamespaceUID = "owned", "old-uid"
	if err := deleteOwnedNamespace(context.Background(), client, state); err == nil {
		t.Fatal("UID-mismatched namespace was deleted")
	}
	if _, err := client.CoreV1().Namespaces().Get(context.Background(), "owned", metav1.GetOptions{}); err != nil {
		t.Fatalf("replacement namespace was touched: %v", err)
	}
}

func validTestState(runID string) State {
	ids := framework.UpgradeResources{
		Namespace: "mcp-upgrade-test", Name: "server", Generation: 1,
		Spec:         framework.NewMCPServer("server", "mcp-upgrade-test", framework.WithReplicas(1)).Spec,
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
	two := int32(2)
	mutable.Spec.Runtime.Replicas = &two
	mutable.DeploymentReplicas = 2
	mutable.Generation = 2
	mutable.Pods = map[string]framework.PodIdentity{
		"mutable-0": {UID: "mutable-pod-0", Restarts: map[string]int32{}},
		"mutable-1": {UID: "mutable-pod-1", Restarts: map[string]int32{}},
	}
	return State{FormatVersion: StateFormatVersion, RunID: runID, Namespace: "mcp-upgrade-test", NamespaceUID: "namespace-uid", Stable: stable, Mutable: mutable}
}
