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
	"time"

	mcpv1beta1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1beta1"
	framework "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

const createOwnershipAnnotation = "upgrade-test.mcp.x-k8s.io/create-token"

func createMCPServer(ctx context.Context, cfg *envconf.Config, server *mcpv1beta1.MCPServer) error {
	r := cfg.Client().Resources()
	if err := createMCPServerWith(ctx, server,
		func(ctx context.Context, obj *mcpv1beta1.MCPServer) error { return r.Create(ctx, obj) },
		func(ctx context.Context, name, namespace string, obj *mcpv1beta1.MCPServer) error {
			return r.Get(ctx, name, namespace, obj)
		},
	); err != nil {
		return fmt.Errorf("create MCPServer: %w", err)
	}
	return nil
}

func createMCPServerWith(ctx context.Context, server *mcpv1beta1.MCPServer,
	create func(context.Context, *mcpv1beta1.MCPServer) error,
	get func(context.Context, string, string, *mcpv1beta1.MCPServer) error,
) error {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return fmt.Errorf("create MCPServer ownership token: %w", err)
	}
	if server.Annotations == nil {
		server.Annotations = map[string]string{}
	}
	server.Annotations[createOwnershipAnnotation] = hex.EncodeToString(token[:])
	ownershipToken := server.Annotations[createOwnershipAnnotation]
	var lastErr error
	err := wait.For(func(ctx context.Context) (bool, error) {
		lastErr = create(ctx, server)
		if lastErr == nil {
			return true, nil
		}
		if apierrors.IsAlreadyExists(lastErr) {
			persisted := &mcpv1beta1.MCPServer{}
			if err := get(ctx, server.Name, server.Namespace, persisted); err != nil {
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
		return fmt.Errorf("wait for MCPServer create: %w (last API error: %v)", err, lastErr)
	}
	return nil
}

func sameCreateIntent(want, got *mcpv1beta1.MCPServer) bool {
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

func applyMCPServerDefaults(server *mcpv1beta1.MCPServer) {
	if server.Spec.Config.Path == "" {
		server.Spec.Config.Path = "/mcp"
	}
	for i := range server.Spec.Config.Storage {
		if server.Spec.Config.Storage[i].Permissions == "" {
			server.Spec.Config.Storage[i].Permissions = mcpv1beta1.MountPermissionsReadOnly
		}
	}
}

func waitForMCPServerReady(ctx context.Context, cfg *envconf.Config, namespace, name string) error {
	server := &mcpv1beta1.MCPServer{Name: name, Namespace: namespace}
	return wait.For(conditions.New(cfg.Client().Resources(namespace)).ResourceMatch(server, func(obj k8s.Object) bool {
		current := obj.(*mcpv1beta1.MCPServer)
		verified := framework.GetMCPServerCondition(current, "Verified")
		return framework.MCPServerReadyAtGeneration(current) && verified != nil && verified.Status == metav1.ConditionTrue
	}), wait.WithContext(ctx), wait.WithTimeout(5*time.Minute), wait.WithInterval(time.Second))
}
func scaleAndWait(ctx context.Context, r *resources.Resources, ids framework.UpgradeResources, replicas int32, probe *mcpProbe, service string) error {
	previousGeneration, err := requestReplicaTransition(ctx, r, ids, replicas)
	if err != nil {
		return err
	}
	var lastErr error
	if err := wait.For(func(ctx context.Context) (bool, error) {
		lastErr = framework.CheckMutableReplicaState(ctx, r, ids, previousGeneration, replicas)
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

func requestReplicaTransition(ctx context.Context, r replicaClient, ids framework.UpgradeResources, replicas int32) (int64, error) {
	var previousGeneration int64
	transitionStarted := false
	var lastErr error
	err := wait.For(func(ctx context.Context) (bool, error) {
		server := &mcpv1beta1.MCPServer{}
		lastErr = r.Get(ctx, ids.Name, ids.Namespace, server)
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
		lastErr = r.Update(ctx, server)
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
