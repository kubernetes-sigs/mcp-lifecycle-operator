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
	stdErrors "errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1beta1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1beta1"
	framework "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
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

func TestRunModeFeatureDispatchesMergedProfileLabels(t *testing.T) {
	client := crfake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
	labels := map[string][]string{ModeLabel: {ModePostUpgrade}, "suite": {"smoke"}}
	cfg := envconf.New().WithClient(klient.NewFromCRClient(client)).WithLabels(labels)
	var ran bool
	runModeFeature(t, cfg, ModePostUpgrade, func(ctx context.Context, _ *testing.T, _ *envconf.Config) context.Context {
		ran = true
		return ctx
	})
	if !ran {
		t.Fatal("outer upgrade wrapper skipped the accepted merged profile")
	}
	if len(cfg.Labels()) != 2 || cfg.Labels()[ModeLabel][0] != ModePostUpgrade || cfg.Labels()["suite"][0] != "smoke" {
		t.Fatalf("outer dispatch mutated caller labels: %v", cfg.Labels())
	}
}

func TestPrewarmAfterPinUsesPinnedClient(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ambient := crfake.NewClientBuilder().WithScheme(scheme).Build()
	var namespaceCreated bool
	dedicated := crfake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Namespace); ok {
				namespaceCreated = true
			}
			if _, ok := obj.(*appsv1.DaemonSet); ok {
				return fmt.Errorf("injected prewarm failure")
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	cfg := envconf.New().WithClient(klient.NewFromCRClient(ambient))
	prewarmErr, pinErr := prewarmAfterPin(t.Context(), cfg, "dedicated", func(_ context.Context, cfg *envconf.Config, _ string) error {
		cfg.WithClient(klient.NewFromCRClient(dedicated))
		return nil
	}, framework.PrewarmImages)
	if pinErr != nil || prewarmErr == nil {
		t.Fatalf("prewarmAfterPin() errors = prewarm %v, pin %v; want only prewarm error", prewarmErr, pinErr)
	}
	if !namespaceCreated {
		t.Fatal("prewarm did not create resources through the pinned dedicated client")
	}
	if err := ambient.Get(t.Context(), client.ObjectKey{Name: "e2e-prewarm"}, &corev1.Namespace{}); err == nil {
		t.Fatal("prewarm mutated the ambient client")
	}
}

func TestHookFeatureContextDeadlineCancelsCooperativeWait(t *testing.T) {
	client := crfake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
	cfg := envconf.New().WithClient(klient.NewFromCRClient(client))
	testDeadline := time.Now().Add(180 * time.Millisecond)
	ctx, cancel := hookWorkContext(t.Context(), testDeadline, true)
	defer cancel()
	apiWaitCanceled := false
	feature := features.New("bounded hook").Assess("observe deadline and wait", func(ctx context.Context, t *testing.T, _ *envconf.Config) context.Context {
		workDeadline, ok := ctx.Deadline()
		if !ok || !workDeadline.Before(testDeadline) {
			t.Errorf("feature deadline = %v, present=%v, test deadline=%v", workDeadline, ok, testDeadline)
		}
		select {
		case <-ctx.Done():
			apiWaitCanceled = stdErrors.Is(ctx.Err(), context.DeadlineExceeded)
		case <-time.After(time.Second):
			t.Error("cooperative API wait did not observe work cancellation")
		}
		return ctx
	}).Feature()
	runFeatureWithContext(t, cfg, feature, ctx)
	if !apiWaitCanceled {
		t.Fatal("cooperative API wait did not report deadline cancellation")
	}
}

func TestHookWorkContextAllowsNoDeadline(t *testing.T) {
	ctx, cancel := hookWorkContext(t.Context(), time.Time{}, false)
	defer cancel()
	if _, ok := ctx.Deadline(); ok {
		t.Fatal("profile-only hook unexpectedly has a work deadline")
	}
}

