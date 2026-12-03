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

package controller

import (
	"context"
	"encoding/pem"
	"testing"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

func resolverScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := mcpv1.AddToScheme(s); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	return s
}

func TestResolveServersUsesOnlyTheReferencedCertificateBundle(t *testing.T) {
	s := resolverScheme(t)
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	private := readyServer("demo", "private", "https://private.demo.svc:8443/mcp")
	private.Spec.Transport = &mcpv1.TransportConfig{TLS: &mcpv1.TLSClientConfig{
		Enabled: true, CABundleSecret: &mcpv1.SecretReference{Name: "private-ca"},
	}}
	public := readyServer("demo", "public", "https://public.demo.svc:8443/mcp")
	servers := fake.NewClientBuilder().WithScheme(s).WithObjects(private, public).Build()
	cert, _ := generateSelfSignedCAPEMWith(gomega.NewWithT(t))
	secret := &corev1.Secret{
		Name: "private-ca", Namespace: "demo",
		Data: map[string][]byte{
			caBundleKey: append(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("unused")}), cert...),
			"token":     []byte("unused"),
		},
	}
	secrets := fake.NewClientBuilder().WithScheme(s).WithObjects(secret).Build()
	endpoints, unresolved, _, err := ResolveServers(t.Context(), servers, secrets, "demo", []string{"private", "public"})
	if err != nil || len(unresolved) != 0 || len(endpoints) != 2 {
		t.Fatalf("got %d endpoints, unresolved = %v, err = %v", len(endpoints), unresolved, err)
	}
	if endpoints[0].CABundle != string(cert) || endpoints[1].CABundle != "" {
		t.Fatal("wanted only the referenced certificate on the private endpoint")
	}

	secret.Data[caBundleKey] = []byte("invalid")
	if err := secrets.Update(t.Context(), secret); err != nil {
		t.Fatal(err)
	}
	endpoints, unresolved, _, err = ResolveServers(t.Context(), servers, secrets, "demo", []string{"private", "public"})
	if err != nil || len(endpoints) != 1 || endpoints[0].Server != "public" ||
		len(unresolved) != 1 || unresolved[0].Reason != ResolveReasonCABundleUnavailable {
		t.Fatalf("got %d endpoints, unresolved = %v, err = %v", len(endpoints), unresolved, err)
	}
}

func TestToolsetsForBackendCASecret(t *testing.T) {
	s := resolverScheme(t)
	if err := mcpv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	backend := readyServer("demo", "private", "https://private.demo.svc:8443/mcp")
	backend.Spec.Transport = &mcpv1.TransportConfig{TLS: &mcpv1.TLSClientConfig{
		Enabled: true, CABundleSecret: &mcpv1.SecretReference{Name: "private-ca"},
	}}
	toolset := &mcpv1alpha1.MCPToolset{
		Name: "toolset", Namespace: "demo",
		Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"private"}},
	}
	unrelated := toolset.DeepCopy()
	unrelated.Namespace = "other"
	c := fake.NewClientBuilder().WithScheme(s).
		WithIndex(&mcpv1.MCPServer{}, secretIndexKey, extractSecretNames).
		WithObjects(backend, toolset, unrelated).Build()
	r := &MCPToolsetReconciler{Client: c}
	metadata := &metav1.PartialObjectMetadata{Name: "private-ca", Namespace: "demo"}
	requests := r.toolsetsForSecret(t.Context(), metadata)
	if len(requests) != 1 || requests[0].NamespacedName != client.ObjectKeyFromObject(toolset) {
		t.Fatalf("requests = %v, want the toolset in demo only", requests)
	}
}

// readyServer builds a verified MCPServer with internal and gateway addresses.
func readyServer(namespace, name, url string) *mcpv1.MCPServer {
	return &mcpv1.MCPServer{
		Namespace: namespace, Name: name,
		Status: mcpv1.MCPServerStatus{
			Address:             &mcpv1.MCPServerAddress{URL: "https://gateway.example.test/mcp"},
			VerifiedEndpointURL: url,
			Conditions: []metav1.Condition{{
				Type:   ConditionTypeVerified,
				Status: metav1.ConditionTrue,
				Reason: ReasonVerified,
			}},
		},
	}
}

