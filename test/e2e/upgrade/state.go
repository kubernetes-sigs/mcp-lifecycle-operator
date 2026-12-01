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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
)

const (
	stateDataKey     = "state.json"
	runIDAnnotation  = "upgrade-test.mcp.x-k8s.io/run-id"
	runIDLabel       = "upgrade-test.mcp.x-k8s.io/run-hash"
	defaultStateNS   = "default"
	defaultStateName = "mcp-upgrade-test-state"
)

type stateEnvelope struct {
	Version int   `json:"version"`
	State   State `json:"state"`
}

func ensureStateAvailable(ctx context.Context, client kubernetes.Interface) error {
	namespace, name := stateLocation()
	_, err := client.CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check upgrade state ConfigMap %s/%s: %w", namespace, name, err)
	}
	return fmt.Errorf("upgrade state ConfigMap %s/%s already contains a prepared run", namespace, name)
}

// SaveState atomically creates the agreed state ConfigMap. Existing state is
// never overwritten; an ambiguous successful Create is accepted only after an
// exact readback of this invocation's payload.
func SaveState(ctx context.Context, client kubernetes.Interface, state State) error {
	if err := validateState(state); err != nil {
		return err
	}
	payload, err := json.Marshal(stateEnvelope{Version: StateFormatVersion, State: state})
	if err != nil {
		return fmt.Errorf("encode upgrade state: %w", err)
	}
	if len(payload) > 900*1024 {
		return fmt.Errorf("upgrade state is too large for a ConfigMap: %d bytes", len(payload))
	}
	namespace, name := stateLocation()
	metadata := metav1.ObjectMeta{Namespace: namespace, Name: name, Annotations: map[string]string{runIDAnnotation: state.RunID}}
	cm := &corev1.ConfigMap{ObjectMeta: metadata, Data: map[string]string{stateDataKey: string(payload)}}
	_, err = client.CoreV1().ConfigMaps(namespace).Create(ctx, cm, metav1.CreateOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsTimeout(err) && !apierrors.IsServerTimeout(err) && !apierrors.IsServiceUnavailable(err) && !apierrors.IsInternalError(err) {
		return fmt.Errorf("create upgrade state ConfigMap %s/%s: %w", namespace, name, err)
	}
	persisted, getErr := client.CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
	if getErr == nil && persisted.Annotations[runIDAnnotation] == state.RunID && persisted.Data[stateDataKey] == string(payload) {
		return nil
	}
	return fmt.Errorf("create upgrade state ConfigMap %s/%s had ambiguous result: %w (readback: %v)", namespace, name, err, getErr)
}

// LoadState requires an independently supplied run ID and validates the entire
// record before returning it to callers.
func LoadState(ctx context.Context, client kubernetes.Interface, expectedRunID string) (State, error) {
	var zero State
	if expectedRunID == "" {
		return zero, fmt.Errorf("UPGRADE_TEST_RUN_ID is required")
	}
	namespace, name := stateLocation()
	cm, err := client.CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return zero, fmt.Errorf("load upgrade state ConfigMap %s/%s: %w", namespace, name, err)
	}
	if cm.Annotations[runIDAnnotation] != expectedRunID {
		return zero, fmt.Errorf("upgrade state ConfigMap run ID does not match expected run %q", expectedRunID)
	}
	payload, ok := cm.Data[stateDataKey]
	if !ok {
		return zero, fmt.Errorf("upgrade state ConfigMap has no %q data", stateDataKey)
	}
	var envelope stateEnvelope
	if err := json.Unmarshal([]byte(payload), &envelope); err != nil {
		return zero, fmt.Errorf("decode upgrade state: %w", err)
	}
	if envelope.Version != StateFormatVersion || envelope.State.FormatVersion != StateFormatVersion {
		return zero, fmt.Errorf("unsupported upgrade state envelope version %d / record version %d", envelope.Version, envelope.State.FormatVersion)
	}
	if envelope.State.RunID != expectedRunID {
		return zero, fmt.Errorf("upgrade state payload run ID does not match expected run %q", expectedRunID)
	}
	if err := validateState(envelope.State); err != nil {
		return zero, fmt.Errorf("invalid upgrade state: %w", err)
	}
	return envelope.State, nil
}

