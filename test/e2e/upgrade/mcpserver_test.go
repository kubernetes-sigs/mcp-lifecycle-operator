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
	"errors"
	"testing"

	mcpv1beta1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1beta1"
	framework "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

func TestCreateMCPServerRecoversPersistedCreate(t *testing.T) {
	calls := 0
	cfg := createTestConfig(t, interceptor.Funcs{Create: func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.CreateOption) error {
		calls++
		if calls > 1 {
			return c.Create(ctx, obj, opts...)
		}
		persisted := obj.(*mcpv1beta1.MCPServer).DeepCopy()
		persisted.Spec.Config.Path = "/mcp" // Simulate CRD defaulting before persistence.
		if err := c.Create(ctx, persisted, opts...); err != nil {
			return err
		}
		return apierrors.NewTimeoutError("response lost after persistence", 1)
	}})
	server := &mcpv1beta1.MCPServer{}
	server.Name, server.Namespace = "server", "ns"
	if err := createMCPServer(t.Context(), cfg, server); err != nil {
		t.Fatal(err)
	}
	var persisted mcpv1beta1.MCPServer
	if err := cfg.Client().Resources().Get(t.Context(), server.Name, server.Namespace, &persisted); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || persisted.Annotations[createOwnershipAnnotation] == "" || persisted.Spec.Config.Path != "/mcp" {
		t.Fatalf("creates=%d persisted=%+v", calls, persisted)
	}
}

func TestCreateMCPServerRejectsUnrelatedCollision(t *testing.T) {
	server := &mcpv1beta1.MCPServer{}
	server.Name, server.Namespace = "server", "ns"
	unrelated := server.DeepCopy() // Even an identical spec is not proof of ownership.
	cfg := createTestConfig(t, interceptor.Funcs{}, unrelated)
	if err := createMCPServer(t.Context(), cfg, server); err == nil {
		t.Fatal("unrelated same-name/same-spec object was accepted")
	}
}

func TestCreateMCPServerReturnsReadbackError(t *testing.T) {
	readErr := errors.New("API read failed")
	server := &mcpv1beta1.MCPServer{}
	server.Name, server.Namespace = "server", "ns"
	cfg := createTestConfig(t, interceptor.Funcs{
		Get: func(context.Context, crclient.WithWatch, crclient.ObjectKey, crclient.Object, ...crclient.GetOption) error {
			return readErr
		},
	}, server.DeepCopy())
	if err := createMCPServer(t.Context(), cfg, server); !errors.Is(err, readErr) {
		t.Fatalf("readback error was lost: %v", err)
	}
}

func createTestConfig(t *testing.T, funcs interceptor.Funcs, objects ...crclient.Object) *envconf.Config {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := mcpv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	crClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(funcs).Build()
	return envconf.New().WithClient(klient.NewFromCRClient(crClient))
}

type replicaTestClient struct {
	server       mcpv1beta1.MCPServer
	updateErrors []error
	updates      int
	gets         int
	persistError bool
}

func (c *replicaTestClient) Get(_ context.Context, _, _ string, obj k8s.Object) error {
	c.gets++
	*obj.(*mcpv1beta1.MCPServer) = *c.server.DeepCopy()
	return nil
}

func (c *replicaTestClient) Update(_ context.Context, obj k8s.Object, _ ...resources.UpdateOption) error {
	c.updates++
	server := obj.(*mcpv1beta1.MCPServer)
	if len(c.updateErrors) > 0 {
		err := c.updateErrors[0]
		c.updateErrors = c.updateErrors[1:]
		if c.persistError {
			c.server = *server.DeepCopy()
			c.server.Generation++
		}
		return err
	}
	c.server = *server.DeepCopy()
	c.server.Generation++
	return nil
}