func TestResolveServersAllReady(t *testing.T) {
	s := resolverScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(
		readyServer("demo", "kubernetes", "http://kubernetes.demo.svc.cluster.local:8080/mcp"),
		readyServer("demo", "github", "http://github.demo.svc.cluster.local:8080/mcp"),
	).Build()

	// Order preservation: request github before kubernetes.
	endpoints, unresolved, _, err := ResolveServers(context.Background(), c, c, "demo", []string{"github", "kubernetes"})
	if err != nil {
		t.Fatalf("ResolveServers: %v", err)
	}
	if len(unresolved) != 0 {
		t.Fatalf("unresolved = %v; want none", unresolved)
	}
	if len(endpoints) != 2 {
		t.Fatalf("endpoints len = %d; want 2", len(endpoints))
	}
	if endpoints[0].Server != "github" || endpoints[1].Server != "kubernetes" {
		t.Errorf("endpoint order = [%q %q]; want [github kubernetes]", endpoints[0].Server, endpoints[1].Server)
	}
	if endpoints[0].URL != "http://github.demo.svc.cluster.local:8080/mcp" {
		t.Errorf("github URL = %q; unexpected", endpoints[0].URL)
	}
}

func TestResolveServersMissing(t *testing.T) {
	s := resolverScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(
		readyServer("demo", "kubernetes", "http://kubernetes.demo.svc.cluster.local:8080/mcp"),
		readyServer("other", "ghost", "http://ghost.other.svc.cluster.local:8080/mcp"),
	).Build()

	endpoints, unresolved, _, err := ResolveServers(context.Background(), c, c, "demo", []string{"kubernetes", "ghost"})
	if err != nil {
		t.Fatalf("ResolveServers: %v", err)
	}
	if len(endpoints) != 1 || endpoints[0].Server != "kubernetes" {
		t.Fatalf("endpoints = %v; want only kubernetes", endpoints)
	}
	if len(unresolved) != 1 {
		t.Fatalf("unresolved len = %d; want 1", len(unresolved))
	}
	if unresolved[0].Server != "ghost" || unresolved[0].Reason != ResolveReasonNotFound {
		t.Errorf("unresolved[0] = %+v; want ghost/NotFound", unresolved[0])
	}
}

func TestResolveServersNotReady(t *testing.T) {
	s := resolverScheme(t)

	// Server exists but has no address and no Verified condition.
	pending := &mcpv1.MCPServer{
		Namespace: "demo", Name: "kubernetes",
	}
	// Server has a stale address but is not Verified.
	staleAddr := &mcpv1.MCPServer{
		Namespace: "demo", Name: "github",
		Status: mcpv1.MCPServerStatus{
			VerifiedEndpointURL: "http://github.demo.svc.cluster.local:8080/mcp",
			Conditions: []metav1.Condition{{
				Type:   ConditionTypeVerified,
				Status: metav1.ConditionFalse,
				Reason: ReasonNotVerified,
			}},
		},
	}

	oldVerification := readyServer("demo", "old", "http://old.demo.svc.cluster.local:8080/mcp")
	oldVerification.Generation++
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(pending, staleAddr, oldVerification).Build()

	endpoints, unresolved, _, err := ResolveServers(context.Background(), c, c, "demo", []string{"kubernetes", "github", "old"})
	if err != nil {
		t.Fatalf("ResolveServers: %v", err)
	}
	if len(endpoints) != 0 {
		t.Fatalf("endpoints = %v; want none", endpoints)
	}
	if len(unresolved) != 3 {
		t.Fatalf("unresolved len = %d; want 3", len(unresolved))
	}
	for i, want := range []string{ResolveReasonNotReady, ResolveReasonNotReady, ResolveReasonVerificationStale} {
		if unresolved[i].Reason != want {
			t.Errorf("unresolved %q reason = %q; want %q", unresolved[i].Server, unresolved[i].Reason, want)
		}
	}
}

func TestResolveServersExcludesDeletingVerifiedServer(t *testing.T) {
	s := resolverScheme(t)
	server := readyServer("demo", "terminating", "http://terminating.demo.svc:8080/mcp")
	server.Finalizers = []string{"test.example.com/keep"}
	deleting := metav1.Now()
	server.DeletionTimestamp = &deleting
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(server).Build()

	endpoints, unresolved, _, err := ResolveServers(t.Context(), c, c, "demo", []string{"terminating"})
	if err != nil {
		t.Fatal(err)
	}
	if len(endpoints) != 0 || len(unresolved) != 1 || unresolved[0].Reason != ResolveReasonDeleting {
		t.Fatalf("got endpoints %v and unresolved %v, want a deleting server only", endpoints, unresolved)
	}
}