func stateLocation() (string, string) {
	ns, name := os.Getenv("UPGRADE_TEST_STATE_NAMESPACE"), os.Getenv("UPGRADE_TEST_STATE_NAME")
	if ns == "" {
		ns = defaultStateNS
	}
	if name == "" {
		name = defaultStateName
	}
	return ns, name
}

func runLabel(runID string) string {
	sum := sha256.Sum256([]byte(runID))
	return hex.EncodeToString(sum[:12])
}

func createOwnedNamespace(ctx context.Context, client kubernetes.Interface, runID string) (*corev1.Namespace, error) {
	name := "mcp-upgrade-" + runLabel(runID)[:12]
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, fmt.Errorf("create namespace ownership token: %w", err)
	}
	ownershipToken := hex.EncodeToString(token[:])
	metadata := metav1.ObjectMeta{
		Name: name, Labels: map[string]string{runIDLabel: runLabel(runID)},
		Annotations: map[string]string{runIDAnnotation: runID, createOwnershipAnnotation: ownershipToken},
	}
	ns := &corev1.Namespace{ObjectMeta: metadata}
	created, err := client.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{})
	if err == nil {
		return created, nil
	}
	if !apierrors.IsTimeout(err) && !apierrors.IsServerTimeout(err) && !apierrors.IsServiceUnavailable(err) && !apierrors.IsInternalError(err) {
		return nil, fmt.Errorf("create owned upgrade namespace: %w", err)
	}
	persisted, getErr := client.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if getErr == nil && persisted.Annotations[runIDAnnotation] == runID && persisted.Labels[runIDLabel] == runLabel(runID) && persisted.Annotations[createOwnershipAnnotation] == ownershipToken {
		return persisted, nil
	}
	return nil, fmt.Errorf("create owned upgrade namespace had ambiguous result: %w (readback: %v)", err, getErr)
}

func deleteOwnedNamespace(ctx context.Context, client kubernetes.Interface, state State) error {
	clientNS := client.CoreV1().Namespaces()
	ns, err := clientNS.Get(ctx, state.Namespace, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("verify owned upgrade namespace: %w", err)
	}
	if string(ns.UID) != state.NamespaceUID || ns.Annotations[runIDAnnotation] != state.RunID || ns.Labels[runIDLabel] != runLabel(state.RunID) {
		return fmt.Errorf("refusing to delete namespace %q because its UID or run ownership changed", state.Namespace)
	}
	uid := types.UID(state.NamespaceUID)
	if err := clientNS.Delete(ctx, state.Namespace, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete owned upgrade namespace %q: %w", state.Namespace, err)
	}
	if err := wait.PollUntilContextTimeout(ctx, time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		current, err := clientNS.Get(ctx, state.Namespace, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if current.UID != uid {
			return false, fmt.Errorf("namespace %q was replaced during deletion", state.Namespace)
		}
		return false, nil
	}); err != nil {
		return fmt.Errorf("wait for owned namespace %q cleanup: %w", state.Namespace, err)
	}
	return nil
}

func deleteOwnedState(ctx context.Context, client kubernetes.Interface, state State) error {
	namespace, name := stateLocation()
	configMaps := client.CoreV1().ConfigMaps(namespace)
	cm, err := configMaps.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("verify upgrade state ConfigMap before deletion: %w", err)
	}
	if cm.Annotations[runIDAnnotation] != state.RunID {
		return fmt.Errorf("refusing to delete state ConfigMap owned by another run")
	}
	var envelope stateEnvelope
	if err := json.Unmarshal([]byte(cm.Data[stateDataKey]), &envelope); err != nil || envelope.State.NamespaceUID != state.NamespaceUID || envelope.State.RunID != state.RunID {
		return fmt.Errorf("refusing to delete state ConfigMap whose saved ownership does not match the completed run")
	}
	uid := cm.UID
	if err := configMaps.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete upgrade state ConfigMap: %w", err)
	}
	return nil
}
