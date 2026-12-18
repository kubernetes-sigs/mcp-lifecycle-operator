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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	framework "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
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
			return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "mcpservers"}, obj.GetName())
		}
		persisted := obj.(*unstructured.Unstructured).DeepCopy()
		persisted.SetAPIVersion("mcp.x-k8s.io/v1beta1")
		if err := unstructured.SetNestedField(persisted.Object, "/mcp", "spec", "config", "path"); err != nil {
			return err
		}
		if err := c.Create(ctx, persisted, opts...); err != nil {
			return err
		}
		return apierrors.NewTimeoutError("response lost after persistence", 1)
	}})
	server := &mcpv1.MCPServer{}
	server.Name, server.Namespace = "server", "ns"
	if _, err := createMCPServer(t.Context(), cfg, server, schema.FromAPIVersionAndKind("mcp.x-k8s.io/v1alpha1", "MCPServer"), "mcp.x-k8s.io/v1beta1"); err != nil {
		t.Fatal(err)
	}
	persisted := unstructured.Unstructured{}
	persisted.SetGroupVersionKind(schema.FromAPIVersionAndKind("mcp.x-k8s.io/v1beta1", "MCPServer"))
	if err := cfg.Client().Resources().Get(t.Context(), server.Name, server.Namespace, &persisted); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || persisted.GetAnnotations()[createOwnershipAnnotation] == "" || persisted.Object["spec"].(map[string]any)["config"].(map[string]any)["path"] != "/mcp" {
		t.Fatalf("creates=%d persisted=%+v", calls, persisted)
	}
}

func TestCreateMCPServerRejectsUnrelatedCollision(t *testing.T) {
	server := &mcpv1.MCPServer{}
	server.Name, server.Namespace = "server", "ns"
	unrelated := server.DeepCopy() // Even an identical spec is not proof of ownership.
	cfg := createTestConfig(t, interceptor.Funcs{}, unrelated)
	if _, err := createMCPServer(t.Context(), cfg, server, schema.FromAPIVersionAndKind("mcp.x-k8s.io/v1alpha1", "MCPServer"), "mcp.x-k8s.io/v1beta1"); err == nil {
		t.Fatal("unrelated same-name/same-spec object was accepted")
	}
}

func TestCreateMCPServerReturnsReadbackError(t *testing.T) {
	readErr := errors.New("API read failed")
	server := &mcpv1.MCPServer{}
	server.Name, server.Namespace = "server", "ns"
	cfg := createTestConfig(t, interceptor.Funcs{
		Get: func(context.Context, crclient.WithWatch, crclient.ObjectKey, crclient.Object, ...crclient.GetOption) error {
			return readErr
		},
	}, server.DeepCopy())
	if _, err := createMCPServer(t.Context(), cfg, server, schema.FromAPIVersionAndKind("mcp.x-k8s.io/v1alpha1", "MCPServer"), "mcp.x-k8s.io/v1beta1"); !errors.Is(err, readErr) {
		t.Fatalf("readback error was lost: %v", err)
	}
}

