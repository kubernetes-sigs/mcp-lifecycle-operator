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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	framework "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

// Exercise discovered base APIs and a disjoint, v1-only post-upgrade server.
func TestDiscoveredPhaseAPIsOverHTTP(t *testing.T) {
	for _, tc := range []struct {
		name           string
		versions       []string
		excluded       string
		oldest, latest string
	}{
		{"stable 0.4", []string{"v1beta1", "v1alpha1"}, "", "v1alpha1", "v1beta1"},
		{"unordered GA", []string{"v1beta1", "v1", "v1alpha1"}, "", "v1alpha1", "v1"},
		{"gateway only alpha", []string{"v1alpha1", "v1", "v1beta1"}, "v1alpha1", "v1beta1", "v1"},
		{"future versions", []string{"v2", "v2beta10", "v2beta2"}, "", "v2beta2", "v2"},
		{"numeric beta", []string{"v2beta10", "v2beta2"}, "", "v2beta2", "v2beta10"},
		{"stability before major", []string{"v1", "v2beta1"}, "", "v2beta1", "v1"},
		{"discovered resource name", []string{"v2"}, "", "v2", "v2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := validTestState("phase-apis")
			fixture := newPhaseAPIHTTPFixture(t, state)
			fixture.versions, fixture.oldest, fixture.latest = tc.versions, tc.oldest, tc.latest
			fixture.preferred = tc.versions[0]
			if tc.name == "discovered resource name" {
				fixture.resourceName = "historicalservers"
			}
			if tc.excluded != "" {
				fixture.resourceLists[tc.excluded] = []metav1.APIResource{{Name: "gatewaybindings", Kind: "GatewayBinding", Namespaced: true}}
			}
			server := httptest.NewServer(http.HandlerFunc(fixture.serveHTTP))
			defer server.Close()
			config := &rest.Config{Host: server.URL, ContentType: "application/json", AcceptContentTypes: "application/json", QPS: 1000, Burst: 1000}
			client, err := klient.New(config)
			if err != nil {
				t.Fatal(err)
			}
			cfg := envconf.New().WithClient(client)
			reader, err := newScenarioReader(config)
			if err != nil {
				t.Fatal(err)
			}
			creation, pre, err := discoverBaseAPIs(t.Context(), config)
			if err != nil {
				t.Fatal(err)
			}
			for _, dst := range []*framework.UpgradeResources{&state.Stable, &state.Mutable} {
				fixture := migrationFixture(dst.Name, dst.Namespace, 1)
				creationAPI, err := createMCPServer(t.Context(), cfg, fixture, creation, pre)
				if err != nil {
					t.Fatal(err)
				}
				state.CreationAPI = creationAPI
				if creationAPI != "mcp.x-k8s.io/"+tc.oldest {
					t.Fatalf("creation provenance=%s", creationAPI)
				}
				if err := checkCreateReadback(t.Context(), reader, fixture, pre); err != nil {
					t.Fatal(err)
				}
				if err := waitForMCPServerReady(t.Context(), cfg, dst.Namespace, dst.Name, pre); err != nil {
					t.Fatal(err)
				}
				ids, err := framework.CaptureUpgradeResources(t.Context(), reader, dst.Namespace, dst.Name, pre)
				if err != nil {
					t.Fatal(err)
				}
				*dst = ids
				if err := framework.CheckMutableReplicaState(t.Context(), reader, ids, 0, 1, pre); err != nil {
					t.Fatal(err)
				}
			}
			previous, err := requestReplicaTransition(t.Context(), reader, state.Mutable, 2, pre, &state.Mutable)
			if err != nil {
				t.Fatal(err)
			}
			if err := framework.CheckMutableReplicaState(t.Context(), reader, state.Mutable, previous, 2, pre); err != nil {
				t.Fatal(err)
			}
			state.Mutable, err = framework.CaptureUpgradeResources(t.Context(), reader, state.Namespace, state.Mutable.Name, pre)
			if err != nil {
				t.Fatal(err)
			}
			fixture.mu.Lock()
			fixture.post = true
			boundary := len(fixture.requests)
			fixture.mu.Unlock()
			reader, err = newScenarioReader(config)
			if err != nil {
				t.Fatal(err)
			}
			if err := checkMigrationBaseline(t.Context(), reader, state); err != nil {
				t.Fatal(err)
			}
			previous, err = requestReplicaTransition(t.Context(), reader, state.Mutable, 3, framework.PostUpgrade, &state.Mutable)
			if err != nil {
				t.Fatal(err)
			}
			if err := framework.CheckMutableReplicaState(t.Context(), reader, state.Mutable, previous, 3, framework.PostUpgrade); err != nil {
				t.Fatal(err)
			}
			probes := 0
			if err := framework.CheckUpgradeSample(t.Context(), reader, state.Stable, func(context.Context) error { probes++; return nil }); err != nil {
				t.Fatal(err)
			}
			if err := framework.CheckUpgradeBackingSample(t.Context(), reader, state.Stable, func(context.Context) error { probes++; return nil }); err != nil {
				t.Fatal(err)
			}
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			if len(fixture.rejected) != 0 || probes != 2 {
				t.Fatalf("rejected=%v probes=%d", fixture.rejected, probes)
			}
			assertPhaseAPIRequests(t, fixture.requests, boundary, fixture.resourceName, tc.oldest, tc.latest)
		})
	}
}

