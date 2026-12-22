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
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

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
	if err := mcpv1alpha1.AddToScheme(scheme); err != nil {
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
			_, err = reconciler.bindBackendCredentials(t.Context(), toolset, endpoints, unresolved, identities, openShellGatewayConfig{bindings: string(value)})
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

func TestProviderNamespaces(t *testing.T) {
	for _, tc := range []struct {
		name       string
		annotation string
		want       map[string][]string
		wantErr    bool
	}{
		{name: "absent"},
		{name: "delegation", annotation: `{"auth":["team-a","team-b"],"search":[]}`, want: map[string][]string{"auth": {"team-a", "team-b"}, "search": {}}},
		{name: "array", annotation: `["auth"]`, wantErr: true},
		{name: "null", annotation: `null`, wantErr: true},
		{name: "trailing value", annotation: `{"auth":["team-a"]} {}`, wantErr: true},
		{name: "empty provider", annotation: `{"":["team-a"]}`, wantErr: true},
		{name: "invalid namespace", annotation: `{"auth":["Team_A"]}`, wantErr: true},
		{name: "wildcard is not special", annotation: `{"auth":["*"]}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := providerNamespaces(tc.annotation)
			if (err != nil) != tc.wantErr {
				t.Fatalf("got error %v, want error %t", err, tc.wantErr)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// The error is written to binding status, so it must not depend on map order.
func TestProviderNamespacesErrorIsStable(t *testing.T) {
	const annotation = `{"b":["Also_Bad"],"a":["Bad_NS"],"c":["Third_Bad"]}`
	_, first := providerNamespaces(annotation)
	if first == nil || !strings.Contains(first.Error(), `provider "a"`) {
		t.Fatalf("got error %v, want the first provider in sorted order", first)
	}
	for range 20 {
		if _, err := providerNamespaces(annotation); err == nil || err.Error() != first.Error() {
			t.Fatalf("got error %v, want %v", err, first)
		}
	}
}

// The error is written to binding status, so long entries are cut short.
func TestProviderNamespacesErrorIsBounded(t *testing.T) {
	long := strings.Repeat("A", maxConditionMessageBytes)
	_, err := providerNamespaces(`{"` + long + `":["` + long + `"]}`)
	if err == nil || len(err.Error()) > 1024 || !strings.Contains(err.Error(), `invalid namespace "AAAA`) {
		t.Fatalf("got an error of %d bytes, want a bounded one that names the entry: %.120v", len(fmt.Sprint(err)), err)
	}
}

// A recorded approval must be checked against the live toolset, not only
// against a cached copy that can predate a replacement.
func TestRecordedBackendCredentialApprovalUsesLiveToolset(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := mcpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	live := &mcpv1alpha1.MCPToolset{
		Namespace: "demo", Name: "ops", UID: "replacement-uid",
		Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"backend"}},
	}
	binding := &mcpv1alpha1.MCPBackendCredentialBinding{
		Namespace: "demo", Name: "ops-backend",
		Spec: mcpv1alpha1.MCPBackendCredentialBindingSpec{
			Toolset: "ops", Server: "backend", URL: "https://backend.demo.svc:8443/mcp",
			Provider: "backend-dev", TokenEnv: "MCPLO_TOOL_BACKEND",
		},
		Status: mcpv1alpha1.MCPBackendCredentialBindingStatus{
			Approval: &mcpv1alpha1.MCPBackendCredentialBindingApproval{ToolsetUID: "original-uid", ServerUID: "server-uid"},
		},
	}
	reconciler := &MCPToolsetReconciler{
		APIReader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(live, binding).Build(),
	}
	cached := live.DeepCopy()
	cached.UID = "original-uid"
	_, err := reconciler.declarativeBackendCredentials(t.Context(), cached, nil, nil, nil, `{"backend-dev":["demo"]}`)
	if !errors.Is(err, errBackendCredentialRevisionChanged) {
		t.Fatalf("got error %v, want a revision change", err)
	}
}