func TestRequestReplicaTransitionRetriesConflict(t *testing.T) {
	client := newReplicaTestClient(1)
	client.updateErrors = []error{apierrors.NewConflict(schema.GroupResource{Resource: "mcpservers"}, "server", errors.New("conflict"))}
	generation, err := requestReplicaTransition(t.Context(), client, replicaTestIDs(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if generation != 4 || client.gets != 2 || client.updates != 2 || *client.server.Spec.Runtime.Replicas != 2 || client.server.Generation != 5 {
		t.Fatalf("generation=%d gets=%d updates=%d server=%+v", generation, client.gets, client.updates, client.server)
	}
}

func TestRequestReplicaTransitionRetriesWebhookTimeout(t *testing.T) {
	client := newReplicaTestClient(1)
	client.updateErrors = []error{apierrors.NewTimeoutError("webhook temporarily unavailable", 1)}
	generation, err := requestReplicaTransition(t.Context(), client, replicaTestIDs(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if generation != 4 || client.gets != 2 || client.updates != 2 || *client.server.Spec.Runtime.Replicas != 2 {
		t.Fatalf("generation=%d gets=%d updates=%d server=%+v", generation, client.gets, client.updates, client.server)
	}
}

func TestRequestReplicaTransitionRecoversPersistedTimeout(t *testing.T) {
	client := newReplicaTestClient(1)
	client.updateErrors = []error{apierrors.NewTimeoutError("response lost after persistence", 1)}
	client.persistError = true
	generation, err := requestReplicaTransition(t.Context(), client, replicaTestIDs(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if generation != 4 || client.gets != 2 || client.updates != 1 || client.server.Generation != 5 || *client.server.Spec.Runtime.Replicas != 2 {
		t.Fatalf("generation=%d gets=%d updates=%d server=%+v", generation, client.gets, client.updates, client.server)
	}
}

func TestRequestReplicaTransitionRejectsStartingDesiredReplicas(t *testing.T) {
	client := newReplicaTestClient(2)
	if _, err := requestReplicaTransition(t.Context(), client, replicaTestIDs(), 2); err == nil {
		t.Fatal("already desired replica count was accepted as a transition")
	}
	if client.updates != 0 {
		t.Fatalf("updates=%d, want 0", client.updates)
	}
}

func TestRequestReplicaTransitionRequiresSavedBaseline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*replicaTestClient)
	}{
		{name: "replica rollback", mutate: func(c *replicaTestClient) { one := int32(1); c.server.Spec.Runtime.Replicas = &one }},
		{name: "generation changed", mutate: func(c *replicaTestClient) { c.server.Generation++ }},
		{name: "spec changed", mutate: func(c *replicaTestClient) { c.server.Spec.Config.Port++ }},
		{name: "UID changed", mutate: func(c *replicaTestClient) { c.server.UID = "replacement" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newReplicaTestClient(2)
			expected := replicaBaseline(client.server)
			tc.mutate(client)
			if _, err := requestReplicaTransition(t.Context(), client, replicaTestIDs(), 3, &expected); err == nil {
				t.Fatal("transition accepted a changed saved baseline")
			}
			if client.updates != 0 {
				t.Fatalf("updates=%d, want no write", client.updates)
			}
		})
	}
}

func TestRequestReplicaTransitionAcceptsSavedTwoReplicaBaseline(t *testing.T) {
	client := newReplicaTestClient(2)
	expected := replicaBaseline(client.server)
	generation, err := requestReplicaTransition(t.Context(), client, replicaTestIDs(), 3, &expected)
	if err != nil {
		t.Fatal(err)
	}
	if generation != 4 || client.updates != 1 || *client.server.Spec.Runtime.Replicas != 3 {
		t.Fatalf("generation=%d updates=%d server=%+v", generation, client.updates, client.server)
	}
}

func replicaBaseline(server mcpv1beta1.MCPServer) framework.UpgradeResources {
	return framework.UpgradeResources{
		Name: server.Name, Namespace: server.Namespace, Generation: server.Generation,
		MCPServerUID: string(server.UID), Spec: *server.Spec.DeepCopy(),
	}
}

func newReplicaTestClient(replicas int32) *replicaTestClient {
	return &replicaTestClient{server: mcpv1beta1.MCPServer{
		ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "ns", UID: "server-uid", Generation: 4},
		Spec:       mcpv1beta1.MCPServerSpec{Runtime: mcpv1beta1.RuntimeConfig{Replicas: &replicas}},
	}}
}

func replicaTestIDs() framework.UpgradeResources {
	return framework.UpgradeResources{Name: "server", Namespace: "ns", MCPServerUID: "server-uid"}
}