func assertPhaseAPIRequests(t *testing.T, requests []string, boundary int, resourceName, oldest, latest string) {
	t.Helper()
	for _, req := range requests[:boundary] {
		if strings.Contains(req, "/namespaces/") && strings.Contains(req, "/"+resourceName) {
			want := latest
			if strings.HasPrefix(req, "POST ") {
				want = oldest
			}
			if !strings.Contains(req, "/mcp.x-k8s.io/"+want+"/") {
				t.Errorf("base wire route: %s, want %s", req, want)
			}
		}
	}
	for _, req := range requests[boundary:] {
		if req == "GET /apis/mcp.x-k8s.io" {
			t.Error("post-upgrade must not rediscover the base")
		}
		if strings.Contains(req, "/apis/mcp.x-k8s.io/") && !strings.HasSuffix(req, "/mcp.x-k8s.io/v1") && !strings.Contains(req, "/mcp.x-k8s.io/v1/") {
			t.Errorf("post-upgrade legacy API request: %s", req)
		}
	}
}

func TestBaseDiscoveryFailsClosedOverHTTP(t *testing.T) {
	for _, tc := range []struct {
		name        string
		versions    []string
		resources   []metav1.APIResource
		failurePath string
		code        int
		cancel      bool
	}{
		{name: "no versions", versions: []string{}},
		{name: "empty resources"},
		{name: "gateway only", resources: []metav1.APIResource{{Name: "gatewaybindings", Kind: "GatewayBinding", Namespaced: true}}},
		{name: "subresource only", resources: []metav1.APIResource{{Name: "mcpservers/status", Kind: "MCPServer", Namespaced: true}}},
		{name: "cluster scoped only", resources: []metav1.APIResource{{Name: "mcpservers", Kind: "MCPServer"}}},
		{name: "group forbidden", failurePath: "/apis/mcp.x-k8s.io", code: 403},
		{name: "group missing", failurePath: "/apis/mcp.x-k8s.io", code: 404},
		{name: "group unavailable", failurePath: "/apis/mcp.x-k8s.io", code: 503},
		{name: "advertised forbidden", failurePath: "/apis/mcp.x-k8s.io/v1alpha1", code: 403},
		{name: "advertised missing", failurePath: "/apis/mcp.x-k8s.io/v1alpha1", code: 404},
		{name: "advertised unavailable", failurePath: "/apis/mcp.x-k8s.io/v1alpha1", code: 503},
		{name: "canceled", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPhaseAPIHTTPFixture(t, validTestState("discovery-error"))
			if tc.versions != nil {
				fixture.versions = tc.versions
			}
			if tc.failurePath != "" {
				fixture.failures["GET "+tc.failurePath] = tc.code
			} else if !tc.cancel {
				for _, v := range fixture.versions {
					fixture.resourceLists[v] = tc.resources
				}
			}
			server := httptest.NewServer(http.HandlerFunc(fixture.serveHTTP))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if tc.cancel {
				cancel()
			}
			if _, _, err := discoverBaseAPIs(ctx, &rest.Config{Host: server.URL}); err == nil {
				t.Fatal("incomplete discovery accepted")
			}
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			for _, req := range fixture.requests {
				if strings.Contains(req, "/namespaces/") || !strings.HasPrefix(req, "GET /apis/mcp.x-k8s.io") {
					t.Errorf("discovery performed unrelated work: %s", req)
				}
			}
		})
	}
}

