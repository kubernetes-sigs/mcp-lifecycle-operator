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

package framework

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/util/retry"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	mcpv1beta1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1beta1"
	mcpcontroller "github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/controller"
	gwproviders "github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/controller/providers"
)

// ContextKey is used to store values in context.
type ContextKey string

const (
	NsKey     ContextKey = "namespace"
	ServerKey ContextKey = "mcpserver"
)

// ServerFromContext extracts the MCPServer stored by SetupMCPServer.
// Returns nil if the server was never stored in context.
func ServerFromContext(ctx context.Context) *mcpv1beta1.MCPServer {
	s, _ := ctx.Value(ServerKey).(*mcpv1beta1.MCPServer)
	return s
}

// SetupMCPServer creates an MCPServer, optionally waits for it to become available,
// and stores it in context. Pass waitForReady=true to block until the server reaches
// Available=True before returning. Creation is retried on transient API errors
// (e.g. conversion-webhook restarts) to avoid flaking on short-lived outages.
func SetupMCPServer(ctx context.Context, t *testing.T, cfg *envconf.Config, name string, waitForReady bool, opts ...MCPServerOption) context.Context {
	t.Helper()
	ns, ok := ctx.Value(NsKey).(string)
	if !ok || ns == "" {
		t.Fatal("namespace not found in context; ensure BeforeEachTest has run")
	}
	r := cfg.Client().Resources()

	server := NewMCPServer(name, ns, opts...)
	webhookRestartBackoff := retry.DefaultBackoff
	webhookRestartBackoff.Steps = 8
	webhookRestartBackoff.Duration = time.Second
	webhookRestartBackoff.Factor = 1.5
	if err := retry.OnError(webhookRestartBackoff, apierrors.IsInternalError, func() error {
		return r.Create(ctx, server)
	}); err != nil {
		t.Fatalf("failed to create MCPServer: %v", err)
	}
	t.Logf("created MCPServer %s/%s", ns, server.Name)

	if waitForReady {
		WaitForMCPServerCondition(ctx, t, r, server, mcpcontroller.ConditionTypeAvailable, metav1.ConditionTrue)
		t.Log("MCPServer is Available")
	}

	return context.WithValue(ctx, ServerKey, server)
}

// WaitForMCPServerCondition polls until the named condition reaches the desired status.
// An optional timeout can be provided; defaults to 3 minutes.
func WaitForMCPServerCondition(ctx context.Context, t *testing.T, r *resources.Resources,
	server *mcpv1beta1.MCPServer, condType string, status metav1.ConditionStatus, timeout ...time.Duration) {
	t.Helper()
	d := 3 * time.Minute
	if len(timeout) > 0 {
		d = timeout[0]
	}
	err := wait.For(
		conditions.New(r).ResourceMatch(server, func(obj k8s.Object) bool {
			s := obj.(*mcpv1beta1.MCPServer)
			for _, c := range s.Status.Conditions {
				if c.Type == condType && c.Status == status {
					return true
				}
			}
			return false
		}),
		wait.WithTimeout(d),
		wait.WithInterval(2*time.Second),
	)
	if err != nil {
		t.Fatalf("MCPServer %s/%s: timed out waiting for %s=%s: %v",
			server.Namespace, server.Name, condType, status, err)
	}
}

// WaitForMCPServerGatewayAddress polls until the MCPServer both reports
// GatewayRegistered=True and has a non-empty status.address.url. The gateway
// address is derived from the binding's status URL, which can still be empty at
// the instant GatewayRegistered flips to True (the gateway address is populated
// by a later reconcile). Waiting only on the condition therefore races the URL
// being set; callers that assert on the address must wait on both.
// An optional timeout can be provided; defaults to 3 minutes.
func WaitForMCPServerGatewayAddress(ctx context.Context, t *testing.T, r *resources.Resources,
	server *mcpv1beta1.MCPServer, timeout ...time.Duration) {
	t.Helper()
	d := 3 * time.Minute
	if len(timeout) > 0 {
		d = timeout[0]
	}
	err := wait.For(
		conditions.New(r).ResourceMatch(server, func(obj k8s.Object) bool {
			s := obj.(*mcpv1beta1.MCPServer)
			registered := false
			for _, c := range s.Status.Conditions {
				if c.Type == "GatewayRegistered" && c.Status == metav1.ConditionTrue {
					registered = true
					break
				}
			}
			return registered && s.Status.Address != nil && s.Status.Address.URL != ""
		}),
		wait.WithContext(ctx),
		wait.WithTimeout(d),
		wait.WithInterval(2*time.Second),
	)
	if err != nil {
		t.Fatalf("MCPServer %s/%s: timed out waiting for GatewayRegistered=True and status.address.url to be set: %v",
			server.Namespace, server.Name, err)
	}
}

