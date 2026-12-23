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
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

const testDelegation = `{"provider-a":["demo"],"provider-b":["demo"]}`

func credentialTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := mcpv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := mcpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

// testBinding returns an approved binding of server in toolset ops.
func testBinding(server, provider, tokenEnv string) *mcpv1alpha1.MCPBackendCredentialBinding {
	return &mcpv1alpha1.MCPBackendCredentialBinding{
		Namespace: "demo", Name: "ops-" + server,
		Spec: mcpv1alpha1.MCPBackendCredentialBindingSpec{
			Toolset: "ops", Server: server, URL: "https://" + server + ".demo.svc:8443/mcp",
			Provider: provider, TokenEnv: tokenEnv,
		},
		Status: mcpv1alpha1.MCPBackendCredentialBindingStatus{
			Approval: &mcpv1alpha1.MCPBackendCredentialBindingApproval{ToolsetUID: "toolset-uid", ServerUID: types.UID(server + "-uid")},
			Conditions: []metav1.Condition{{
				Type: ConditionTypeApproved, Status: metav1.ConditionTrue, Reason: ReasonBackendCredentialApproved,
				Message: backendCredentialApprovedMessage, LastTransitionTime: metav1.Now(),
			}},
		},
	}
}

// resolvedTestServers returns verified endpoints and identities for servers.
func resolvedTestServers(servers ...string) ([]codemode.Endpoint, map[string]backendIdentity) {
	endpoints := make([]codemode.Endpoint, 0, len(servers))
	identities := make(map[string]backendIdentity, len(servers))
	for _, server := range servers {
		endpoints = append(endpoints, codemode.Endpoint{Server: server, URL: "https://" + server + ".demo.svc:8443/mcp"})
		identities[server] = backendIdentity{UID: types.UID(server + "-uid"), Generation: 1}
	}
	return endpoints, identities
}

func approvedCondition(t *testing.T, c client.Reader, name string) *metav1.Condition {
	t.Helper()
	var binding mcpv1alpha1.MCPBackendCredentialBinding
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "demo", Name: name}, &binding); err != nil {
		t.Fatal(err)
	}
	return meta.FindStatusCondition(binding.Status.Conditions, ConditionTypeApproved)
}

type bindingTestManager struct {
	ctrl.Manager
	mapper meta.RESTMapper
}

func (m bindingTestManager) GetRESTMapper() meta.RESTMapper { return m.mapper }
func (m bindingTestManager) GetLogger() logr.Logger         { return logr.Discard() }

// The controller starts without the binding CRD and honors no binding.
func TestBackendCredentialBindingWatchRequiresCRD(t *testing.T) {
	gvk := mcpv1alpha1.GroupVersion.WithKind("MCPBackendCredentialBinding")
	for _, installed := range []bool{true, false} {
		mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{mcpv1alpha1.GroupVersion})
		if installed {
			mapper.Add(gvk, meta.RESTScopeNamespace)
		}
		mgr := bindingTestManager{mapper: mapper}
		r := &MCPToolsetReconciler{}
		r.watchBackendCredentialBindings(mgr, ctrl.NewControllerManagedBy(mgr))
		if r.credentialState.bindingWatchMissing == installed {
			t.Errorf("installed %t: got watch missing %t", installed, r.credentialState.bindingWatchMissing)
		}
	}

	scheme := credentialTestScheme(t)
	toolset := &mcpv1alpha1.MCPToolset{
		Namespace: "demo", Name: "ops", UID: "toolset-uid",
		Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"backend"}},
	}
	for _, tc := range []struct {
		name    string
		objects []client.Object
		listErr error
		want    error
	}{
		{name: "CRD still missing", listErr: &meta.NoKindMatchError{GroupKind: gvk.GroupKind()}},
		{name: "no binding for the toolset", objects: []client.Object{toolset}},
		{name: "CRD installed later with a binding", objects: []client.Object{toolset, testBinding("backend", "provider-a", "MCPLO_TOOL_A")},
			want: errBackendCredentialLookupUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.objects...)
			if tc.listErr != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
						return tc.listErr
					},
				})
			}
			c := builder.Build()
			r := &MCPToolsetReconciler{Client: c, APIReader: c}
			r.credentialState.bindingWatchMissing = true
			endpoints, identities := resolvedTestServers("backend")
			result, err := r.declarativeBackendCredentials(t.Context(), toolset, endpoints, identities, nil, testDelegation)
			if (tc.want == nil && err != nil) || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("got error %v, want %v", err, tc.want)
			}
			if len(result.bindings) > 0 {
				t.Fatalf("a binding was honored without a watch: %v", result.bindings)
			}
		})
	}
}