func TestSelectedBaseRouteErrorsNeverFallBackOverHTTP(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut} {
		for _, code := range []int{403, 404, 503} {
			t.Run(fmt.Sprintf("%s-%d", method, code), func(t *testing.T) {
				state := validTestState("selected-route")
				fixture := newPhaseAPIHTTPFixture(t, state)
				server := httptest.NewServer(http.HandlerFunc(fixture.serveHTTP))
				defer server.Close()
				config := &rest.Config{Host: server.URL, QPS: 1000, Burst: 1000}
				creation, pre, err := discoverBaseAPIs(t.Context(), config)
				if err != nil {
					t.Fatal(err)
				}
				client, err := klient.New(config)
				if err != nil {
					t.Fatal(err)
				}
				reader, err := newScenarioReader(config)
				if err != nil {
					t.Fatal(err)
				}
				path := "/apis/mcp.x-k8s.io/v1beta1/namespaces/" + state.Namespace + "/mcpservers/" + state.Stable.Name
				if method == http.MethodPost {
					path = "/apis/mcp.x-k8s.io/v1alpha1/namespaces/" + state.Namespace + "/mcpservers"
				}
				fixture.mu.Lock()
				fixture.failures[method+" "+path] = code
				fixture.mu.Unlock()
				ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
				defer cancel()
				switch method {
				case http.MethodPost:
					_, err = createMCPServer(ctx, envconf.New().WithClient(client), migrationFixture(state.Stable.Name, state.Namespace, 1), creation, pre)
				case http.MethodPut:
					_, err = requestReplicaTransition(ctx, reader, state.Stable, 2, pre)
				default:
					_, err = framework.ReadUpgradeMCPServer(ctx, reader, state.Namespace, state.Stable.Name, pre)
				}
				if err == nil {
					t.Fatal("selected route error hidden")
				}
				fixture.mu.Lock()
				defer fixture.mu.Unlock()
				hit := false
				for _, req := range fixture.requests {
					hit = hit || req == method+" "+path
					if !strings.Contains(req, "/namespaces/") {
						continue
					}
					want := "/mcp.x-k8s.io/v1beta1/"
					if strings.HasPrefix(req, "POST ") {
						want = "/mcp.x-k8s.io/v1alpha1/"
					}
					if !strings.Contains(req, want) {
						t.Errorf("API fallback after selected route failure: %s", req)
					}
				}
				if !hit {
					t.Fatalf("selected route was never exercised: %v", fixture.requests)
				}
			})
		}
	}
}

// phaseAPIHTTPFixture serves only the expected phase APIs; it is not an API server
// conversion emulator. v1 fixture data is encoded directly on each native route.
type phaseAPIHTTPFixture struct {
	t                                  *testing.T
	mu                                 sync.Mutex
	post                               bool
	versions                           []string
	oldest, latest, preferred          string
	resourceName                       string
	resourceLists                      map[string][]metav1.APIResource
	failures                           map[string]int
	namespace, stableName, mutableName string
	requests, rejected                 []string
	objects                            map[string]runtime.Object
}

