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
	"encoding/json"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

func TestBackendCredentialBindingRequiresMatchingObjectsAndEndpoint(t *testing.T) {
	const endpointURL = "https://backend.demo.svc.cluster.local:8443/mcp"
	scheme := runtime.NewScheme()
	if err := mcpv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	server := &mcpv1.MCPServer{
		Namespace: "demo", Name: "backend", UID: "server-uid",
	}
	server.Status.VerifiedEndpointURL = endpointURL
	server.Status.Conditions = []metav1.Condition{{Type: ConditionTypeVerified, Status: metav1.ConditionTrue}}
	toolset := &mcpv1alpha1.MCPToolset{
		Namespace: "demo", Name: "ops", UID: "toolset-uid",
		Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"backend"}},
	}
	binding := backendCredentialBinding{
		Namespace: "demo", Toolset: "ops", ToolsetUID: toolset.UID,
		Server: "backend", ServerUID: server.UID, URL: endpointURL,
		Provider: "backend-dev", TokenEnv: "MCPLO_TOOL_BACKEND",
	}
	for _, tc := range []struct {
		name      string
		mutate    func(*backendCredentialBinding)
		want      string
		wantBound bool
		deleting  bool
		newer     bool
		outage    bool
		liveURL   string
		wantRetry bool
	}{
		{name: "match", wantBound: true},
		{name: "same generation outage", outage: true, wantBound: true},
		{name: "outage with changed live URL", outage: true, liveURL: "https://different.default.svc:8443/mcp", want: "current MCPServer"},
		{name: "outage with newer live generation", outage: true, newer: true, wantRetry: true, want: "changed since endpoint resolution"},
		{name: "newer live generation", newer: true, wantRetry: true, want: "changed since endpoint resolution"},
		{name: "invalid binding for another toolset", mutate: func(b *backendCredentialBinding) {
			b.Toolset, b.TokenEnv = "other", "SSL_CERT_FILE"
		}},
		{name: "another toolset", mutate: func(b *backendCredentialBinding) { b.Toolset = "other" }},
		{name: "recreated toolset", mutate: func(b *backendCredentialBinding) { b.ToolsetUID = "other" }, want: "MCPToolset UID"},
		{name: "recreated server", mutate: func(b *backendCredentialBinding) { b.ServerUID = "other" }, want: "current MCPServer"},
		{name: "deleting server", deleting: true, want: "current MCPServer"},
		{name: "different path", mutate: func(b *backendCredentialBinding) { b.URL += "/other" }, want: "verified endpoint"},
		{name: "reserved env", mutate: func(b *backendCredentialBinding) { b.TokenEnv = "SSL_CERT_FILE" }, want: "MCPLO_TOOL_"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			liveServer := server.DeepCopy()
			if tc.newer {
				liveServer.Generation++
			}
			if tc.outage {
				liveServer.Status.VerifiedEndpointURL = tc.liveURL
				liveServer.Status.Conditions[0].Status = metav1.ConditionFalse
			}
			if tc.deleting {
				liveServer.DeletionTimestamp = new(metav1.Now())
				liveServer.Finalizers = []string{"test.example/backend"}
			}
			reconciler := &MCPToolsetReconciler{
				APIReader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(liveServer).Build(),
			}
			config := binding
			if tc.mutate != nil {
				tc.mutate(&config)
			}
			value, err := json.Marshal([]backendCredentialBinding{config})
			if err != nil {
				t.Fatal(err)
			}
			endpoints := []codemode.Endpoint{{Server: "backend", URL: endpointURL}}
			identities := map[string]backendIdentity{"backend": {UID: server.UID, Generation: server.Generation}}
			var unresolved []UnresolvedServer
			if tc.outage {
				endpoints = nil
				unresolved = []UnresolvedServer{{Server: "backend", Reason: ResolveReasonNotReady}}
			}
			err = reconciler.bindBackendCredentials(t.Context(), toolset, endpoints, unresolved, identities, string(value))
			if errors.Is(err, errBackendCredentialRevisionChanged) != tc.wantRetry {
				t.Fatalf("got error %v, want revision retry %t", err, tc.wantRetry)
			}
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got error %v, want %q", err, tc.want)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			var credential *codemode.BackendCredential
			if tc.outage {
				credential = unresolved[0].credential
				if tc.wantBound && unresolved[0].credentialURL != endpointURL {
					t.Errorf("got outage credential URL %q, want %q", unresolved[0].credentialURL, endpointURL)
				}
			} else {
				credential = endpoints[0].Credential
			}
			if tc.wantBound {
				if credential == nil || *credential != binding.BackendCredential {
					t.Fatalf("got credential %#v, want %#v", credential, binding.BackendCredential)
				}
			} else if credential != nil {
				t.Fatalf("unexpected credential reference %#v", credential)
			}
		})
	}
}

func TestBackendCredentialBindingsRejectUnexpectedContent(t *testing.T) {
	for _, raw := range []string{`null`, `[] []`, `[{}]`, `[{"token":"unexpected"}]`} {
		if _, err := backendCredentialBindings(raw); err == nil {
			t.Errorf("accepted unexpected credential binding %s", raw)
		}
	}
}