// The bindings of a deleted toolset stop reporting approval. A toolset that
// the cache has not seen yet is left alone without listing bindings live. A
// cache that lags behind the bindings does not make the status writes
// conflict.
func TestBindingsOfMissingToolsetReportPending(t *testing.T) {
	scheme := credentialTestScheme(t)
	for _, liveExists := range []bool{false, true} {
		binding := testBinding("backend", "provider-a", "MCPLO_TOOL_A")
		deleting := testBinding("other", "provider-b", "MCPLO_TOOL_B")
		deleting.Finalizers = []string{"argocd.argoproj.io/finalizer"}
		deleting.DeletionTimestamp = new(metav1.Now())
		builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(binding, deleting).
			WithStatusSubresource(&mcpv1alpha1.MCPBackendCredentialBinding{})
		if liveExists {
			builder = builder.WithObjects(&mcpv1alpha1.MCPToolset{Namespace: "demo", Name: "ops", UID: "new-uid"})
		}
		live := builder.Build()
		// The cache holds the bindings as they were before a later change
		// and has not seen the toolset.
		var stale mcpv1alpha1.MCPBackendCredentialBindingList
		if err := live.List(t.Context(), &stale, client.InNamespace("demo")); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{binding.Name, deleting.Name} {
			var current mcpv1alpha1.MCPBackendCredentialBinding
			if err := live.Get(t.Context(), client.ObjectKey{Namespace: "demo", Name: name}, &current); err != nil {
				t.Fatal(err)
			}
			current.Labels = map[string]string{"changed": "true"}
			if err := live.Update(t.Context(), &current); err != nil {
				t.Fatal(err)
			}
		}
		cache := interceptor.NewClient(live, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*mcpv1alpha1.MCPToolset); ok {
					return apierrors.NewNotFound(schema.GroupResource{Group: mcpv1alpha1.GroupVersion.Group, Resource: "mcptoolsets"}, key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if out, ok := list.(*mcpv1alpha1.MCPBackendCredentialBindingList); ok {
					stale.DeepCopyInto(out)
					return nil
				}
				return c.List(ctx, list, opts...)
			},
		})
		liveLists := 0
		reader := interceptor.NewClient(live, interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				liveLists++
				return c.List(ctx, list, opts...)
			},
		})
		r := &MCPToolsetReconciler{Client: cache, APIReader: reader}
		if _, err := r.Reconcile(t.Context(), reconcile.Request{Namespace: "demo", Name: "ops"}); err != nil {
			t.Fatal(err)
		}
		approved := approvedCondition(t, live, binding.Name)
		if liveExists {
			if approved == nil || approved.Status != metav1.ConditionTrue {
				t.Errorf("the binding of a toolset the cache lags behind was changed: %+v", approved)
			}
			if liveLists != 0 {
				t.Errorf("listed bindings live %d times for a toolset that exists", liveLists)
			}
			continue
		}
		if approved == nil || approved.Status != metav1.ConditionFalse || approved.Reason != ReasonBackendCredentialPending ||
			!strings.Contains(approved.Message, "does not exist") {
			t.Errorf("got condition %+v, want Pending for a missing toolset", approved)
		}
		if approved := approvedCondition(t, live, deleting.Name); approved == nil || approved.Reason != ReasonBackendCredentialDeleting {
			t.Errorf("got condition %+v, want Deleting for a binding being deleted", approved)
		}
		var updated mcpv1alpha1.MCPBackendCredentialBinding
		if err := live.Get(t.Context(), client.ObjectKeyFromObject(binding), &updated); err != nil {
			t.Fatal(err)
		}
		if updated.Status.Approval == nil {
			t.Error("the approval pin was cleared")
		}
	}
}