func newPhaseAPIHTTPFixture(t *testing.T, state State) *phaseAPIHTTPFixture {
	objects := map[string]runtime.Object{}
	for _, ids := range []framework.UpgradeResources{state.Stable, state.Mutable} {
		fixture := migrationFixture(ids.Name, ids.Namespace, 1)
		fixture.UID, fixture.Generation, fixture.ResourceVersion = types.UID(ids.MCPServerUID), 1, "1"
		objects["mcpservers/"+ids.Name] = fixture
		//nolint:modernize // Keep keyed metadata for external Kubernetes API structs.
		objects["deployments/"+ids.Name] = &appsv1.Deployment{
			TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
			ObjectMeta: metav1.ObjectMeta{Name: ids.Name, Namespace: ids.Namespace, UID: types.UID(ids.DeploymentUID), Generation: 1},
			Spec:       appsv1.DeploymentSpec{Replicas: new(int32(1)), Template: ids.DeploymentTemplate, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": ids.Name}}},
			Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, ReadyReplicas: 1, AvailableReplicas: 1},
		}
		objects["services/"+ids.Name] = &corev1.Service{APIVersion: "v1", Kind: "Service", Name: ids.Name, Namespace: ids.Namespace, UID: types.UID(ids.ServiceUID)}
		objects["networkpolicies/"+ids.Name] = &networkingv1.NetworkPolicy{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy", Name: ids.Name, Namespace: ids.Namespace, UID: types.UID(ids.NetworkPolicyUID)}
	}
	return &phaseAPIHTTPFixture{resourceName: "mcpservers", versions: []string{"v1beta1", "v1alpha1"}, oldest: "v1alpha1", latest: "v1beta1", preferred: "v1beta1", resourceLists: map[string][]metav1.APIResource{}, failures: map[string]int{}, t: t, namespace: state.Namespace, stableName: state.Stable.Name, mutableName: state.Mutable.Name, objects: objects}
}

func (f *phaseAPIHTTPFixture) serveHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	version := f.latest
	if f.post {
		version = "v1"
	}
	path := r.URL.Path
	f.requests = append(f.requests, r.Method+" "+path)
	if code := f.failures[r.Method+" "+path]; code != 0 {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(&metav1.Status{APIVersion: "v1", Kind: "Status", Status: metav1.StatusFailure, Code: int32(code), Message: "injected route failure"})
		return
	}
	if f.serveDiscovery(w, r) {
		return
	}
	_, resource, namespaced := strings.Cut(path, "/namespaces/"+f.namespace+"/")
	if path == "/api/v1/pods" || (namespaced && resource == "pods") {
		list := &corev1.PodList{APIVersion: "v1", Kind: "PodList"}
		for _, name := range []string{f.stableName, f.mutableName} {
			if r.URL.Query().Get("labelSelector") != "app="+name {
				continue
			}
			count := *f.objects["mcpservers/"+name].(*mcpv1.MCPServer).Spec.Runtime.Replicas
			for i := range count {
				podName := fmt.Sprintf("%s-%d", name, i)
				list.Items = append(list.Items, corev1.Pod{Name: podName, Namespace: f.namespace, UID: types.UID(podName + "-uid"), Labels: map[string]string{"app": name}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "server"}}}})
			}
		}
		_ = json.NewEncoder(w).Encode(list)
		return
	}
	isCR := strings.Contains(path, "/"+f.resourceName)
	baseCreate := !f.post && r.Method == http.MethodPost && path == "/apis/mcp.x-k8s.io/"+f.oldest+"/namespaces/"+f.namespace+"/"+f.resourceName
	if isCR {
		resource = strings.Replace(resource, f.resourceName, "mcpservers", 1)
	}
	if isCR && !baseCreate && !strings.HasPrefix(path, "/apis/mcp.x-k8s.io/"+version+"/") {
		f.rejected = append(f.rejected, r.Method+" "+path)
		http.Error(w, `{"kind":"Status","apiVersion":"v1","code":404}`, http.StatusNotFound)
		return
	}
	if baseCreate || (isCR && r.Method == http.MethodPut) {
		body := &mcpv1.MCPServer{}
		if err := json.NewDecoder(r.Body).Decode(body); err != nil {
			f.t.Error(err)
			w.WriteHeader(400)
			return
		}
		wantVersion := "mcp.x-k8s.io/" + version
		if baseCreate {
			wantVersion = "mcp.x-k8s.io/" + f.oldest
		}
		if body.APIVersion != wantVersion {
			f.t.Errorf("body API=%s, want %s", body.APIVersion, wantVersion)
		}
		saved := f.objects["mcpservers/"+body.Name].(*mcpv1.MCPServer)
		body.UID, body.Generation, body.ResourceVersion = saved.UID, saved.Generation, "2"
		if !baseCreate {
			body.Generation++
		}
		f.objects["mcpservers/"+body.Name] = body
		dep := f.objects["deployments/"+body.Name].(*appsv1.Deployment)
		count := *body.Spec.Runtime.Replicas
		dep.Spec.Replicas = new(count)
		dep.Status.Replicas, dep.Status.ReadyReplicas, dep.Status.AvailableReplicas = count, count, count
		resource = "mcpservers/" + body.Name
	}
	obj, ok := f.objects[resource]
	if !namespaced || !ok {
		http.NotFound(w, r)
		return
	}
	if cr, ok := obj.(*mcpv1.MCPServer); ok {
		cr.TypeMeta = metav1.TypeMeta{APIVersion: "mcp.x-k8s.io/" + version, Kind: "MCPServer"}
		if baseCreate {
			cr.APIVersion = "mcp.x-k8s.io/" + f.oldest
		}
		cr.Status.ObservedGeneration = cr.Generation
		cr.Status.Conditions = nil
		for _, kind := range []string{"Available", "Accepted", "Verified"} {
			cr.Status.Conditions = append(cr.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionTrue, ObservedGeneration: cr.Generation})
		}
	}
	_ = json.NewEncoder(w).Encode(obj)
}