// WaitForMCPServerAddressContains polls until the MCPServer's status.address.url
// contains the given substring. Useful for waiting on a ConfigMap change to
// propagate through reconciliation.
func WaitForMCPServerAddressContains(ctx context.Context, t *testing.T, r *resources.Resources,
	server *mcpv1beta1.MCPServer, substring string, timeout ...time.Duration) {
	t.Helper()
	d := 3 * time.Minute
	if len(timeout) > 0 {
		d = timeout[0]
	}
	err := wait.For(
		conditions.New(r).ResourceMatch(server, func(obj k8s.Object) bool {
			s := obj.(*mcpv1beta1.MCPServer)
			return s.Status.Address != nil && strings.Contains(s.Status.Address.URL, substring)
		}),
		wait.WithContext(ctx),
		wait.WithTimeout(d),
		wait.WithInterval(2*time.Second),
	)
	if err != nil {
		t.Fatalf("MCPServer %s/%s: timed out waiting for status.address.url to contain %q: %v",
			server.Namespace, server.Name, substring, err)
	}
}

// WaitForMCPServerReconciledAndReady polls until the controller has reconciled the
// current generation (observedGeneration >= generation) and the server is fully
// ready: both Available=True (workload up) and Verified=True (MCP handshake
// succeeded). Available alone leaves status.address unpublished, so callers that
// assert full readiness must wait on both conditions.
// Use this after mutating the MCPServer spec to avoid seeing stale status from before the update.
func WaitForMCPServerReconciledAndReady(ctx context.Context, t *testing.T, r *resources.Resources,
	server *mcpv1beta1.MCPServer, timeout ...time.Duration) {
	t.Helper()
	d := 3 * time.Minute
	if len(timeout) > 0 {
		d = timeout[0]
	}
	err := wait.For(
		conditions.New(r).ResourceMatch(server, func(obj k8s.Object) bool {
			s := obj.(*mcpv1beta1.MCPServer)
			if s.Status.ObservedGeneration < s.Generation {
				return false
			}
			var available, verified bool
			for _, c := range s.Status.Conditions {
				switch {
				case c.Type == mcpcontroller.ConditionTypeAvailable && c.Status == metav1.ConditionTrue:
					available = true
				case c.Type == mcpcontroller.ConditionTypeVerified && c.Status == metav1.ConditionTrue:
					verified = true
				}
			}
			return available && verified
		}),
		wait.WithTimeout(d),
		wait.WithInterval(2*time.Second),
	)
	if err != nil {
		t.Fatalf("MCPServer %s/%s: timed out waiting for reconciled Available=True and Verified=True: %v",
			server.Namespace, server.Name, err)
	}
}

// WaitForMCPServerReconciled polls until the controller has reconciled the
// current generation (observedGeneration >= generation) without requiring a
// specific Available status. Use this after spec mutations where the pod may not
// become available (e.g. port changes when the container image uses a fixed port).
func WaitForMCPServerReconciled(ctx context.Context, t *testing.T, r *resources.Resources,
	server *mcpv1beta1.MCPServer, timeout ...time.Duration) {
	t.Helper()
	d := 3 * time.Minute
	if len(timeout) > 0 {
		d = timeout[0]
	}
	err := wait.For(
		conditions.New(r).ResourceMatch(server, func(obj k8s.Object) bool {
			s := obj.(*mcpv1beta1.MCPServer)
			return s.Status.ObservedGeneration >= s.Generation
		}),
		wait.WithTimeout(d),
		wait.WithInterval(2*time.Second),
		wait.WithContext(ctx),
	)
	if err != nil {
		t.Fatalf("MCPServer %s/%s: timed out waiting for reconciliation (observedGeneration >= generation): %v",
			server.Namespace, server.Name, err)
	}
}