// Bindings that share a token environment variable or provider report the
// conflict themselves, also against a gateway Secret annotation entry.
func TestBackendCredentialConflictsAreReportedOnBindings(t *testing.T) {
	scheme := credentialTestScheme(t)
	for _, tc := range []struct {
		name     string
		bindings []*mcpv1alpha1.MCPBackendCredentialBinding
		legacy   []backendCredentialBinding
		want     string
	}{
		{
			name: "token environment variable",
			bindings: []*mcpv1alpha1.MCPBackendCredentialBinding{
				testBinding("first", "provider-a", "MCPLO_TOOL_SHARED"), testBinding("second", "provider-b", "MCPLO_TOOL_SHARED"),
			},
			want: `token environment variable "MCPLO_TOOL_SHARED"`,
		},
		{
			name: "provider",
			bindings: []*mcpv1alpha1.MCPBackendCredentialBinding{
				testBinding("first", "provider-a", "MCPLO_TOOL_A"), testBinding("second", "provider-a", "MCPLO_TOOL_B"),
			},
			want: `OpenShell provider "provider-a"`,
		},
		{
			name:     "annotation entry",
			bindings: []*mcpv1alpha1.MCPBackendCredentialBinding{testBinding("first", "provider-a", "MCPLO_TOOL_SHARED")},
			legacy: []backendCredentialBinding{{
				Namespace: "demo", Toolset: "ops", Server: "second", Provider: "provider-b", TokenEnv: "MCPLO_TOOL_SHARED",
			}},
			want: `token environment variable "MCPLO_TOOL_SHARED"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			toolset := &mcpv1alpha1.MCPToolset{
				Namespace: "demo", Name: "ops", UID: "toolset-uid",
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"first", "second"}},
			}
			objects := []client.Object{toolset}
			for _, binding := range tc.bindings {
				objects = append(objects, binding)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
				WithStatusSubresource(&mcpv1alpha1.MCPBackendCredentialBinding{}).Build()
			r := &MCPToolsetReconciler{Client: c, APIReader: c}
			endpoints, identities := resolvedTestServers("first", "second")
			_, err := r.declarativeBackendCredentials(t.Context(), toolset, endpoints, identities, tc.legacy, testDelegation)
			if err == nil || errors.Is(err, errRetryBackendCredentialLookup) {
				t.Fatalf("got error %v, want a denial", err)
			}
			for _, binding := range tc.bindings {
				approved := approvedCondition(t, c, binding.Name)
				if approved == nil || approved.Reason != ReasonBackendCredentialConflict || !strings.Contains(approved.Message, tc.want) {
					t.Errorf("binding %s has condition %+v, want a conflict on %s", binding.Name, approved, tc.want)
				}
			}
		})
	}
}

// A binding held by another finalizer during deletion withdraws only its own
// credential.
func TestDeletingBindingDropsOnlyItsCredential(t *testing.T) {
	scheme := credentialTestScheme(t)
	toolset := &mcpv1alpha1.MCPToolset{
		Namespace: "demo", Name: "ops", UID: "toolset-uid",
		Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"first", "second"}},
	}
	deleting := testBinding("first", "provider-a", "MCPLO_TOOL_A")
	deleting.Finalizers = []string{"argocd.argoproj.io/finalizer"}
	deleting.DeletionTimestamp = new(metav1.Now())
	kept := testBinding("second", "provider-b", "MCPLO_TOOL_B")
	// A replacement for the deleting binding does not conflict with it.
	replacement := testBinding("first", "provider-a", "MCPLO_TOOL_A")
	replacement.Name = "ops-first-replacement"
	replacement.Status = mcpv1alpha1.MCPBackendCredentialBindingStatus{}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(toolset, deleting, kept, replacement).
		WithStatusSubresource(&mcpv1alpha1.MCPBackendCredentialBinding{}).Build()
	r := &MCPToolsetReconciler{Client: c, APIReader: c}
	endpoints, identities := resolvedTestServers("first", "second")
	result, err := r.declarativeBackendCredentials(t.Context(), toolset, endpoints, identities, nil, testDelegation)
	// Pinning the replacement reads the live server, which does not exist
	// here, so it is retried without granting its credential.
	if err != nil && !errors.Is(err, errRetryBackendCredentialLookup) {
		t.Fatalf("got error %v, want no denial", err)
	}
	if result.statusErr != nil {
		t.Fatal(result.statusErr)
	}
	if len(result.bindings) != 1 || result.bindings[0].Server != "second" {
		t.Fatalf("got bindings %+v, want only the binding of second", result.bindings)
	}
	if approved := approvedCondition(t, c, deleting.Name); approved == nil || approved.Status != metav1.ConditionFalse ||
		approved.Reason != ReasonBackendCredentialDeleting {
		t.Errorf("deleting binding has condition %+v, want Deleting", approved)
	}
	if approved := approvedCondition(t, c, kept.Name); approved == nil || approved.Status != metav1.ConditionTrue {
		t.Errorf("kept binding has condition %+v, want Approved", approved)
	}
}

// A binding is reported as unreferenced only if the live toolset does not
// reference its server either.
func TestUnreferencedBindingUsesLiveToolset(t *testing.T) {
	scheme := credentialTestScheme(t)
	live := &mcpv1alpha1.MCPToolset{
		Namespace: "demo", Name: "ops", UID: "toolset-uid",
		Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"backend", "added"}},
	}
	added := testBinding("added", "provider-a", "MCPLO_TOOL_A")
	added.Status = mcpv1alpha1.MCPBackendCredentialBindingStatus{}
	removed := testBinding("removed", "provider-b", "MCPLO_TOOL_B")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live, added, removed).
		WithStatusSubresource(&mcpv1alpha1.MCPBackendCredentialBinding{}).Build()
	r := &MCPToolsetReconciler{Client: c, APIReader: c}
	cached := live.DeepCopy()
	cached.Spec.Servers = []string{"backend"}
	endpoints, identities := resolvedTestServers("backend")
	if _, err := r.declarativeBackendCredentials(t.Context(), cached, endpoints, identities, nil, testDelegation); err != nil {
		t.Fatal(err)
	}
	if approved := approvedCondition(t, c, added.Name); approved != nil {
		t.Errorf("binding of a server the cache has not seen yet got condition %+v", approved)
	}
	if approved := approvedCondition(t, c, removed.Name); approved == nil || approved.Reason != ReasonBackendCredentialPending {
		t.Errorf("binding of an unreferenced server has condition %+v, want Pending", approved)
	}
}

// An invalid operator annotation is logged once per value, not on every
// reconcile.
func TestInvalidAnnotationIsLoggedOnce(t *testing.T) {
	var logged int
	ctx := log.IntoContext(t.Context(), funcr.New(func(string, string) { logged++ }, funcr.Options{}))
	var state backendCredentialState
	invalid := errors.New("invalid")
	for _, step := range []struct {
		value string
		err   error
		want  int
	}{
		{value: "a", err: invalid, want: 1},
		{value: "a", err: invalid, want: 1},
		{value: "b", err: invalid, want: 2},
		{value: "ok", want: 2},
		{value: "b", err: invalid, want: 3},
	} {
		state.logInvalidAnnotation(ctx, providerNamespacesAnnotation, step.value, step.err, "invalid annotation")
		if logged != step.want {
			t.Fatalf("after %q: got %d log entries, want %d", step.value, logged, step.want)
		}
	}
}

// Annotation entries of one toolset that share an OpenShell provider or token
// environment variable are denied once instead of failing every rollout.
func TestAnnotationEntriesSharingCredentialsAreDenied(t *testing.T) {
	scheme := credentialTestScheme(t)
	toolset := &mcpv1alpha1.MCPToolset{
		Namespace: "demo", Name: "ops", UID: "toolset-uid",
		Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"first", "second"}},
	}
	for _, tc := range []struct {
		name   string
		second codemode.BackendCredential
		want   string
	}{
		{name: "provider", second: codemode.BackendCredential{Provider: "provider-a", TokenEnv: "MCPLO_TOOL_B"}, want: "OpenShell provider"},
		{name: "token environment variable", second: codemode.BackendCredential{Provider: "provider-b", TokenEnv: "MCPLO_TOOL_A"}, want: "token environment variable"},
		{name: "distinct", second: codemode.BackendCredential{Provider: "provider-b", TokenEnv: "MCPLO_TOOL_B"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := make([]backendCredentialBinding, 0, 2)
			for i, credential := range []codemode.BackendCredential{{Provider: "provider-a", TokenEnv: "MCPLO_TOOL_A"}, tc.second} {
				server := toolset.Spec.Servers[i]
				entries = append(entries, backendCredentialBinding{
					Namespace: "demo", Toolset: "ops", ToolsetUID: toolset.UID, Server: server, ServerUID: types.UID(server + "-uid"),
					URL: "https://" + server + ".demo.svc:8443/mcp", BackendCredential: credential,
				})
			}
			annotation, err := json.Marshal(entries)
			if err != nil {
				t.Fatal(err)
			}
			servers := make([]client.Object, 0, len(toolset.Spec.Servers))
			for _, server := range toolset.Spec.Servers {
				servers = append(servers, &mcpv1.MCPServer{
					Namespace: "demo", Name: server, UID: types.UID(server + "-uid"), Generation: 1,
					Status: mcpv1.MCPServerStatus{
						VerifiedEndpointURL: "https://" + server + ".demo.svc:8443/mcp",
						Conditions: []metav1.Condition{{
							Type: ConditionTypeVerified, Status: metav1.ConditionTrue, Reason: "Verified", ObservedGeneration: 1,
						}},
					},
				})
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(servers...).Build()
			r := &MCPToolsetReconciler{Client: c, APIReader: c}
			endpoints, identities := resolvedTestServers(toolset.Spec.Servers...)
			_, err = r.bindBackendCredentials(t.Context(), toolset, endpoints, nil, identities, openShellGatewayConfig{bindings: string(annotation)})
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || errors.Is(err, errRetryBackendCredentialLookup) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got error %v, want a denial naming the shared %s", err, tc.want)
			}
		})
	}
}

// toolsetReadFails returns a client whose reads of an MCPToolset fail with a
// retry-class error, while bindings can be listed and updated.
func toolsetReadFails(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(credentialTestScheme(t)).WithObjects(objects...).
		WithStatusSubresource(&mcpv1alpha1.MCPBackendCredentialBinding{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*mcpv1alpha1.MCPToolset); ok {
					return apierrors.NewTimeoutError("temporary", 1)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
}

// A server whose binding is being deleted does not keep that binding's
// deployed credential while the live toolset cannot be read, also if a
// replacement binding for the same server waits for verification. A
// replacement that is already approved for the current toolset and server
// keeps its own credential, and other servers keep theirs. An approval for a
// previous toolset or server, or for a server whose identity is unknown,
// keeps nothing.
func TestDeletingBindingCredentialIsNotKeptDuringLookupFailure(t *testing.T) {
	const delegation = `{"provider-a":["demo"],"provider-b":["demo"],"provider-c":["demo"]}`
	deletedCredential := codemode.BackendCredential{Provider: "provider-a", TokenEnv: "MCPLO_TOOL_A"}
	replacementCredential := codemode.BackendCredential{Provider: "provider-c", TokenEnv: "MCPLO_TOOL_C"}
	for _, tc := range []struct {
		name            string
		replacement     codemode.BackendCredential
		approved        bool
		approval        *mcpv1alpha1.MCPBackendCredentialBindingApproval
		unknownServer   bool
		keepDeleted     bool
		keepReplacement bool
	}{
		{name: "replacement waits for approval", replacement: deletedCredential},
		{name: "approved replacement with another credential", replacement: replacementCredential, approved: true,
			keepReplacement: true},
		{name: "approved replacement with the same credential", replacement: deletedCredential, approved: true, keepDeleted: true},
		{name: "replacement approved for a previous toolset", replacement: deletedCredential, approved: true,
			approval: &mcpv1alpha1.MCPBackendCredentialBindingApproval{ToolsetUID: "old-toolset-uid", ServerUID: "first-uid"}},
		{name: "replacement approved for a previous server", replacement: deletedCredential, approved: true,
			approval: &mcpv1alpha1.MCPBackendCredentialBindingApproval{ToolsetUID: "toolset-uid", ServerUID: "old-first-uid"}},
		{name: "approved replacement for a server of unknown identity", replacement: deletedCredential, approved: true,
			unknownServer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			toolset := &mcpv1alpha1.MCPToolset{
				Namespace: "demo", Name: "ops", UID: "toolset-uid",
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"first", "second"}},
			}
			deleting := testBinding("first", deletedCredential.Provider, deletedCredential.TokenEnv)
			deleting.Finalizers = []string{"argocd.argoproj.io/finalizer"}
			deleting.DeletionTimestamp = new(metav1.Now())
			replacement := testBinding("first", tc.replacement.Provider, tc.replacement.TokenEnv)
			replacement.Name = "ops-first-replacement"
			if !tc.approved {
				replacement.Status = mcpv1alpha1.MCPBackendCredentialBindingStatus{}
			}
			if tc.approval != nil {
				replacement.Status.Approval = tc.approval
			}
			kept := testBinding("second", "provider-b", "MCPLO_TOOL_B")
			c := toolsetReadFails(t, toolset, deleting, replacement, kept)
			r := &MCPToolsetReconciler{Client: c, APIReader: c}
			endpoints, identities := resolvedTestServers("first", "second")
			var unresolved []UnresolvedServer
			if tc.unknownServer {
				// A server being deleted resolves without an endpoint and
				// without an identity.
				endpoints, identities = endpoints[1:], map[string]backendIdentity{"second": identities["second"]}
				unresolved = []UnresolvedServer{{Server: "first", Reason: ResolveReasonDeleting}}
			}
			credentials, err := r.bindBackendCredentials(t.Context(), toolset, endpoints, unresolved, identities,
				openShellGatewayConfig{providerNamespaces: delegation})
			if !errors.Is(err, errRetryBackendCredentialLookup) {
				t.Fatalf("got error %v, want a retry", err)
			}
			if got := credentials.keep("first", &deletedCredential, true); got != tc.keepDeleted {
				t.Errorf("got keep %t for the credential of the binding being deleted, want %t", got, tc.keepDeleted)
			}
			if tc.replacement != deletedCredential {
				if got := credentials.keep("first", &replacementCredential, true); got != tc.keepReplacement {
					t.Errorf("got keep %t for the credential of the approved replacement, want %t", got, tc.keepReplacement)
				}
			}
			if !credentials.keep("second", &codemode.BackendCredential{Provider: "provider-b", TokenEnv: "MCPLO_TOOL_B"}, true) {
				t.Error("the credential of an unaffected server was withdrawn")
			}
			if approved := approvedCondition(t, c, deleting.Name); approved == nil || approved.Reason != ReasonBackendCredentialDeleting {
				t.Errorf("deleting binding has condition %+v, want Deleting", approved)
			}
		})
	}
}

// A conflict known from the binding list is denied also when the live toolset
// cannot be read.
func TestBackendCredentialConflictIsDeniedDuringLookupFailure(t *testing.T) {
	toolset := &mcpv1alpha1.MCPToolset{
		Namespace: "demo", Name: "ops", UID: "toolset-uid",
		Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"first"}},
	}
	approved := testBinding("first", "provider-a", "MCPLO_TOOL_A")
	second := testBinding("first", "provider-b", "MCPLO_TOOL_B")
	second.Name = "ops-first-second"
	second.Status = mcpv1alpha1.MCPBackendCredentialBindingStatus{}
	c := toolsetReadFails(t, toolset, approved, second)
	r := &MCPToolsetReconciler{Client: c, APIReader: c}
	endpoints, identities := resolvedTestServers("first")
	credentials, err := r.bindBackendCredentials(t.Context(), toolset, endpoints, nil, identities,
		openShellGatewayConfig{providerNamespaces: testDelegation})
	if err == nil || errors.Is(err, errRetryBackendCredentialLookup) {
		t.Fatalf("got error %v, want a denial", err)
	}
	if credentials.statusErr != nil {
		t.Fatal(credentials.statusErr)
	}
	for _, binding := range []*mcpv1alpha1.MCPBackendCredentialBinding{approved, second} {
		if condition := approvedCondition(t, c, binding.Name); condition == nil || condition.Reason != ReasonBackendCredentialConflict {
			t.Errorf("binding %s has condition %+v, want Conflict", binding.Name, condition)
		}
	}
}

// A binding of a server the toolset no longer references is reported against
// the live toolset. While that cannot be read, the report is retried without
// holding up the toolset.
func TestUnreferencedBindingReportIsRetriedDuringLookupFailure(t *testing.T) {
	toolset := &mcpv1alpha1.MCPToolset{
		Namespace: "demo", Name: "ops", UID: "toolset-uid",
		Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"backend"}},
	}
	for _, tc := range []struct {
		name          string
		server        string
		wantRetry     bool
		wantStatusErr bool
	}{
		{name: "unreferenced", server: "removed", wantStatusErr: true},
		{name: "referenced", server: "backend", wantRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding := testBinding(tc.server, "provider-a", "MCPLO_TOOL_A")
			c := toolsetReadFails(t, toolset, binding)
			r := &MCPToolsetReconciler{Client: c, APIReader: c}
			endpoints, identities := resolvedTestServers("backend")
			result, err := r.declarativeBackendCredentials(t.Context(), toolset, endpoints, identities, nil, testDelegation)
			if errors.Is(err, errRetryBackendCredentialLookup) != tc.wantRetry || (!tc.wantRetry && err != nil) {
				t.Fatalf("got error %v, want retry %t", err, tc.wantRetry)
			}
			if (result.statusErr != nil) != tc.wantStatusErr {
				t.Fatalf("got status error %v, want one %t", result.statusErr, tc.wantStatusErr)
			}
			if len(result.bindings) > 0 {
				t.Fatalf("a credential was granted: %+v", result.bindings)
			}
		})
	}
}

// Credentials are also checked together with all verified endpoints, so a
// combination OpenShell rejects is denied instead of failing every rollout.
func TestCredentialedEndpointsAreCheckedTogether(t *testing.T) {
	scheme := credentialTestScheme(t)
	for _, tc := range []struct {
		name  string
		urls  map[string]string
		extra []codemode.Endpoint
		want  string
	}{
		{name: "distinct hosts", urls: map[string]string{
			"first": "https://first.demo.svc:8443/mcp", "second": "https://second.demo.svc:8443/mcp",
		}},
		{name: "shared host and port", urls: map[string]string{
			"first": "https://shared.demo.svc:8443/a", "second": "https://shared.demo.svc:8443/b",
		}, want: "same host and port"},
		{name: "uncredentialed endpoint at the same host and port", urls: map[string]string{
			"first": "https://first.demo.svc:8443/mcp", "second": "https://second.demo.svc:8443/mcp",
		}, extra: []codemode.Endpoint{{Server: "plain", URL: "https://first.demo.svc:8443/other"}}, want: "same host and port"},
		// The endpoint validation of the toolset reports these.
		{name: "endpoint invalid without credentials", urls: map[string]string{
			"first": "https://first.demo.svc:8443/mcp", "second": "https://second.demo.svc:8443/mcp",
		}, extra: []codemode.Endpoint{{Server: "plain", URL: "ftp://plain.demo.svc/mcp"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			toolset := &mcpv1alpha1.MCPToolset{
				Namespace: "demo", Name: "ops", UID: "toolset-uid",
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"first", "second", "plain"}},
			}
			entries := make([]backendCredentialBinding, 0, 2)
			servers := make([]client.Object, 0, 2)
			_, identities := resolvedTestServers("first", "second", "plain")
			var endpoints []codemode.Endpoint
			credentials := []codemode.BackendCredential{
				{Provider: "provider-a", TokenEnv: "MCPLO_TOOL_A"}, {Provider: "provider-b", TokenEnv: "MCPLO_TOOL_B"},
			}
			for i, server := range []string{"first", "second"} {
				entries = append(entries, backendCredentialBinding{
					Namespace: "demo", Toolset: "ops", ToolsetUID: toolset.UID, Server: server, ServerUID: types.UID(server + "-uid"),
					URL: tc.urls[server], BackendCredential: credentials[i],
				})
				servers = append(servers, &mcpv1.MCPServer{
					Namespace: "demo", Name: server, UID: types.UID(server + "-uid"), Generation: 1,
					Status: mcpv1.MCPServerStatus{
						VerifiedEndpointURL: tc.urls[server],
						Conditions: []metav1.Condition{{
							Type: ConditionTypeVerified, Status: metav1.ConditionTrue, Reason: "Verified", ObservedGeneration: 1,
						}},
					},
				})
				endpoints = append(endpoints, codemode.Endpoint{Server: server, URL: tc.urls[server]})
			}
			endpoints = append(endpoints, tc.extra...)
			annotation, err := json.Marshal(entries)
			if err != nil {
				t.Fatal(err)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(servers...).Build()
			r := &MCPToolsetReconciler{Client: c, APIReader: c}
			_, err = r.bindBackendCredentials(t.Context(), toolset, endpoints, nil, identities, openShellGatewayConfig{bindings: string(annotation)})
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || errors.Is(err, errRetryBackendCredentialLookup) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got error %v, want a denial naming the %s", err, tc.want)
			}
		})
	}
}
