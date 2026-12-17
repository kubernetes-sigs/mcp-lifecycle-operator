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
	namespace := populated.Stable.Namespace
	*state = populated // Represents PrepareFeature and BaselineFeature completing.

	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimSuffix(r.URL.Path, "/") {
		case "/apis":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIGroupList","groups":[]}`)
		case "/api":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIVersions","versions":["v1"],"serverAddressByClientCIDRs":[]}`)
		case "/api/v1":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"pods","singularName":"","namespaced":true,"kind":"Pod","verbs":["get","create","delete"]}]}`)
		case "/api/v1/namespaces/" + namespace + "/pods":
			if r.Method != http.MethodPost {
				http.Error(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","code":405}`, http.StatusMethodNotAllowed)
				return
			}
			var pod corev1.Pod
			if err := json.NewDecoder(r.Body).Decode(&pod); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if pod.Labels[probePodLabel] != "true" {
				t.Errorf("created probe pod lacks network-policy label: %v", pod.Labels)
			}
			pod.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}
			pod.UID, pod.ResourceVersion = "probe-uid", "1"
			pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "probe", Ready: true}}}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(&pod)
		default:
			podName, isPodPath := strings.CutPrefix(r.URL.Path, "/api/v1/namespaces/"+namespace+"/pods/")
			if isPodPath {
				if r.Method == http.MethodDelete {
					w.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(w).Encode(&metav1.Status{Status: metav1.StatusSuccess, Code: http.StatusOK})
					return
				}
				w.WriteHeader(http.StatusOK)
				pod := &corev1.Pod{
					Name: podName, Namespace: namespace,
					Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "probe", Ready: true}}},
				}
				_ = json.NewEncoder(w).Encode(pod)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(&metav1.Status{Status: metav1.StatusFailure, Code: http.StatusNotFound, Reason: metav1.StatusReasonNotFound})
		}
	}))
	t.Cleanup(server.Close)
	client, err := klient.New(&rest.Config{
		Host: server.URL, ContentType: "application/json", AcceptContentTypes: "application/json",
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := envconf.New().WithClient(client)

	setupPassed := t.Run("continual setup uses prepared stable state", func(t *testing.T) {
		continual.Setup(context.Background(), t, cfg)
	})
	if !setupPassed {
		t.Fatal("continual setup failed")
	}

	stable, mutable := postUpgradeSnapshot(state)
	if stable.Name != populated.Stable.Name || stable.Namespace != populated.Stable.Namespace ||
		mutable.Name != populated.Mutable.Name || mutable.Namespace != populated.Mutable.Namespace || mutable.Generation != populated.Mutable.Generation {
		t.Fatalf("post-upgrade execution snapshot did not read prepared state: stable=%+v mutable=%+v", stable, mutable)
	}

	// Use the actual continual callback, including its terminal invocation. This
	// server serves no MCPServer API at all: cutover sampling must not need one.
	for _, phase := range []string{"base", "cutover", "final post-upgrade sample"} {
		recorder := &expectedSampleFailure{T: t}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		continual.Check(ctx, recorder, cfg)
		cancel()
		if len(recorder.errors) != 1 || !strings.Contains(recorder.errors[0], "MCP endpoint probe") || strings.Contains(recorder.errors[0], "get MCPServer") {
			t.Fatalf("%s must probe once without a CR read: %v", phase, recorder.errors)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	want := "POST /api/v1/namespaces/" + namespace + "/pods"
	foundCreate, foundReadyGet := false, false
	for _, path := range paths {
		if strings.Contains(path, "mcp.x-k8s.io") {
			t.Errorf("continual sampling requested a CR API: %s", path)
		}
		foundCreate = foundCreate || path == want
		foundReadyGet = foundReadyGet || strings.HasPrefix(path, "GET /api/v1/namespaces/"+namespace+"/pods/")
	}
	if !foundCreate || !foundReadyGet {
		t.Errorf("expected namespaced pod create and readiness GET, requests: %v", paths)
	}
}

type expectedSampleFailure struct {
	*testing.T
	errors []string
}

func (t *expectedSampleFailure) Errorf(format string, args ...any) {
	t.errors = append(t.errors, fmt.Sprintf(format, args...))
}
