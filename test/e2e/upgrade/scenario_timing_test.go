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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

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

	mu.Lock()
	defer mu.Unlock()
	want := "POST /api/v1/namespaces/" + namespace + "/pods"
	foundCreate, foundReadyGet := false, false
	for _, path := range paths {
		foundCreate = foundCreate || path == want
		foundReadyGet = foundReadyGet || strings.HasPrefix(path, "GET /api/v1/namespaces/"+namespace+"/pods/")
	}
	if !foundCreate || !foundReadyGet {
		t.Errorf("expected namespaced pod create and readiness GET, requests: %v", paths)
	}
}