// WaitForMCPServerConditionReason polls until the named condition reaches the desired status and reason.
// An optional timeout can be provided; defaults to 3 minutes.
func WaitForMCPServerConditionReason(ctx context.Context, t *testing.T, r *resources.Resources,
	server *mcpv1beta1.MCPServer, condType string, status metav1.ConditionStatus, reason string, timeout ...time.Duration) {
	t.Helper()
	d := 3 * time.Minute
	if len(timeout) > 0 {
		d = timeout[0]
	}
	err := wait.For(
		conditions.New(r).ResourceMatch(server, func(obj k8s.Object) bool {
			s := obj.(*mcpv1beta1.MCPServer)
			for _, c := range s.Status.Conditions {
				if c.Type == condType && c.Status == status && c.Reason == reason {
					return true
				}
			}
			return false
		}),
		wait.WithTimeout(d),
		wait.WithInterval(2*time.Second),
	)
	if err != nil {
		t.Fatalf("MCPServer %s/%s: timed out waiting for %s=%s reason=%s: %v",
			server.Namespace, server.Name, condType, status, reason, err)
	}
}

// WaitForMCPServerConditionMessageContains polls until the named condition reaches the desired
// status and reason, and its message contains the given substring.
// An optional timeout can be provided; defaults to 3 minutes.
func WaitForMCPServerConditionMessageContains(ctx context.Context, t *testing.T, r *resources.Resources,
	server *mcpv1beta1.MCPServer, condType string, status metav1.ConditionStatus, reason string,
	messageSubstring string, timeout ...time.Duration) {
	t.Helper()
	d := 3 * time.Minute
	if len(timeout) > 0 {
		d = timeout[0]
	}
	err := wait.For(
		conditions.New(r).ResourceMatch(server, func(obj k8s.Object) bool {
			s := obj.(*mcpv1beta1.MCPServer)
			for _, c := range s.Status.Conditions {
				if c.Type == condType && c.Status == status && c.Reason == reason &&
					strings.Contains(c.Message, messageSubstring) {
					return true
				}
			}
			return false
		}),
		wait.WithTimeout(d),
		wait.WithInterval(2*time.Second),
	)
	if err != nil {
		t.Fatalf("MCPServer %s/%s: timed out waiting for %s=%s reason=%s message containing %q: %v",
			server.Namespace, server.Name, condType, status, reason, messageSubstring, err)
	}
}

// TeardownMCPServer deletes the MCPServer from context and waits for owned
// Deployment and Service to be garbage collected.
func TeardownMCPServer(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
	t.Helper()
	server := ServerFromContext(ctx)
	if server == nil {
		t.Log("no MCPServer found in context, skipping teardown")
		return ctx
	}
	r := cfg.Client().Resources()

	if err := r.Delete(ctx, server); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("failed to delete MCPServer: %v", err)
	}
	t.Logf("deleted MCPServer %s/%s", server.Namespace, server.Name)

	var wg sync.WaitGroup
	gcErrors := make(chan string, 3)

	wg.Add(3)
	go func() {
		defer wg.Done()
		dep := &appsv1.Deployment{
			Name: server.Name, Namespace: server.Namespace,
		}
		if err := wait.For(
			conditions.New(r).ResourceDeleted(dep),
			wait.WithTimeout(1*time.Minute),
			wait.WithInterval(2*time.Second),
			wait.WithContext(ctx),
		); err != nil {
			gcErrors <- fmt.Sprintf("Deployment was not garbage collected: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		svc := &corev1.Service{
			Name: server.Name, Namespace: server.Namespace,
		}
		if err := wait.For(
			conditions.New(r).ResourceDeleted(svc),
			wait.WithTimeout(1*time.Minute),
			wait.WithInterval(2*time.Second),
			wait.WithContext(ctx),
		); err != nil {
			gcErrors <- fmt.Sprintf("Service was not garbage collected: %v", err)
		}
	}()
	go func() {
		defer wg.Done()
		netpol := &networkingv1.NetworkPolicy{
			Name: server.Name, Namespace: server.Namespace,
		}
		if err := wait.For(
			conditions.New(r).ResourceDeleted(netpol),
			wait.WithTimeout(1*time.Minute),
			wait.WithInterval(2*time.Second),
			wait.WithContext(ctx),
		); err != nil {
			gcErrors <- fmt.Sprintf("NetworkPolicy was not garbage collected: %v", err)
		}
	}()
	wg.Wait()
	close(gcErrors)

	for msg := range gcErrors {
		t.Error(msg)
	}
	if t.Failed() {
		return ctx
	}

	t.Log("Deployment, Service, and NetworkPolicy were garbage collected")
	return ctx
}

