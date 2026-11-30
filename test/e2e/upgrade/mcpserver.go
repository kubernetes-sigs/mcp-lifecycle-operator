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
	"time"

	mcpv1beta1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1beta1"
	framework "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

func createMCPServer(ctx context.Context, cfg *envconf.Config, server *mcpv1beta1.MCPServer) error {
	if err := waitForAPIWrite(ctx, func(ctx context.Context) error {
		return cfg.Client().Resources().Create(ctx, server)
	}); err != nil {
		return fmt.Errorf("create probe MCPServer: %w", err)
	}
	return nil
}

// Deployment readiness can precede webhook readiness, both during initial
// installation and after rollout. Only phase setup writes wait for admission;
// availability samples remain single-attempt so they cannot conceal outages.
func waitForAPIWrite(ctx context.Context, write func(context.Context) error) error {
	var lastErr error
	err := wait.For(func(ctx context.Context) (bool, error) {
		lastErr = write(ctx)
		if lastErr == nil {
			return true, nil
		}
		if apierrors.IsInternalError(lastErr) || apierrors.IsServiceUnavailable(lastErr) ||
			apierrors.IsTimeout(lastErr) || apierrors.IsServerTimeout(lastErr) || apierrors.IsConflict(lastErr) {
			return false, nil
		}
		return false, lastErr
	}, wait.WithContext(ctx), wait.WithTimeout(2*time.Minute), wait.WithInterval(time.Second))
	if err != nil {
		return fmt.Errorf("wait for API write: %w (last API error: %v)", err, lastErr)
	}
	return nil
}

func waitForMCPServerReady(ctx context.Context, cfg *envconf.Config, namespace, name string) error {
	server := &mcpv1beta1.MCPServer{Name: name, Namespace: namespace}
	return wait.For(conditions.New(cfg.Client().Resources(namespace)).ResourceMatch(server, func(obj k8s.Object) bool {
		current := obj.(*mcpv1beta1.MCPServer)
		verified := framework.GetMCPServerCondition(current, "Verified")
		return framework.MCPServerReadyAtGeneration(current) && verified != nil && verified.Status == metav1.ConditionTrue
	}), wait.WithContext(ctx), wait.WithTimeout(5*time.Minute), wait.WithInterval(time.Second))
}
