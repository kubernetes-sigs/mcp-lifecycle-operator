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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1beta1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1beta1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
)

func TestScenarioReaderAndInstallerListsAreRaceSafe(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimSuffix(r.URL.Path, "/") {
		case "/apis":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"APIGroupList","groups":[]}`))
		case "/api":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"APIVersions","versions":["v1"],"serverAddressByClientCIDRs":[]}`))
		case "/api/v1":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"pods","singularName":"","namespaced":true,"kind":"Pod","verbs":["get","list"]}]}`))
		case "/api/v1/pods", "/api/v1/namespaces/installer/pods":
			_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"PodList","metadata":{},"items":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	config := &rest.Config{Host: server.URL}
	installer, err := resources.New(config)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := newScenarioReader(config)
	if err != nil {
		t.Fatal(err)
	}
	if installer.GetScheme() != reader.GetScheme() {
		t.Fatal("scheme-backed reader must use the registered Kubernetes scheme")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errs := make(chan error, 3)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range 20 {
			if err := reader.List(ctx, &corev1.PodList{}, resources.WithFieldSelector("metadata.namespace=suite")); err != nil {
				errs <- err
				return
			}
			if _, err := newScenarioReader(config); err != nil {
				errs <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			var pods corev1.PodList
			if err := installer.WithNamespace("installer").List(ctx, &pods); err != nil {
				errs <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		codec := scheme.Codecs.LegacyCodec(mcpv1beta1.SchemeGroupVersion)
		for range 40 {
			obj := &mcpv1beta1.MCPServer{}
			obj.Name, obj.Namespace = "server", "suite"
			encoded, err := runtime.Encode(codec, obj)
			if err != nil {
				errs <- err
				return
			}
			decoded, _, err := scheme.Codecs.UniversalDeserializer().Decode(encoded, nil, nil)
			if err != nil {
				errs <- err
				return
			}
			if _, ok := decoded.(*mcpv1beta1.MCPServer); !ok {
				errs <- fmt.Errorf("decoded %T, want *MCPServer", decoded)
				return
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	mu.Lock()
	defer mu.Unlock()
	var namespaced, clusterScoped bool
	for _, path := range paths {
		namespaced = namespaced || path == "/api/v1/namespaces/installer/pods"
		clusterScoped = clusterScoped || path == "/api/v1/pods"
	}
	if !namespaced || !clusterScoped {
		t.Fatalf("expected independent namespaced installer and cluster-scope sample Lists, paths=%v", paths)
	}
	for _, gvk := range []schema.GroupVersionKind{
		mcpv1.SchemeGroupVersion.WithKind("MCPServer"),
		mcpv1beta1.SchemeGroupVersion.WithKind("MCPServer"),
	} {
		if !scheme.Scheme.Recognizes(gvk) {
			t.Errorf("scheme does not recognize %s", gvk)
		}
	}
}

func TestClassifyModeUsesResolvedProfileLabels(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile string
		labels  map[string][]string
		want    string
		wantErr bool
	}{
		{name: "canonical", profile: ModeUpgrade, labels: map[string][]string{ModeLabel: {ModeUpgrade}}, want: ModeUpgrade},
		{name: "custom alias", profile: "vendor-ci", labels: map[string][]string{ModeLabel: {ModePostUpgrade}}, want: ModePostUpgrade},
		{name: "no mode", profile: "unit", labels: nil},
		{name: "reserved missing label", profile: ModePreUpgrade, wantErr: true},
		{name: "reserved wrong label", profile: ModePostUpgrade, labels: map[string][]string{ModeLabel: {ModeUpgrade}}, wantErr: true},
		{name: "conflicting mode labels", profile: "alias", labels: map[string][]string{ModeLabel: {ModeUpgrade, ModePostUpgrade}}, wantErr: true},
		{name: "invalid mode label", profile: "alias", labels: map[string][]string{ModeLabel: {"skip"}}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := classifyMode(tc.profile, tc.labels)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("classifyMode() = %q, %v; want %q, error=%v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestPostCleanupRunsAfterSetupFailureAndDeletesStateOnlyAfterNamespaceGone(t *testing.T) {
	t.Setenv("UPGRADE_TEST_STATE_NAMESPACE", "state-ns")
	t.Setenv("UPGRADE_TEST_STATE_NAME", "state")
	state := validTestState("run-cleanup")
	state.Namespace, state.NamespaceUID = "owned", "namespace-uid"
	state.Stable.Namespace, state.Mutable.Namespace = state.Namespace, state.Namespace
	metadata := metav1.ObjectMeta{
		Name: state.Namespace, UID: "namespace-uid",
		Labels:      map[string]string{runIDLabel: runLabel(state.RunID)},
		Annotations: map[string]string{runIDAnnotation: state.RunID},
	}
	namespace := &corev1.Namespace{ObjectMeta: metadata}

	t.Run("prewarm failure cleanup", func(t *testing.T) {
		client := fake.NewSimpleClientset(namespace.DeepCopy())
		if err := SaveState(context.Background(), client, state); err != nil {
			t.Fatal(err)
		}
		if err := postUpgradeCleanup(client, state); err != nil {
			t.Fatal(err)
		}
		if _, err := client.CoreV1().Namespaces().Get(context.Background(), state.Namespace, metav1.GetOptions{}); !errors.IsNotFound(err) {
			t.Fatalf("namespace remained after cleanup: %v", err)
		}
		var namespaceDelete, stateDelete int
		for index, action := range client.Actions() {
			if action.GetVerb() == "delete" && action.GetResource().Resource == "namespaces" {
				namespaceDelete = index + 1
			}
			if action.GetVerb() == "delete" && action.GetResource().Resource == "configmaps" {
				stateDelete = index + 1
			}
		}
		if namespaceDelete == 0 || stateDelete <= namespaceDelete {
			t.Fatalf("expected namespace deletion before state deletion, got actions=%v", client.Actions())
		}
		if _, err := client.CoreV1().ConfigMaps("state-ns").Get(context.Background(), "state", metav1.GetOptions{}); !errors.IsNotFound(err) {
			t.Fatalf("state was not removed after namespace cleanup: %v", err)
		}
	})

	t.Run("namespace cleanup failure retains state", func(t *testing.T) {
		client := fake.NewSimpleClientset(namespace.DeepCopy())
		if err := SaveState(context.Background(), client, state); err != nil {
			t.Fatal(err)
		}
		client.PrependReactor("delete", "namespaces", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, fmt.Errorf("injected delete failure")
		})
		if err := postUpgradeCleanup(client, state); err == nil {
			t.Fatal("failed namespace cleanup was ignored")
		}
		if _, err := client.CoreV1().ConfigMaps("state-ns").Get(context.Background(), "state", metav1.GetOptions{}); err != nil {
			t.Fatalf("state was deleted despite failed namespace cleanup: %v", err)
		}
	})
}

func TestScenarioNamesAreRandomAndDistinct(t *testing.T) {
	baseline := randomScenarioName("mcp-upgrade-baseline-probe")
	continual := randomScenarioName("mcp-upgrade-continual-probe")
	if len(baseline) != 48 || len(continual) != 48 || baseline == continual {
		t.Fatalf("probe names are not unique full-length names: %q %q", baseline, continual)
	}
}