func TestHookCleanupDeadlinesLeaveDeletionTime(t *testing.T) {
	now := time.Now()
	testDeadline := now.Add(100 * time.Second)
	diagnostic := boundedHookDeadline(now, testDeadline, true, 2*time.Minute, true)
	cleanup := boundedHookDeadline(now, testDeadline, true, 2*time.Minute, false)
	if !diagnostic.Before(cleanup) || cleanup.After(testDeadline.Add(-time.Second)) {
		t.Fatalf("diagnostic deadline %v does not leave cleanup time before test deadline %v", diagnostic, cleanup)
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
		{name: "combined profile labels", profile: "smoke", labels: map[string][]string{ModeLabel: {ModePostUpgrade}, "suite": {"smoke"}}, want: ModePostUpgrade},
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

func TestPostCleanupDeletesOnlyTheOwnedNamespace(t *testing.T) {
	state := validTestState("run-cleanup")
	state.NamespaceUID = "namespace-uid"
	metadata := metav1.ObjectMeta{
		Name: state.Namespace, UID: "namespace-uid",
		Labels:      map[string]string{runIDLabel: runLabel(state.RunID)},
		Annotations: map[string]string{runIDAnnotation: state.RunID, createOwnershipAnnotation: "create-token"},
	}
	namespace := &corev1.Namespace{ObjectMeta: metadata}

	t.Run("prewarm failure cleanup", func(t *testing.T) {
		client := fake.NewSimpleClientset(namespace.DeepCopy())
		if err := SaveState(context.Background(), client, state); err != nil {
			t.Fatal(err)
		}
		if err := postUpgradeCleanup(t, client, state); err != nil {
			t.Fatal(err)
		}
		if _, err := client.CoreV1().Namespaces().Get(context.Background(), state.Namespace, metav1.GetOptions{}); !errors.IsNotFound(err) {
			t.Fatalf("namespace remained after cleanup: %v", err)
		}
		var namespaceDelete, configMapDeletes int
		for index, action := range client.Actions() {
			if action.GetVerb() == "delete" && action.GetResource().Resource == "namespaces" {
				namespaceDelete = index + 1
			}
			if action.GetVerb() == "delete" && action.GetResource().Resource == "configmaps" {
				configMapDeletes++
			}
		}
		if namespaceDelete == 0 || configMapDeletes != 0 {
			t.Fatalf("expected namespace-only cleanup, got actions=%v", client.Actions())
		}
		// The fake client does not model Kubernetes namespace garbage collection.
		if _, err := client.CoreV1().ConfigMaps(state.Namespace).Get(context.Background(), defaultStateName, metav1.GetOptions{}); err != nil {
			t.Fatalf("cleanup explicitly removed co-located state: %v", err)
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
		if err := postUpgradeCleanup(t, client, state); err == nil {
			t.Fatal("failed namespace cleanup was ignored")
		}
		if _, err := client.CoreV1().ConfigMaps(state.Namespace).Get(context.Background(), defaultStateName, metav1.GetOptions{}); err != nil {
			t.Fatalf("state was deleted despite failed namespace cleanup: %v", err)
		}
	})
}

func TestSplitHookProfilesNeedNoTimeoutFlag(t *testing.T) {
	for _, mode := range []string{ModePreUpgrade, ModePostUpgrade} {
		if err := validateLiveTimeout(mode, false, true, "0s"); err != nil {
			t.Errorf("profile-only %s invocation rejected: %v", mode, err)
		}
	}
	if err := validateLiveTimeout(ModeUpgrade, false, true, "0s"); err == nil {
		t.Fatal("complete upgrade accepted without a positive timeout")
	}
}

func TestScenarioNamesAreRandomAndDistinct(t *testing.T) {
	baseline := randomScenarioName("mcp-upgrade-baseline-probe")
	continual := randomScenarioName("mcp-upgrade-continual-probe")
	if len(baseline) != 48 || len(continual) != 48 || baseline == continual {
		t.Fatalf("probe names are not unique full-length names: %q %q", baseline, continual)
	}
}