// WaitForEndpointsReady waits until the named Service has at least one ready
// endpoint in its EndpointSlice. The API server proxy returns 503 until
// endpoints are propagated, so callers that use the proxy should wait first.
func WaitForEndpointsReady(ctx context.Context, t *testing.T, cfg *envconf.Config, namespace, name string) {
	t.Helper()
	r := cfg.Client().Resources(namespace)

	err := wait.For(func(ctx context.Context) (done bool, err error) {
		var slices discoveryv1.EndpointSliceList
		if err := r.List(ctx, &slices,
			resources.WithLabelSelector(fmt.Sprintf("kubernetes.io/service-name=%s", name)),
		); err != nil {
			return false, err
		}
		for _, slice := range slices.Items {
			for _, ep := range slice.Endpoints {
				if ep.Conditions.Ready != nil && *ep.Conditions.Ready {
					return true, nil
				}
			}
		}
		return false, nil
	},
		wait.WithTimeout(1*time.Minute),
		wait.WithInterval(2*time.Second),
		wait.WithContext(ctx),
	)
	if err != nil {
		t.Fatalf("endpoints for Service %s/%s never became ready: %v", namespace, name, err)
	}
	t.Logf("Service %s/%s has ready endpoints", namespace, name)
}

// CreateGatewayConfigMap creates a ConfigMap with gateway integration settings.
func CreateGatewayConfigMap(ctx context.Context, t *testing.T, cfg *envconf.Config,
	name, namespace string, configData map[string]string) {
	t.Helper()
	cm := &corev1.ConfigMap{
		Name:      name,
		Namespace: namespace,
		Data:      configData,
	}
	if err := cfg.Client().Resources().Create(ctx, cm); err != nil {
		t.Fatalf("failed to create gateway ConfigMap: %v", err)
	}
	t.Logf("created gateway ConfigMap %s/%s", namespace, name)
}

// UpdateGatewayConfigMap updates an existing gateway ConfigMap's data using
// a read-modify-write loop with automatic retry on conflict.
func UpdateGatewayConfigMap(ctx context.Context, t *testing.T, cfg *envconf.Config,
	name, namespace string, data map[string]string) {
	t.Helper()
	r := cfg.Client().Resources()
	cm := &corev1.ConfigMap{
		Name:      name,
		Namespace: namespace,
	}
	UpdateWithRetry(ctx, t, r, cm, func(c *corev1.ConfigMap) {
		c.Data = data
	})
	t.Logf("updated gateway ConfigMap %s/%s", namespace, name)
}

const defaultListenerName = "http"

// WaitForGatewayAddress polls until the Gateway has a LoadBalancer address,
// using the same address-type preference as the controller.
func WaitForGatewayAddress(ctx context.Context, t *testing.T, r *resources.Resources, name, namespace string) string {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for {
		addr, err := gwproviders.GatewayAddress(ctx, r.GetControllerRuntimeClient(), name, namespace)
		if err != nil {
			t.Fatalf("failed to read Gateway %s/%s: %v", namespace, name, err)
		}
		if addr != "" {
			// Cloud providers (e.g. AWS ELB) assign hostname-based
			// LoadBalancer addresses that may take time to propagate
			// in DNS. Wait for resolution before returning.
			if net.ParseIP(addr) == nil {
				dnsTimeout := 15 * time.Minute
				if v := os.Getenv("E2E_DNS_TIMEOUT"); v != "" {
					if d, err := time.ParseDuration(v); err == nil {
						dnsTimeout = d
					}
				}
				dnsDeadline := time.Now().Add(dnsTimeout)
				t.Logf("waiting for DNS resolution of %s ...", addr)
				for {
					lookupCtx, lookupCancel := context.WithTimeout(ctx, 10*time.Second)
					_, err := net.DefaultResolver.LookupHost(lookupCtx, addr)
					lookupCancel()
					if err == nil {
						t.Logf("DNS resolved %s", addr)
						break
					}
					if time.Now().After(dnsDeadline) {
						t.Fatalf("timed out waiting for DNS resolution of gateway address %s", addr)
					}
					select {
					case <-ctx.Done():
						t.Fatalf("context cancelled while waiting for DNS resolution of %s", addr)
					case <-time.After(5 * time.Second):
					}
				}
			}
			return addr
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for Gateway %s/%s to receive a LoadBalancer address", namespace, name)
		}
		time.Sleep(2 * time.Second)
	}
}