func TestCreateMCPServerUsesOldestAPIOverHTTP(t *testing.T) {
	var writesMu sync.Mutex
	var unexpected []string
	var accepted int
	recordUnexpected := func(message string) {
		writesMu.Lock()
		defer writesMu.Unlock()
		unexpected = append(unexpected, message)
	}
	groupDiscovery := func() metav1.APIGroup {
		group := metav1.APIGroup{Name: "mcp.x-k8s.io", PreferredVersion: metav1.GroupVersionForDiscovery{
			GroupVersion: "mcp.x-k8s.io/v1", Version: "v1",
		}}
		for _, version := range []string{"v1alpha1", "v1beta1", "v1"} {
			group.Versions = append(group.Versions, metav1.GroupVersionForDiscovery{
				GroupVersion: "mcp.x-k8s.io/" + version, Version: version,
			})
		}
		return group
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"APIVersions","versions":["v1"]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"v1","resources":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/apis":
			_ = json.NewEncoder(w).Encode(metav1.APIGroupList{
				APIVersion: "v1", Kind: "APIGroupList",
				Groups: []metav1.APIGroup{groupDiscovery()},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/apis/mcp.x-k8s.io":
			group := groupDiscovery()
			group.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "APIGroup"}
			_ = json.NewEncoder(w).Encode(group)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/apis/mcp.x-k8s.io/"):
			version := strings.TrimPrefix(r.URL.Path, "/apis/mcp.x-k8s.io/")
			_ = json.NewEncoder(w).Encode(metav1.APIResourceList{
				APIVersion: "v1", Kind: "APIResourceList",
				GroupVersion: "mcp.x-k8s.io/" + version,
				APIResources: []metav1.APIResource{{Name: "mcpservers", Kind: "MCPServer", Namespaced: true}},
			})
		case r.Method == http.MethodPost:
			body := &mcpv1.MCPServer{}
			if err := json.NewDecoder(r.Body).Decode(body); err != nil {
				recordUnexpected(fmt.Sprintf("POST %s: invalid JSON: %v", r.URL.Path, err))
				http.Error(w, "invalid JSON", http.StatusBadRequest)
				return
			}
			apiVersion, kind := body.APIVersion, body.Kind
			wantPath := "/apis/mcp.x-k8s.io/v1alpha1/namespaces/ns/mcpservers"
			if r.URL.Path != wantPath || apiVersion != "mcp.x-k8s.io/v1alpha1" || kind != "MCPServer" {
				recordUnexpected(fmt.Sprintf("POST %s apiVersion=%q kind=%q, want POST %s apiVersion=mcp.x-k8s.io/v1alpha1 kind=MCPServer", r.URL.Path, apiVersion, kind, wantPath))
				http.Error(w, "unexpected MCPServer write", http.StatusBadRequest)
				return
			}
			if !sameCreateIntent(migrationFixture("server", "ns", 1), body) || body.Annotations[createOwnershipAnnotation] == "" {
				recordUnexpected("POST lost original fixture spec or ownership")
				http.Error(w, "lost fixture intent", http.StatusBadRequest)
				return
			}
			writesMu.Lock()
			accepted++
			writesMu.Unlock()
			body.UID = "created-server-uid"
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(body)
		default:
			if r.Method != http.MethodGet {
				recordUnexpected(fmt.Sprintf("%s %s", r.Method, r.URL.Path))
			}
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// An empty scheme proves historical Go API packages are not required.
	client, err := crclient.New(&rest.Config{Host: server.URL}, crclient.Options{Scheme: runtime.NewScheme()})
	if err != nil {
		t.Fatal(err)
	}
	cfg := envconf.New().WithClient(klient.NewFromCRClient(client))
	creation, pre, err := discoverBaseAPIs(t.Context(), &rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	creationAPI, err := createMCPServer(t.Context(), cfg, migrationFixture("server", "ns", 1), creation, pre)
	if err != nil {
		writesMu.Lock()
		defer writesMu.Unlock()
		t.Fatalf("create MCPServer: %v; unexpected writes: %v", err, unexpected)
	}
	writesMu.Lock()
	defer writesMu.Unlock()
	if creationAPI != "mcp.x-k8s.io/v1alpha1" {
		t.Fatalf("creation API=%q, want mcp.x-k8s.io/v1alpha1", creationAPI)
	}
	if len(unexpected) != 0 || accepted != 1 {
		t.Fatalf("unexpected writes=%v, accepted writes=%d; want exactly one expected POST", unexpected, accepted)
	}
}

func TestMigrationCreationPreservesOriginalIntent(t *testing.T) {
	calls := 0
	cfg := createTestConfig(t, interceptor.Funcs{Create: func(_ context.Context, _ crclient.WithWatch, obj crclient.Object, _ ...crclient.CreateOption) error {
		calls++
		request := obj.(*unstructured.Unstructured)
		arguments, _, _ := unstructured.NestedSlice(request.Object, "spec", "config", "arguments")
		if request.GetAnnotations()[createOwnershipAnnotation] == "" || len(arguments) == 0 {
			t.Fatalf("wrong CREATE representation: %+v", request)
		}
		// Simulate an admission/response that drops data. It must not alter our expected intent.
		unstructured.RemoveNestedField(request.Object, "spec", "config", "arguments")
		return nil
	}})
	server := migrationFixture("server", "ns", 1)
	if _, err := createMCPServer(t.Context(), cfg, server, schema.FromAPIVersionAndKind("mcp.x-k8s.io/v1alpha1", "MCPServer"), "mcp.x-k8s.io/v1beta1"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(server.Spec.Config.Arguments) == 0 {
		t.Fatal("original create intent was changed")
	}
}

func TestCreateMCPServerReturnsWriteErrors(t *testing.T) {
	calls := 0
	denied := apierrors.NewForbidden(schema.GroupResource{Group: "mcp.x-k8s.io", Resource: "mcpservers"}, "server", errors.New("denied"))
	cfg := createTestConfig(t, interceptor.Funcs{Create: func(context.Context, crclient.WithWatch, crclient.Object, ...crclient.CreateOption) error {
		calls++
		return denied
	}})
	if creationAPI, err := createMCPServer(t.Context(), cfg, migrationFixture("server", "ns", 1), schema.FromAPIVersionAndKind("mcp.x-k8s.io/v1alpha1", "MCPServer"), "mcp.x-k8s.io/v1beta1"); !errors.Is(err, denied) || calls != 1 || creationAPI != "" {
		t.Fatalf("write error hidden or retried: calls=%d creationAPI=%q err=%v", calls, creationAPI, err)
	}
}

func TestCreateReadbackRejectsLostOriginalIntent(t *testing.T) {
	want := migrationFixture("server", "ns", 1)
	want.Annotations[createOwnershipAnnotation] = "own-token"
	want.Labels["empty-label"] = ""
	want.Annotations["empty-annotation"] = ""
	got := want.DeepCopy()
	got.UID = "server-uid"
	got.Labels["additional"] = "allowed"
	got.Annotations["additional"] = "allowed"
	cfg := createTestConfig(t, interceptor.Funcs{}, got)
	if err := checkCreateReadback(t.Context(), cfg.Client().Resources(), want, "mcp.x-k8s.io/v1beta1"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*mcpv1.MCPServer)
	}{
		{"arguments", func(s *mcpv1.MCPServer) { s.Spec.Config.Arguments = nil }},
		{"image", func(s *mcpv1.MCPServer) { s.Spec.Source.ContainerImage.Ref = "lost" }},
		{"nil-labels", func(s *mcpv1.MCPServer) { s.Labels = nil }},
		{"nil-annotations", func(s *mcpv1.MCPServer) { s.Annotations = nil }},
		{"changed-label", func(s *mcpv1.MCPServer) { s.Labels[fixtureMetadataKey] = "changed" }},
		{"changed-annotation", func(s *mcpv1.MCPServer) { s.Annotations[fixtureMetadataKey] = "changed" }},
		{"missing-empty-label", func(s *mcpv1.MCPServer) { delete(s.Labels, "empty-label") }},
		{"missing-empty-annotation", func(s *mcpv1.MCPServer) { delete(s.Annotations, "empty-annotation") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broken := got.DeepCopy()
			tc.mutate(broken)
			cfg := createTestConfig(t, interceptor.Funcs{}, broken)
			if err := checkCreateReadback(t.Context(), cfg.Client().Resources(), want, "mcp.x-k8s.io/v1beta1"); err == nil {
				t.Fatal("converted readback silently became a lossy baseline")
			}
		})
	}
}

func createTestConfig(t *testing.T, funcs interceptor.Funcs, objects ...crclient.Object) *envconf.Config {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := mcpv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if funcs.Create == nil {
		// The fake tracker does not model API-server conversion between versions.
		funcs.Create = func(ctx context.Context, c crclient.WithWatch, obj crclient.Object, opts ...crclient.CreateOption) error {
			data, err := json.Marshal(obj)
			if err != nil {
				return err
			}
			canonical := &unstructured.Unstructured{}
			if err := json.Unmarshal(data, &canonical.Object); err != nil {
				return err
			}
			canonical.SetGroupVersionKind(schema.FromAPIVersionAndKind("mcp.x-k8s.io/v1beta1", "MCPServer"))
			return c.Create(ctx, canonical, opts...)
		}
	}
	// Persist readback fixtures in the explicit base API, not a fake conversion.
	baseObjects := make([]crclient.Object, 0, len(objects))
	for _, obj := range objects {
		data, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		base := &unstructured.Unstructured{}
		if err := json.Unmarshal(data, &base.Object); err != nil {
			t.Fatal(err)
		}
		base.SetGroupVersionKind(schema.FromAPIVersionAndKind("mcp.x-k8s.io/v1beta1", "MCPServer"))
		baseObjects = append(baseObjects, base)
	}
	crClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(baseObjects...).WithInterceptorFuncs(funcs).Build()
	return envconf.New().WithClient(klient.NewFromCRClient(crClient))
}

type replicaTestClient struct {
	server       mcpv1.MCPServer
	updateErrors []error
	updates      int
	gets         int
	persistError bool
}

func (c *replicaTestClient) Get(_ context.Context, _, _ string, obj k8s.Object) error {
	c.gets++
	*obj.(*mcpv1.MCPServer) = *c.server.DeepCopy()
	return nil
}

func (c *replicaTestClient) Update(_ context.Context, obj k8s.Object, _ ...resources.UpdateOption) error {
	c.updates++
	server := obj.(*mcpv1.MCPServer)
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
	generation, err := requestReplicaTransition(t.Context(), client, replicaTestIDs(), 2, framework.PostUpgrade)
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
	generation, err := requestReplicaTransition(t.Context(), client, replicaTestIDs(), 2, framework.PostUpgrade)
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
	generation, err := requestReplicaTransition(t.Context(), client, replicaTestIDs(), 2, framework.PostUpgrade)
	if err != nil {
		t.Fatal(err)
	}
	if generation != 4 || client.gets != 2 || client.updates != 1 || client.server.Generation != 5 || *client.server.Spec.Runtime.Replicas != 2 {
		t.Fatalf("generation=%d gets=%d updates=%d server=%+v", generation, client.gets, client.updates, client.server)
	}
}

func TestRequestReplicaTransitionRejectsStartingDesiredReplicas(t *testing.T) {
	client := newReplicaTestClient(2)
	if _, err := requestReplicaTransition(t.Context(), client, replicaTestIDs(), 2, framework.PostUpgrade); err == nil {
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
			if _, err := requestReplicaTransition(t.Context(), client, replicaTestIDs(), 3, framework.PostUpgrade, &expected); err == nil {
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
	generation, err := requestReplicaTransition(t.Context(), client, replicaTestIDs(), 3, framework.PostUpgrade, &expected)
	if err != nil {
		t.Fatal(err)
	}
	if generation != 4 || client.updates != 1 || *client.server.Spec.Runtime.Replicas != 3 {
		t.Fatalf("generation=%d updates=%d server=%+v", generation, client.updates, client.server)
	}
}

func replicaBaseline(server mcpv1.MCPServer) framework.UpgradeResources {
	return framework.UpgradeResources{
		Name: server.Name, Namespace: server.Namespace, Generation: server.Generation,
		MCPServerUID: string(server.UID), Spec: *server.Spec.DeepCopy(),
	}
}

func newReplicaTestClient(replicas int32) *replicaTestClient {
	return &replicaTestClient{server: mcpv1.MCPServer{
		ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "ns", UID: "server-uid", Generation: 4},
		Spec:       mcpv1.MCPServerSpec{Runtime: mcpv1.RuntimeConfig{Replicas: &replicas}},
	}}
}

func replicaTestIDs() framework.UpgradeResources {
	return framework.UpgradeResources{Name: "server", Namespace: "ns", MCPServerUID: "server-uid"}
}
