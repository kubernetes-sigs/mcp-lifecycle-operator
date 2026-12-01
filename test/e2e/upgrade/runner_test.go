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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1beta1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
)

func TestScenarioReaderIsUnaffectedBySharedNamespaceChanges(t *testing.T) {
	requests := make(chan string, 64)
	podRequests := make(chan *http.Request, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case requests <- fmt.Sprintf("%s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery):
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimSuffix(r.URL.Path, "/") {
		case "/apis":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"APIGroupList","groups":[]}`))
		case "/api":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"APIVersions","versions":["v1"],"serverAddressByClientCIDRs":[]}`))
		case "/api/v1":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"pods","singularName":"","namespaced":true,"kind":"Pod","verbs":["get","list"]}]}`))
		case "/api/v1/pods":
			select {
			case podRequests <- r.Clone(r.Context()):
			default:
			}
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"PodList","metadata":{},"items":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	config := &rest.Config{Host: server.URL}
	shared, err := resources.New(config)
	if err != nil {
		t.Fatal(err)
	}
	r, err := newScenarioReader(config, shared)
	if err != nil {
		t.Fatal(err)
	}
	if shared.GetScheme() != r.GetScheme() {
		t.Fatal("scenario reader no longer shares registered API schemes")
	}
	for _, gvk := range []schema.GroupVersionKind{
		mcpv1.SchemeGroupVersion.WithKind("MCPServer"),
		mcpv1beta1.SchemeGroupVersion.WithKind("MCPServer"),
	} {
		if !shared.GetScheme().Recognizes(gvk) {
			t.Errorf("shared config-client scheme does not recognize %s", gvk)
		}
	}

	shared.WithNamespace("mcp-lifecycle-operator-system") // Same mutation used by installer resource calls.
	if err := r.List(t.Context(), &corev1.PodList{},
		resources.WithFieldSelector("metadata.namespace=suite"),
		resources.WithLabelSelector("app=stable")); err != nil {
		t.Fatalf("List failed: %v; requests: %v", err, drainRequests(requests))
	}
	captured := drainRequests(requests)
	t.Logf("requests: %v", captured)
	for _, want := range []string{"GET /apis", "GET /api", "GET /api/v1", "GET /api/v1/pods"} {
		found := false
		for _, got := range captured {
			path, _, _ := strings.Cut(got, "?")
			if strings.TrimSuffix(path, "/") == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("request %q not captured; requests: %v", want, captured)
		}
	}
	var request *http.Request
	select {
	case request = <-podRequests:
	default:
	}
	if request == nil {
		t.Fatal("PodList request was not sent")
	}
	if request.URL.Path != "/api/v1/pods" {
		t.Errorf("PodList path=%q, want cluster-scoped /api/v1/pods", request.URL.Path)
	}
	if got := request.URL.Query().Get("fieldSelector"); got != "metadata.namespace=suite" {
		t.Errorf("fieldSelector=%q, want metadata.namespace=suite", got)
	}
	if got := request.URL.Query().Get("labelSelector"); got != "app=stable" {
		t.Errorf("labelSelector=%q, want app=stable", got)
	}
}

func drainRequests(requests <-chan string) []string {
	var captured []string
	for {
		select {
		case request := <-requests:
			captured = append(captured, request)
		default:
			return captured
		}
	}
}