// Missing access or a missing CRD is not retried with the deployed credentials.
func TestBackendCredentialBindingListFailures(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := mcpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	toolset := &mcpv1alpha1.MCPToolset{
		Namespace: "demo", Name: "ops", UID: "toolset-uid",
		Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"backend"}},
	}
	for _, tc := range []struct {
		name      string
		err       error
		wantRetry bool
	}{
		{name: "timeout", err: apierrors.NewTimeoutError("temporary", 1), wantRetry: true},
		{name: "forbidden", err: apierrors.NewForbidden(schema.GroupResource{Group: "mcp.x-k8s.io", Resource: "mcpbackendcredentialbindings"}, "", errors.New("denied"))},
		{name: "removed CRD", err: apierrors.NewNotFound(schema.GroupResource{Group: "mcp.x-k8s.io", Resource: "mcpbackendcredentialbindings"}, "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return tc.err },
			}).Build()
			reconciler := &MCPToolsetReconciler{APIReader: reader}
			result, err := reconciler.declarativeBackendCredentials(t.Context(), toolset, nil, nil, nil, "")
			if err == nil || errors.Is(err, errRetryBackendCredentialLookup) != tc.wantRetry {
				t.Fatalf("got error %v, want retry %t", err, tc.wantRetry)
			}
			if errors.Is(err, errBackendCredentialLookupUnavailable) == tc.wantRetry {
				t.Fatalf("got error %v, want periodic re-check %t", err, !tc.wantRetry)
			}
			if result.unverified["backend"] != tc.wantRetry {
				t.Fatalf("got unverified %v, want retry %t", result.unverified, tc.wantRetry)
			}
		})
	}
}

// Every denied binding reports its own condition, not only the first one.
func TestBackendCredentialDenialsAreReportedForEveryBinding(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := mcpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	toolset := &mcpv1alpha1.MCPToolset{
		Namespace: "demo", Name: "ops", UID: "toolset-uid",
		Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"first", "second"}},
	}
	objects := make([]client.Object, 0, 1+len(toolset.Spec.Servers))
	objects = append(objects, toolset)
	for _, server := range toolset.Spec.Servers {
		objects = append(objects, &mcpv1alpha1.MCPBackendCredentialBinding{
			Namespace: "demo", Name: "ops-" + server,
			Spec: mcpv1alpha1.MCPBackendCredentialBindingSpec{
				Toolset: "ops", Server: server, URL: "https://" + server + ".demo.svc:8443/mcp",
				Provider: "backend-dev", TokenEnv: "MCPLO_TOOL_BACKEND",
			},
			Status: mcpv1alpha1.MCPBackendCredentialBindingStatus{
				Approval: &mcpv1alpha1.MCPBackendCredentialBindingApproval{ToolsetUID: "toolset-uid", ServerUID: types.UID(server + "-uid")},
				Conditions: []metav1.Condition{{
					Type: ConditionTypeApproved, Status: metav1.ConditionTrue, Reason: ReasonBackendCredentialApproved,
					Message: backendCredentialApprovedMessage, LastTransitionTime: metav1.Now(),
				}},
			},
		})
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&mcpv1alpha1.MCPBackendCredentialBinding{}).Build()
	reconciler := &MCPToolsetReconciler{Client: reader, APIReader: reader}
	_, err := reconciler.declarativeBackendCredentials(t.Context(), toolset, nil, nil, nil, `{"backend-dev":["other"]}`)
	if err == nil || errors.Is(err, errRetryBackendCredentialLookup) {
		t.Fatalf("got error %v, want a denial", err)
	}
	for _, server := range toolset.Spec.Servers {
		var binding mcpv1alpha1.MCPBackendCredentialBinding
		if err := reader.Get(t.Context(), client.ObjectKey{Namespace: "demo", Name: "ops-" + server}, &binding); err != nil {
			t.Fatal(err)
		}
		approved := meta.FindStatusCondition(binding.Status.Conditions, ConditionTypeApproved)
		if approved == nil || approved.Status != metav1.ConditionFalse || approved.Reason != ReasonProviderNotDelegated {
			t.Fatalf("binding for %s has condition %+v, want ProviderNotDelegated", server, approved)
		}
	}
}

// A pending binding grants no credential and denies nothing. A failed status
// write is reported separately and never relaxes a denial.
func TestBackendCredentialStatusWriteFailures(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := mcpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		delegation  string
		wantDenial  bool
		wantPending bool
	}{
		{name: "denied", delegation: `{"backend-dev":["other"]}`, wantDenial: true},
		{name: "pending", delegation: `{"backend-dev":["demo"]}`, wantPending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			toolset := &mcpv1alpha1.MCPToolset{
				Namespace: "demo", Name: "ops", UID: "toolset-uid",
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"backend"}},
			}
			binding := &mcpv1alpha1.MCPBackendCredentialBinding{
				Namespace: "demo", Name: "ops-backend",
				Spec: mcpv1alpha1.MCPBackendCredentialBindingSpec{
					Toolset: "ops", Server: "backend", URL: "https://backend.demo.svc:8443/mcp",
					Provider: "backend-dev", TokenEnv: "MCPLO_TOOL_BACKEND",
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(toolset, binding).
				WithStatusSubresource(&mcpv1alpha1.MCPBackendCredentialBinding{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
						return apierrors.NewTimeoutError("temporary", 1)
					},
				}).Build()
			reconciler := &MCPToolsetReconciler{Client: c, APIReader: c}
			// The server has no verified endpoint.
			unresolved := []UnresolvedServer{{Server: "backend", Reason: ResolveReasonNotReady}}
			identities := map[string]backendIdentity{"backend": {UID: "server-uid", Generation: 1}}
			credentials, err := reconciler.bindBackendCredentials(t.Context(), toolset, nil, unresolved, identities,
				openShellGatewayConfig{providerNamespaces: tc.delegation})
			if (err != nil) != tc.wantDenial || errors.Is(err, errRetryBackendCredentialLookup) {
				t.Fatalf("got error %v, want denial %t and no retained credential", err, tc.wantDenial)
			}
			if credentials.statusErr == nil {
				t.Fatal("the failed status write was not reported")
			}
			if got := slices.Contains(credentials.pending, "backend"); got != tc.wantPending {
				t.Fatalf("got pending %v, want %t", credentials.pending, tc.wantPending)
			}
			if unresolved[0].credential != nil || len(credentials.declarative) > 0 {
				t.Fatalf("a credential was granted: %+v, declarative %v", unresolved[0], credentials.declarative)
			}
		})
	}
}