// DiscoverGateway reads an existing Gateway and returns its first listener name
// and gateway class name. The gateway is expected to have been created by
// lifecycle hooks.
func DiscoverGateway(ctx context.Context, t *testing.T, cfg *envconf.Config,
	name, namespace string) (listenerName, gatewayClassName string) {
	t.Helper()
	r := cfg.Client().Resources()
	gw := &gatewayv1.Gateway{}
	if err := r.Get(ctx, name, namespace, gw); err != nil {
		t.Fatalf("failed to read Gateway %s/%s: %v", namespace, name, err)
	}
	gatewayClassName = string(gw.Spec.GatewayClassName)
	listenerName = defaultListenerName
	if len(gw.Spec.Listeners) > 0 {
		listenerName = string(gw.Spec.Listeners[0].Name)
	}
	t.Logf("discovered Gateway %s/%s (class=%s, listener=%s)", namespace, name, gatewayClassName, listenerName)
	return listenerName, gatewayClassName
}

// WaitForBindingRegistered polls until the MCPGatewayBinding's Registered condition
// matches the desired status. An optional timeout can be provided; defaults to 3 minutes.
func WaitForBindingRegistered(ctx context.Context, t *testing.T, r *resources.Resources,
	binding *mcpv1alpha1.MCPGatewayBinding, status metav1.ConditionStatus, timeout ...time.Duration) {
	t.Helper()
	d := 3 * time.Minute
	if len(timeout) > 0 {
		d = timeout[0]
	}
	err := wait.For(
		conditions.New(r).ResourceMatch(binding, func(obj k8s.Object) bool {
			b := obj.(*mcpv1alpha1.MCPGatewayBinding)
			for _, c := range b.Status.Conditions {
				if c.Type == "Registered" && c.Status == status {
					return true
				}
			}
			return false
		}),
		wait.WithContext(ctx),
		wait.WithTimeout(d),
		wait.WithInterval(2*time.Second),
	)
	if err != nil {
		t.Fatalf("MCPGatewayBinding %s/%s: timed out waiting for Registered=%s: %v",
			binding.Namespace, binding.Name, status, err)
	}
}

// WaitForBindingDeleted polls until the MCPGatewayBinding is deleted.
func WaitForBindingDeleted(ctx context.Context, t *testing.T, r *resources.Resources,
	binding *mcpv1alpha1.MCPGatewayBinding, timeout ...time.Duration) {
	t.Helper()
	d := 1 * time.Minute
	if len(timeout) > 0 {
		d = timeout[0]
	}
	err := wait.For(
		conditions.New(r).ResourceDeleted(binding),
		wait.WithContext(ctx),
		wait.WithTimeout(d),
		wait.WithInterval(2*time.Second),
	)
	if err != nil {
		t.Fatalf("MCPGatewayBinding %s/%s: timed out waiting for deletion: %v",
			binding.Namespace, binding.Name, err)
	}
}

// UpdateWithRetry performs a read-modify-write loop with automatic retry on
// conflict. The mutate callback receives the freshly-fetched object so the
// caller always modifies the latest resourceVersion.
func UpdateWithRetry[T k8s.Object](ctx context.Context, t *testing.T, r *resources.Resources,
	obj T, mutate func(T)) {
	t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := r.Get(ctx, obj.GetName(), obj.GetNamespace(), obj); err != nil {
			return err
		}
		mutate(obj)
		return r.Update(ctx, obj)
	})
	if err != nil {
		t.Fatalf("failed to update %s/%s after retries: %v",
			obj.GetNamespace(), obj.GetName(), err)
	}
}