// Called under the fixture lock, just like workload handling.
func (f *phaseAPIHTTPFixture) serveDiscovery(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path
	versions := f.versions
	if f.post {
		versions = []string{"v1"}
	}
	mcpGroup := metav1.APIGroup{APIVersion: "v1", Kind: "APIGroup", Name: "mcp.x-k8s.io", PreferredVersion: metav1.GroupVersionForDiscovery{GroupVersion: "mcp.x-k8s.io/" + f.preferred, Version: f.preferred}}
	for _, v := range versions {
		mcpGroup.Versions = append(mcpGroup.Versions, metav1.GroupVersionForDiscovery{GroupVersion: "mcp.x-k8s.io/" + v, Version: v})
	}
	if f.post {
		mcpGroup.PreferredVersion = mcpGroup.Versions[0]
	}
	switch path {
	case "/api":
		_ = json.NewEncoder(w).Encode(&metav1.APIVersions{APIVersion: "v1", Kind: "APIVersions", Versions: []string{"v1"}})
		return true
	case "/apis/mcp.x-k8s.io":
		if f.post {
			f.rejected = append(f.rejected, r.Method+" "+path)
			http.NotFound(w, r)
			return true
		}
		_ = json.NewEncoder(w).Encode(mcpGroup)
		return true
	case "/apis":
		groups := []metav1.APIGroup{mcpGroup}
		for group, v := range map[string]string{"apps": "v1", "networking.k8s.io": "v1"} {
			gv := metav1.GroupVersionForDiscovery{GroupVersion: group + "/" + v, Version: v}
			groups = append(groups, metav1.APIGroup{Name: group, Versions: []metav1.GroupVersionForDiscovery{gv}, PreferredVersion: gv})
		}
		_ = json.NewEncoder(w).Encode(&metav1.APIGroupList{APIVersion: "v1", Kind: "APIGroupList", Groups: groups})
		return true
	}
	discovery := map[string][]metav1.APIResource{
		"/api/v1":                    {{Name: "pods", Kind: "Pod", Namespaced: true}, {Name: "services", Kind: "Service", Namespaced: true}},
		"/apis/apps/v1":              {{Name: "deployments", Kind: "Deployment", Namespaced: true}},
		"/apis/networking.k8s.io/v1": {{Name: "networkpolicies", Kind: "NetworkPolicy", Namespaced: true}},
	}
	for _, v := range versions {
		list, ok := f.resourceLists[v]
		if !ok {
			list = []metav1.APIResource{{Name: f.resourceName, Kind: "MCPServer", Namespaced: true}}
		}
		discovery["/apis/mcp.x-k8s.io/"+v] = list
	}
	if list, ok := discovery[path]; ok {
		gv := strings.TrimPrefix(strings.TrimPrefix(path, "/apis/"), "/api/")
		_ = json.NewEncoder(w).Encode(&metav1.APIResourceList{APIVersion: "v1", Kind: "APIResourceList", GroupVersion: gv, APIResources: list})
		return true
	}
	return false
}