// During a binding lookup failure only declarative credentials whose provider
// is still delegated are kept. The gateway annotation was read, so a
// credential it no longer lists is withdrawn.
func TestKeepDeployedCredentialDuringLookupFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := mcpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return apierrors.NewTimeoutError("temporary", 1)
		},
	}).Build()
	reconciler := &MCPToolsetReconciler{APIReader: reader}
	toolset := &mcpv1alpha1.MCPToolset{
		Namespace: "demo", Name: "ops", UID: "toolset-uid",
		Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"backend"}},
	}
	endpoints := []codemode.Endpoint{{Server: "backend", URL: "https://backend.demo.svc:8443/mcp"}}
	credentials, err := reconciler.bindBackendCredentials(t.Context(), toolset, endpoints, nil, nil,
		openShellGatewayConfig{providerNamespaces: `{"delegated":["demo"],"elsewhere":["other"]}`})
	if !errors.Is(err, errRetryBackendCredentialLookup) {
		t.Fatalf("got error %v, want a retry", err)
	}
	delegated := &codemode.BackendCredential{Provider: "delegated", TokenEnv: "MCPLO_TOOL_BACKEND"}
	elsewhere := &codemode.BackendCredential{Provider: "elsewhere", TokenEnv: "MCPLO_TOOL_BACKEND"}
	for _, tc := range []struct {
		name        string
		server      string
		deployed    *codemode.BackendCredential
		declarative bool
		want        bool
	}{
		{name: "declarative and delegated", server: "backend", deployed: delegated, declarative: true, want: true},
		{name: "declarative but no longer delegated", server: "backend", deployed: elsewhere, declarative: true},
		{name: "from a removed annotation entry", server: "backend", deployed: delegated},
		{name: "no credential deployed", server: "backend", want: true},
		{name: "server outside the toolset", server: "other", deployed: delegated, declarative: true},
	} {
		if got := credentials.keep(tc.server, tc.deployed, tc.declarative); got != tc.want {
			t.Errorf("%s: got keep %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestDeployedDeclarativeCredentials(t *testing.T) {
	for annotation, want := range map[string]map[string]bool{
		"":                      nil,
		"not json":              nil,
		`{"backend":true}`:      nil,
		`["first","second"]`:    nil,
		`{"servers":["first"]}`: nil,
		`{"toolsetUID":"toolset-uid","servers":["first","second"]}`: {"first": true, "second": true},
	} {
		got, uid := deployedDeclarativeCredentials(annotation)
		if !reflect.DeepEqual(got, want) || (want != nil) != (uid == "toolset-uid") {
			t.Errorf("deployedDeclarativeCredentials(%q) = %v, %q, want %v", annotation, got, uid, want)
		}
	}
}

// The combined denial ends up in toolset status, so it stays within the
// condition message limit while every cause is kept.
func TestBoundedJoinErrors(t *testing.T) {
	errs := make([]error, 0, 64)
	for i := range 64 {
		errs = append(errs, fmt.Errorf("backend credential binding %q is not approved: %s", fmt.Sprintf("%d-%s", i, strings.Repeat("b", 250)), strings.Repeat("m", 300)))
	}
	errs = append(errs, fmt.Errorf("MCPServer changed: %w", errBackendCredentialRevisionChanged))
	err := boundedJoinErrors(errs, "more denied credential binding(s)")
	message := err.Error()
	if len(message) > maxConditionMessageBytes/2 || !strings.HasSuffix(message, "more denied credential binding(s)") {
		t.Fatalf("message of %d bytes is not bounded: ...%s", len(message), message[max(0, len(message)-80):])
	}
	if !strings.HasPrefix(message, errs[0].Error()) {
		t.Fatalf("message does not start with the first denial: %.80s", message)
	}
	if !errors.Is(err, errBackendCredentialRevisionChanged) {
		t.Fatal("the bounded error lost a cause")
	}
	short := boundedJoinErrors(errs[:2], "more")
	if short.Error() != errs[0].Error()+"; "+errs[1].Error() {
		t.Fatalf("got %q for a short message", short.Error())
	}
}

// A failed approval write is retried without keeping an older deployed
// credential, and an approved binding whose server is unavailable waits.
func TestBackendCredentialPinRetryAndUnavailableServer(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := mcpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := mcpv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const url = "https://backend.demo.svc:8443/mcp"
	for _, tc := range []struct {
		name        string
		approval    *mcpv1alpha1.MCPBackendCredentialBindingApproval
		endpoints   []codemode.Endpoint
		identities  map[string]backendIdentity
		wantRetry   bool
		wantPending bool
		// wantApprovalWrite requires that pinning reaches the approval write.
		wantApprovalWrite bool
	}{
		{
			name:              "approval cannot be recorded",
			endpoints:         []codemode.Endpoint{{Server: "backend", URL: url}},
			identities:        map[string]backendIdentity{"backend": {UID: "server-uid", Generation: 1}},
			wantRetry:         true,
			wantApprovalWrite: true,
		},
		{
			name:        "approved but server unavailable",
			approval:    &mcpv1alpha1.MCPBackendCredentialBindingApproval{ToolsetUID: "toolset-uid", ServerUID: "server-uid"},
			wantPending: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			toolset := &mcpv1alpha1.MCPToolset{
				Namespace: "demo", Name: "ops", UID: "toolset-uid",
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"backend"}},
			}
			binding := &mcpv1alpha1.MCPBackendCredentialBinding{
				Namespace: "demo", Name: "ops-backend",
				Spec: mcpv1alpha1.MCPBackendCredentialBindingSpec{
					Toolset: "ops", Server: "backend", URL: url, Provider: "backend-dev", TokenEnv: "MCPLO_TOOL_BACKEND",
				},
				Status: mcpv1alpha1.MCPBackendCredentialBindingStatus{Approval: tc.approval},
			}
			// The server matches its identity and verified endpoint, so
			// pinning gets as far as writing the approval.
			server := &mcpv1.MCPServer{
				Namespace: "demo", Name: "backend", UID: "server-uid", Generation: 1,
				Status: mcpv1.MCPServerStatus{
					VerifiedEndpointURL: url,
					Conditions: []metav1.Condition{{
						Type: ConditionTypeVerified, Status: metav1.ConditionTrue, Reason: "Verified", ObservedGeneration: 1,
					}},
				},
			}
			approvalWrites := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(toolset, binding, server).
				WithStatusSubresource(&mcpv1alpha1.MCPBackendCredentialBinding{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
						if b, ok := obj.(*mcpv1alpha1.MCPBackendCredentialBinding); ok && b.Status.Approval != nil && tc.approval == nil {
							approvalWrites++
						}
						return apierrors.NewConflict(schema.GroupResource{Resource: "mcpbackendcredentialbindings"}, "ops-backend", errors.New("conflict"))
					},
				}).Build()
			reconciler := &MCPToolsetReconciler{Client: c, APIReader: c}
			result, err := reconciler.declarativeBackendCredentials(t.Context(), toolset, tc.endpoints, tc.identities, nil, `{"backend-dev":["demo"]}`)
			if got := approvalWrites > 0; got != tc.wantApprovalWrite {
				t.Fatalf("got %d approval writes, want a write %t", approvalWrites, tc.wantApprovalWrite)
			}
			if errors.Is(err, errRetryBackendCredentialLookup) != tc.wantRetry || (!tc.wantRetry && err != nil) {
				t.Fatalf("got error %v, want retry %t", err, tc.wantRetry)
			}
			if tc.wantRetry && !errors.Is(err, errBackendCredentialNotPinned) {
				t.Fatalf("got error %v, want an unpinned binding", err)
			}
			if len(result.unverified) > 0 || len(result.bindings) > 0 {
				t.Fatalf("got unverified %v and bindings %v, want neither", result.unverified, result.bindings)
			}
			if got := slices.Contains(result.pending, "backend"); got != tc.wantPending {
				t.Fatalf("got pending %v, want %t", result.pending, tc.wantPending)
			}
		})
	}
}

func TestSameServers(t *testing.T) {
	if !sameServers(nil, nil) || !sameServers(map[string]bool{"a": true}, []string{"a"}) {
		t.Fatal("equal sets differ")
	}
	if sameServers(map[string]bool{"a": true}, nil) || sameServers(nil, []string{"a"}) || sameServers(map[string]bool{"a": true}, []string{"b"}) {
		t.Fatal("different sets are equal")
	}
}
