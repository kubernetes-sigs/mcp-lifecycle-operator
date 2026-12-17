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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

func TestMigrationBaselineUsesNativeV1GETForBothWorkloads(t *testing.T) {
	state := validTestState("migration-native")
	var reads []string
	var mu sync.Mutex
	broken := ""
	const refusal = `conversion webhook for mcp.x-k8s.io/v1beta1, Kind=MCPServer failed: Post "https://mcp-lifecycle-operator-webhook-service.mcp-lifecycle-operator-system.svc:443/convert?timeout=30s": dial tcp 10.96.161.241:443: connect: connection refused`
	failureMessage, persistent := refusal, false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			t.Errorf("migration proof must not write: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/api":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIVersions","versions":["v1"]}`)
		case "/apis":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIGroupList","groups":[{"name":"mcp.x-k8s.io","versions":[{"groupVersion":"mcp.x-k8s.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"mcp.x-k8s.io/v1","version":"v1"}}]}`)
		case "/apis/mcp.x-k8s.io/v1":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"mcp.x-k8s.io/v1","resources":[{"name":"mcpservers","namespaced":true,"kind":"MCPServer","verbs":["get"]}]}`)
		default:
			for _, ids := range []struct {
				name       string
				replicas   int32
				uid        string
				generation int64
			}{
				{state.Stable.Name, 1, state.Stable.MCPServerUID, state.Stable.Generation},
				{state.Mutable.Name, 2, state.Mutable.MCPServerUID, state.Mutable.Generation},
			} {
				if r.URL.Path != "/apis/mcp.x-k8s.io/v1/namespaces/"+state.Namespace+"/mcpservers/"+ids.name {
					continue
				}
				reads = append(reads, ids.name)
				if failureMessage != "" {
					w.WriteHeader(http.StatusInternalServerError)
					_ = json.NewEncoder(w).Encode(&metav1.Status{
						APIVersion: "v1", Kind: "Status",
						Status: metav1.StatusFailure, Code: http.StatusInternalServerError,
						Reason: metav1.StatusReasonUnknown, Message: failureMessage,
					})
					if !persistent {
						failureMessage = ""
					}
					return
				}
				fixture := migrationFixture(ids.name, state.Namespace, ids.replicas)
				fixture.Annotations[createOwnershipAnnotation] = "own-create-token"
				if broken == ids.name {
					fixture.Spec.Config.Arguments = nil
					broken = "" // A second GET would incorrectly hide this semantic failure.
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"apiVersion": "mcp.x-k8s.io/v1", "kind": "MCPServer",
					"metadata": map[string]any{"name": ids.name, "namespace": state.Namespace, "uid": ids.uid, "generation": ids.generation, "labels": fixture.Labels, "annotations": fixture.Annotations},
					"spec":     fixture.Spec,
				})
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	reader, err := newScenarioReader(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := checkMigrationBaseline(ctx, reader, state); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotReads := strings.Join(reads, ",")
	mu.Unlock()
	if gotReads != "stable,stable,mutable" {
		t.Fatalf("v1 reads=%s", gotReads)
	}
	for _, name := range []string{state.Stable.Name, state.Mutable.Name} {
		mu.Lock()
		broken = name
		reads = nil
		mu.Unlock()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		err := checkMigrationBaseline(ctx, reader, state)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "spec.config.arguments changed") {
			t.Fatalf("lost %s migration data accepted before writes: %v", name, err)
		}
		mu.Lock()
		gotReads = strings.Join(reads, ",")
		mu.Unlock()
		want := "stable"
		if name == state.Mutable.Name {
			want += ",mutable"
		}
		if gotReads != want {
			t.Fatalf("semantic failure retried: reads=%s", gotReads)
		}
	}
	t.Run("unsupported kind fails immediately", func(t *testing.T) {
		mu.Lock()
		failureMessage = `conversion webhook for mcp.x-k8s.io/v1beta1, Kind=MCPServer failed: no kind MCPServer is registered for version mcp.x-k8s.io/v1`
		reads = nil
		mu.Unlock()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := checkMigrationBaseline(ctx, reader, state)
		mu.Lock()
		defer mu.Unlock()
		if err == nil || !strings.Contains(err.Error(), "no kind MCPServer") || len(reads) != 1 {
			t.Fatalf("unsupported conversion must not retry: err=%v reads=%v", err, reads)
		}
	})
	for _, cancelEarly := range []bool{false, true} {
		t.Run(map[bool]string{false: "refusal deadline", true: "refusal cancellation"}[cancelEarly], func(t *testing.T) {
			mu.Lock()
			failureMessage, persistent, reads = refusal, true, nil
			mu.Unlock()
			ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
			defer cancel()
			want := context.DeadlineExceeded
			if cancelEarly {
				timer := time.AfterFunc(150*time.Millisecond, cancel)
				defer timer.Stop()
				want = context.Canceled
			}
			start := time.Now()
			err := checkMigrationBaseline(ctx, reader, state)
			var status apierrors.APIStatus
			if !errors.Is(err, want) || !errors.As(err, &status) || status.Status().Message != refusal {
				t.Fatalf("lost context or last API refusal: %v", err)
			}
			if time.Since(start) > time.Second {
				t.Fatalf("context did not bound retries: %s", time.Since(start))
			}
		})
	}
}