// DumpDiagnostics logs cluster state for debugging when a test fails.
func DumpDiagnostics(ctx context.Context, t *testing.T, cfg *envconf.Config, ns string) {
	t.Helper()
	t.Log("=== DIAGNOSTICS DUMP (test failed) ===")
	defer t.Log("=== END DIAGNOSTICS ===")

	client, err := cfg.NewClient()
	if err != nil {
		t.Logf("cannot collect diagnostics: %v", err)
		return
	}
	r := client.Resources(ns)

	var servers mcpv1.MCPServerList
	if err := r.List(ctx, &servers); err == nil {
		for _, s := range servers.Items {
			t.Logf("MCPServer %s/%s generation=%d observedGeneration=%d",
				s.Namespace, s.Name, s.Generation, s.Status.ObservedGeneration)
			if s.Status.Address != nil {
				t.Logf("  address: %s", s.Status.Address.URL)
			}
			for _, c := range s.Status.Conditions {
				t.Logf("  condition %s=%s reason=%s message=%q",
					c.Type, c.Status, c.Reason, c.Message)
			}
		}
	}

	var bindings mcpv1alpha1.MCPGatewayBindingList
	if err := r.List(ctx, &bindings); err == nil {
		for _, b := range bindings.Items {
			t.Logf("MCPGatewayBinding %s/%s provider=%s mcpServerRef=%s",
				b.Namespace, b.Name, b.Spec.Provider, b.Spec.MCPServerRef)
			for _, c := range b.Status.Conditions {
				t.Logf("  condition %s=%s reason=%s message=%q",
					c.Type, c.Status, c.Reason, c.Message)
			}
		}
	}

	var httpRoutes gatewayv1.HTTPRouteList
	if err := r.List(ctx, &httpRoutes); err == nil {
		for _, hr := range httpRoutes.Items {
			t.Logf("HTTPRoute %s/%s parentRefs=%d rules=%d",
				hr.Namespace, hr.Name, len(hr.Spec.ParentRefs), len(hr.Spec.Rules))
		}
	}

	var deployments appsv1.DeploymentList
	if err := r.List(ctx, &deployments); err == nil {
		for _, d := range deployments.Items {
			desired := int32(1)
			if d.Spec.Replicas != nil {
				desired = *d.Spec.Replicas
			}
			t.Logf("Deployment %s replicas=%d/%d available=%d",
				d.Name, d.Status.ReadyReplicas, desired, d.Status.AvailableReplicas)
		}
	}

	var pods corev1.PodList
	if err := r.List(ctx, &pods); err == nil {
		for _, p := range pods.Items {
			t.Logf("Pod %s phase=%s", p.Name, p.Status.Phase)
			for _, cs := range p.Status.ContainerStatuses {
				t.Logf("  container %s ready=%v restarts=%d", cs.Name, cs.Ready, cs.RestartCount)
				if cs.State.Waiting != nil {
					t.Logf("    waiting: %s - %s", cs.State.Waiting.Reason, cs.State.Waiting.Message)
				}
			}
		}
	}

	var events corev1.EventList
	if err := r.List(ctx, &events); err == nil {
		for _, e := range events.Items {
			t.Logf("Event %s %s/%s: %s - %s",
				e.Type, e.InvolvedObject.Kind, e.InvolvedObject.Name,
				e.Reason, e.Message)
		}
	}

	t.Log("--- controller-manager logs ---")
	opRef, err := defaultRegistry.discoverOperatorOnce(ctx, cfg)
	if err != nil {
		t.Logf("cannot discover operator for diagnostics: %v", err)
		return
	}
	controllerNs := opRef.Namespace
	rCtrl := client.Resources(controllerNs)
	var ctrlPods corev1.PodList
	if err := rCtrl.List(ctx, &ctrlPods); err != nil {
		t.Logf("cannot list pods in %s for diagnostics: %v", controllerNs, err)
		return
	}
	coreClient, err := corev1client.NewForConfig(client.RESTConfig())
	if err != nil {
		t.Logf("cannot create pod log client for diagnostics: %v", err)
		return
	}

	podsClient := coreClient.Pods(controllerNs)
	tailLines := int64(50)
	for _, p := range ctrlPods.Items {
		if p.Status.Phase != corev1.PodRunning {
			continue
		}
		for _, container := range p.Spec.Containers {
			logs, err := readPodLogs(ctx, podsClient, p.Name, &corev1.PodLogOptions{
				Container: container.Name,
				TailLines: &tailLines,
			})
			if err != nil {
				t.Logf("cannot collect logs for pod %s/%s container %s: %v", controllerNs, p.Name, container.Name, err)
				continue
			}
			t.Logf("Pod %s/%s container %s (last %d lines):\n%s", controllerNs, p.Name, container.Name, tailLines, logs)
		}
	}
}