func TestScenarioFeaturesReadStateWhenExecuted(t *testing.T) {
	state := &State{}
	continual := StableAvailabilityCheck(state)
	_ = PostUpgradeFeature(state)
	if state.Stable.Namespace != "" || state.Mutable.Namespace != "" {
		t.Fatal("test requires feature builders to be created before state is populated")
	}
	populated := validTestState("run-timing")
	populated.Stable.DeploymentTemplate.Labels = map[string]string{"app": populated.Stable.Name}
	*state = populated // Represents PrepareFeature and BaselineFeature completing.

	fixture := &scenarioTimingHTTPFixture{
		t: t, state: populated, backing: newPhaseAPIHTTPFixture(t, populated), counts: map[string]int{},
	}
	server := httptest.NewServer(http.HandlerFunc(fixture.serveHTTP))
	t.Cleanup(server.Close)
	client, err := klient.New(&rest.Config{
		Host: server.URL, ContentType: "application/json", AcceptContentTypes: "application/json",
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := envconf.New().WithClient(client)

	stable, mutable := postUpgradeSnapshot(state)
	if stable.Name != populated.Stable.Name || stable.Namespace != populated.Stable.Namespace ||
		mutable.Name != populated.Mutable.Name || mutable.Namespace != populated.Mutable.Namespace || mutable.Generation != populated.Mutable.Generation {
		t.Fatalf("post-upgrade execution snapshot did not read prepared state: stable=%+v mutable=%+v", stable, mutable)
	}

	// Keep setup, periodic samples, and the terminal invocation in one child,
	// matching the runner's probe lifetime. This proves invocation, not MCP success.
	t.Run("continual setup and samples use prepared stable state", func(t *testing.T) {
		continual.Setup(t.Context(), t, cfg)
		fallbacks := 0
		for i, phase := range []string{"base", "cutover", "final post-upgrade sample"} {
			recorder := &expectedSampleFailure{T: t}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			continual.Check(ctx, recorder, cfg)
			cancel()
			if len(recorder.errors) != 1 || !strings.Contains(recorder.errors[0], "MCP endpoint probe: MCP initialize through Service DNS failed:") ||
				!strings.Contains(recorder.errors[0], execFailure) || strings.Contains(recorder.errors[0], "backing ") {
				t.Fatalf("%s must fail only at the deliberate exec transport failure: %v", phase, recorder.errors)
			}
			fixture.mu.Lock()
			for _, operation := range []string{"deployments/" + populated.Stable.Name, "Pod LIST", "services/" + populated.Stable.Name, "networkpolicies/" + populated.Stable.Name, "exec GET"} {
				if fixture.counts[operation] != i+1 {
					t.Errorf("%s: %s count=%d, want %d", phase, operation, fixture.counts[operation], i+1)
				}
			}
			if fixture.counts["exec POST"]-fallbacks > 1 || fixture.deletes != 0 {
				t.Errorf("%s: unexpected fallback count or early cleanup: counts=%v deletes=%d", phase, fixture.counts, fixture.deletes)
			}
			fallbacks = fixture.counts["exec POST"]
			fixture.mu.Unlock()
		}
	})

	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	for _, path := range fixture.paths {
		if strings.Contains(path, "mcp.x-k8s.io") {
			t.Errorf("continual sampling requested a CR API: %s", path)
		}
	}
	if fixture.creates != 1 || fixture.readyGets == 0 || fixture.deletes != 1 {
		t.Errorf("expected one probe create, readiness GET, and one cleanup after all samples: creates=%d readyGets=%d deletes=%d requests=%v", fixture.creates, fixture.readyGets, fixture.deletes, fixture.paths)
	}
}

const execFailure = "deliberate probe exec transport failure"

type scenarioTimingHTTPFixture struct {
	t                           *testing.T
	state                       State
	backing                     *phaseAPIHTTPFixture
	mu                          sync.Mutex
	paths                       []string
	counts                      map[string]int
	probePod                    corev1.Pod
	creates, readyGets, deletes int
}

func (f *scenarioTimingHTTPFixture) serveHTTP(w http.ResponseWriter, r *http.Request) {
	namespace := f.state.Stable.Namespace
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	// Exec must not be mistaken for an ordinary probe Pod readiness GET.
	if strings.HasSuffix(r.URL.Path, "/exec") {
		f.serveExec(w, r)
		return
	}
	switch strings.TrimSuffix(r.URL.Path, "/") {
	case "/apis":
		groups := []metav1.APIGroup{}
		for _, group := range []string{"apps", "networking.k8s.io"} {
			gv := metav1.GroupVersionForDiscovery{GroupVersion: group + "/v1", Version: "v1"}
			groups = append(groups, metav1.APIGroup{Name: group, Versions: []metav1.GroupVersionForDiscovery{gv}, PreferredVersion: gv})
		}
		_ = json.NewEncoder(w).Encode(&metav1.APIGroupList{APIVersion: "v1", Kind: "APIGroupList", Groups: groups})
	case "/api":
		_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIVersions","versions":["v1"]}`)
	case "/api/v1", "/apis/apps/v1", "/apis/networking.k8s.io/v1":
		resources := map[string][]metav1.APIResource{
			"/api/v1":                    {{Name: "pods", Kind: "Pod", Namespaced: true, Verbs: []string{"get", "list", "create", "delete"}}, {Name: "services", Kind: "Service", Namespaced: true, Verbs: []string{"get"}}},
			"/apis/apps/v1":              {{Name: "deployments", Kind: "Deployment", Namespaced: true, Verbs: []string{"get"}}},
			"/apis/networking.k8s.io/v1": {{Name: "networkpolicies", Kind: "NetworkPolicy", Namespaced: true, Verbs: []string{"get"}}},
		}
		gv := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/apis/"), "/api/")
		_ = json.NewEncoder(w).Encode(&metav1.APIResourceList{APIVersion: "v1", Kind: "APIResourceList", GroupVersion: gv, APIResources: resources[r.URL.Path]})
	case "/api/v1/pods":
		f.counts["Pod LIST"]++
		if r.Method != http.MethodGet || r.URL.Query().Get("labelSelector") != "app="+f.state.Stable.Name ||
			r.URL.Query().Get("fieldSelector") != "metadata.namespace="+namespace || f.deletes != 0 {
			f.t.Errorf("unexpected backing Pod LIST or probe lifetime: %s %s deletes=%d", r.Method, r.URL, f.deletes)
		}
		list := &corev1.PodList{APIVersion: "v1", Kind: "PodList"}
		for name, identity := range f.state.Stable.Pods {
			pod := corev1.Pod{Name: name, Namespace: namespace, UID: types.UID(identity.UID), Labels: map[string]string{"app": f.state.Stable.Name}}
			for container, restarts := range identity.Restarts {
				pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{Name: container, RestartCount: restarts})
			}
			list.Items = append(list.Items, pod)
		}
		_ = json.NewEncoder(w).Encode(list)
	case "/api/v1/namespaces/" + namespace + "/pods":
		if r.Method != http.MethodPost {
			f.t.Errorf("unexpected probe create method: %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		f.creates++
		if err := json.NewDecoder(r.Body).Decode(&f.probePod); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if f.probePod.Labels[probePodLabel] != "true" {
			f.t.Errorf("created probe pod lacks network-policy label: %v", f.probePod.Labels)
		}
		f.probePod.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}
		f.probePod.UID, f.probePod.ResourceVersion = "probe-uid", "1"
		f.probePod.Status = corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "probe", Ready: true}}}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(&f.probePod)
	case "/apis/apps/v1/namespaces/" + namespace + "/deployments/" + f.state.Stable.Name,
		"/api/v1/namespaces/" + namespace + "/services/" + f.state.Stable.Name,
		"/apis/networking.k8s.io/v1/namespaces/" + namespace + "/networkpolicies/" + f.state.Stable.Name:
		_, resource, _ := strings.Cut(r.URL.Path, "/namespaces/"+namespace+"/")
		f.counts[resource]++
		if r.Method != http.MethodGet || f.deletes != 0 {
			f.t.Errorf("unexpected backing read or probe lifetime: %s %s deletes=%d", r.Method, r.URL, f.deletes)
		}
		_ = json.NewEncoder(w).Encode(f.backing.objects[resource])
	default:
		if f.probePod.Name != "" && r.URL.Path == "/api/v1/namespaces/"+namespace+"/pods/"+f.probePod.Name {
			switch r.Method {
			case http.MethodDelete:
				f.deletes++
				_ = json.NewEncoder(w).Encode(&metav1.Status{Status: metav1.StatusSuccess, Code: http.StatusOK})
			case http.MethodGet:
				f.readyGets++
				_ = json.NewEncoder(w).Encode(&f.probePod)
			default:
				f.t.Errorf("unexpected probe Pod method: %s", r.Method)
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
			return
		}
		http.NotFound(w, r)
	}
}

// Called under the fixture lock, before ordinary probe Pod GET handling.
func (f *scenarioTimingHTTPFixture) serveExec(w http.ResponseWriter, r *http.Request) {
	namespace := f.state.Stable.Namespace
	wantPath := "/api/v1/namespaces/" + namespace + "/pods/" + f.probePod.Name + "/exec"
	query := r.URL.Query()
	wantCommand := []string{"python", "-c", pythonMCPProbe, "http://" + f.state.Stable.Name + "." + namespace + ".svc:8080/mcp"}
	if f.probePod.Name == "" || f.deletes != 0 || r.URL.Path != wantPath || query.Get("container") != "probe" ||
		strings.Join(query["command"], "\x00") != strings.Join(wantCommand, "\x00") ||
		query.Get("stdout") != "true" || query.Get("stderr") != "true" {
		f.t.Errorf("unexpected exec target, command, or probe lifetime: %s deletes=%d", r.URL, f.deletes)
	}
	switch r.Method {
	case http.MethodGet: // One initial WebSocket request per logical probe.
		f.counts["exec GET"]++
	case http.MethodPost: // Optional SPDY fallback, not another logical probe.
		f.counts["exec POST"]++
	default:
		f.t.Errorf("unexpected exec method: %s", r.Method)
	}
	http.Error(w, execFailure, http.StatusBadRequest)
}

type expectedSampleFailure struct {
	*testing.T
	errors []string
}

func (t *expectedSampleFailure) Errorf(format string, args ...any) {
	t.errors = append(t.errors, fmt.Sprintf(format, args...))
}
