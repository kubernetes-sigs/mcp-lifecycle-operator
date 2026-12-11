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
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

func TestObserveOperatorImage(t *testing.T) {
	for _, tc := range []struct {
		name            string
		mutate          func(*appsv1.Deployment, []*appsv1.ReplicaSet, []*corev1.Pod)
		duplicate       bool
		extraOldUnready bool
		selectorDecoy   bool
		nilReplicas     bool
		runtimeImage    string
		want            string
	}{
		{name: "settled replicas agree", want: "example.com/operator:v2"},
		{name: "normalized runtime image", runtimeImage: "docker.io/library/operator:v2", want: "example.com/operator:v2"},
		{name: "resolved runtime image", runtimeImage: "docker.io/library/operator@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", want: "example.com/operator:v2"},
		{name: "digest runtime image with different tag", runtimeImage: "example.com/operator:v1@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", want: "example.com/operator:v2"},
		{name: "runtime image missing", mutate: func(_ *appsv1.Deployment, _ []*appsv1.ReplicaSet, pods []*corev1.Pod) {
			pods[0].Status.ContainerStatuses[0].Image = ""
		}},
		{name: "manager not running", mutate: func(_ *appsv1.Deployment, _ []*appsv1.ReplicaSet, pods []*corev1.Pod) {
			pods[0].Status.ContainerStatuses[0].State.Running = nil
		}},
		{name: "mixed pod spec images", mutate: func(_ *appsv1.Deployment, _ []*appsv1.ReplicaSet, pods []*corev1.Pod) {
			pods[1].Spec.Containers[0].Image = "example.com/operator:v1"
		}},
		{name: "stale generation", mutate: func(dep *appsv1.Deployment, _ []*appsv1.ReplicaSet, _ []*corev1.Pod) {
			dep.Status.ObservedGeneration--
		}},
		{name: "extra old unready replica", extraOldUnready: true},
		{name: "wrong deployment owner", mutate: func(_ *appsv1.Deployment, replicasets []*appsv1.ReplicaSet, _ []*corev1.Pod) {
			replicasets[0].OwnerReferences[0].UID = "other-deployment"
		}},
		{name: "selector excludes decoy", selectorDecoy: true, want: "example.com/operator:v2"},
		{name: "nil replicas defaults to one", nilReplicas: true, want: "example.com/operator:v2"},
		{name: "ambiguous deployments", duplicate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dep, replicasets, pods := operatorImageFixture()
			if tc.mutate != nil {
				tc.mutate(dep, replicasets, pods)
			}
			if tc.runtimeImage != "" {
				for _, pod := range pods {
					pod.Status.ContainerStatuses[0].Image = tc.runtimeImage
				}
			}
			if tc.nilReplicas {
				dep.Spec.Replicas = nil
				dep.Status.Replicas, dep.Status.UpdatedReplicas, dep.Status.ReadyReplicas, dep.Status.AvailableReplicas = 1, 1, 1, 1
				pods = pods[:1]
			}
			if tc.extraOldUnready {
				dep.Status.Replicas = 3
				oldRS := replicasets[0].DeepCopy()
				oldRS.Name, oldRS.UID = "operator-old-rs", "old-replicaset-uid"
				oldRS.OwnerReferences[0].UID = dep.UID
				replicasets = append(replicasets, oldRS)
				oldPod := operatorImagePod("operator-old", map[string]string{"control-plane": "controller-manager", "app.kubernetes.io/name": "mcp-lifecycle-operator", "role": "operator"}, "pod-old", oldRS.UID, true)
				oldPod.Spec.Containers[0].Image = "example.com/operator:v1"
				oldPod.Status.ContainerStatuses[0].Image = "example.com/operator:v1"
				oldPod.Status.Phase = corev1.PodPending
				oldPod.Status.Conditions[0].Status = corev1.ConditionFalse
				pods = append(pods, oldPod)
			}
			if tc.selectorDecoy {
				decoy := operatorImagePod("decoy", map[string]string{"control-plane": "controller-manager", "app.kubernetes.io/name": "mcp-lifecycle-operator", "role": "other"}, "pod-decoy", replicasets[0].UID, true)
				decoy.Spec.Containers[0].Image = "example.com/operator:v1"
				decoy.Status.ContainerStatuses[0].Image = "example.com/operator:v1"
				pods = append(pods, decoy)
			}
			clientObjects := []runtime.Object{dep}
			for _, rs := range replicasets {
				clientObjects = append(clientObjects, rs)
			}
			for _, pod := range pods {
				clientObjects = append(clientObjects, pod)
			}
			if tc.duplicate {
				duplicate := dep.DeepCopy()
				duplicate.Name = "duplicate"
				duplicate.UID = "deployment-2"
				clientObjects = append(clientObjects, duplicate)
			}

			got, err := observeOperatorImage(context.Background(), fake.NewSimpleClientset(clientObjects...), "operator-system")
			if tc.want != "" {
				if err != nil || got != tc.want {
					t.Fatalf("observeOperatorImage() = %q, %v; want %q, nil", got, err, tc.want)
				}
			} else if err == nil {
				t.Fatalf("observeOperatorImage() = %q, want error", got)
			}
		})
	}
}

func TestObserveOperatorImagePublicDiscoveryAndConcurrency(t *testing.T) {
	server := newOperatorImageHTTPFixture(t, "")
	client, err := klient.New(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	cfg := envconf.New().WithClient(client).WithNamespace("config-ns")
	resources := cfg.Client().Resources("caller-ns")
	t.Setenv("MCPLO_NAMESPACE", "operator-system")
	const want = "example.com/operator:v2"

	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for range 4 {
		wg.Go(func() {
			if got, err := ObserveOperatorImage(context.Background(), cfg); err != nil || got != want {
				errCh <- fmt.Errorf("got %q, %v; want %q, nil", got, err, want)
			}
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent ObserveOperatorImage(): %v", err)
	}

	var pods corev1.PodList
	if err := resources.List(context.Background(), &pods); err != nil {
		t.Fatalf("list through original namespace-scoped Resources: %v", err)
	}
	if got := server.callerNamespaceRequests.Load(); got != 1 {
		t.Fatalf("original Resources namespace requests = %d, want 1", got)
	}
}

func TestOperatorImageHTTPFixtureShutdown(t *testing.T) {
	result := make(chan error, 1)
	started := false
	t.Run("blocked request", func(t *testing.T) {
		server := newOperatorImageHTTPFixture(t, "deployments")
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+"/apis/apps/v1/namespaces/operator-system/deployments", nil)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
			if err == nil {
				status := resp.StatusCode
				if err = resp.Body.Close(); err == nil && status != http.StatusServiceUnavailable {
					err = fmt.Errorf("status = %d; want %d", status, http.StatusServiceUnavailable)
				}
			}
			result <- err
		}()
		select {
		case <-server.blocked:
			started = true
		case <-time.After(time.Second):
			t.Error("request did not reach blocked handler")
		}
	})
	if !started {
		t.Fatal("fixture request was not started")
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("request after fixture cleanup: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("fixture cleanup did not release blocked request")
	}
}

func TestObserveOperatorImageContextCancellation(t *testing.T) {
	server := newOperatorImageHTTPFixture(t, "deployments")
	client, err := klient.New(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := ObserveOperatorImage(ctx, envconf.New().WithClient(client))
		result <- err
	}()
	select {
	case <-server.blocked:
		cancel()
	case <-time.After(5 * time.Second):
		t.Fatal("observation did not reach blocked Deployment request")
	}
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("ObserveOperatorImage() succeeded after cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ObserveOperatorImage() did not return after cancellation")
	}
}

func operatorImageFixture() (*appsv1.Deployment, []*appsv1.ReplicaSet, []*corev1.Pod) {
	labels := map[string]string{"control-plane": "controller-manager", "app.kubernetes.io/name": "mcp-lifecycle-operator"}
	controller := true
	dep := &appsv1.Deployment{
		Name: "operator", Namespace: "operator-system", UID: "deployment-uid", Generation: 2, Labels: cloneLabels(labels),
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(2)),
			Selector: &metav1.LabelSelector{MatchLabels: cloneLabels(labels), MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "role", Operator: metav1.LabelSelectorOpIn, Values: []string{"operator"}}}},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"control-plane": "controller-manager", "app.kubernetes.io/name": "mcp-lifecycle-operator", "role": "operator"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: operatorManagerContainer, Image: "example.com/operator:v2"}}}},
		},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2},
	}
	rs := &appsv1.ReplicaSet{Name: "operator-rs", Namespace: dep.Namespace, UID: "replicaset-uid", OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: dep.Name, UID: dep.UID, Controller: &controller}}}
	pods := []*corev1.Pod{
		operatorImagePod("operator-1", map[string]string{"control-plane": "controller-manager", "app.kubernetes.io/name": "mcp-lifecycle-operator", "role": "operator"}, "pod-uid-1", rs.UID, controller),
		operatorImagePod("operator-2", map[string]string{"control-plane": "controller-manager", "app.kubernetes.io/name": "mcp-lifecycle-operator", "role": "operator"}, "pod-uid-2", rs.UID, controller),
	}
	return dep, []*appsv1.ReplicaSet{rs}, pods
}

func operatorImagePod(name string, podLabels map[string]string, uid string, rsUID types.UID, controller bool) *corev1.Pod {
	return &corev1.Pod{
		Name: name, Namespace: "operator-system", UID: types.UID(uid), Labels: cloneLabels(podLabels), OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "operator-rs", UID: rsUID, Controller: &controller}},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: operatorManagerContainer, Image: "example.com/operator:v2"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: operatorManagerContainer, Ready: true, Image: "example.com/operator:v2", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}},
	}
}

type operatorImageHTTPFixture struct {
	URL                     string
	blocked                 chan struct{}
	shutdown                chan struct{}
	callerNamespaceRequests atomic.Int32
}

func newOperatorImageHTTPFixture(t *testing.T, block string) *operatorImageHTTPFixture {
	t.Helper()
	for _, key := range []string{"MCPLO_NAMESPACE", "MCPLO_SA_NAME", "MCPLO_METRICS_SERVICE"} {
		t.Setenv(key, "")
	}
	serverFixture := &operatorImageHTTPFixture{blocked: make(chan struct{}, 1), shutdown: make(chan struct{})}
	dep, replicasets, pods := operatorImageFixture()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/namespaces/caller-ns/pods") {
			serverFixture.callerNamespaceRequests.Add(1)
			writeAPIObject(w, &corev1.PodList{APIVersion: "v1", Kind: "PodList"})
			return
		}
		if block != "" && strings.HasSuffix(r.URL.Path, "/"+block) {
			serverFixture.blocked <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-serverFixture.shutdown:
				http.Error(w, "fixture shutting down", http.StatusServiceUnavailable)
			}
			return
		}
		switch r.URL.Path {
		case "/api":
			writeAPIObject(w, &metav1.APIVersions{APIVersion: "v1", Kind: "APIVersions", Versions: []string{"v1"}})
		case "/api/v1":
			writeAPIObject(w, &metav1.APIResourceList{APIVersion: "v1", Kind: "APIResourceList", GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "pods", Namespaced: true, Kind: "Pod", Verbs: metav1.Verbs{"get", "list"}}, {Name: "services", Namespaced: true, Kind: "Service", Verbs: metav1.Verbs{"get", "list"}}}})
		case "/apis":
			groupVersion := metav1.GroupVersionForDiscovery{GroupVersion: "apps/v1", Version: "v1"}
			writeAPIObject(w, &metav1.APIGroupList{APIVersion: "v1", Kind: "APIGroupList", Groups: []metav1.APIGroup{{Name: "apps", Versions: []metav1.GroupVersionForDiscovery{groupVersion}, PreferredVersion: groupVersion}}})
		case "/apis/apps/v1":
			writeAPIObject(w, &metav1.APIResourceList{APIVersion: "v1", Kind: "APIResourceList", GroupVersion: "apps/v1", APIResources: []metav1.APIResource{{Name: "deployments", Namespaced: true, Kind: "Deployment", Verbs: metav1.Verbs{"get", "list"}}, {Name: "replicasets", Namespaced: true, Kind: "ReplicaSet", Verbs: metav1.Verbs{"get", "list"}}}})
		case "/api/v1/pods", "/api/v1/namespaces/operator-system/pods":
			items := make([]corev1.Pod, len(pods))
			for i := range pods {
				items[i] = *pods[i].DeepCopy()
			}
			writeAPIObject(w, &corev1.PodList{APIVersion: "v1", Kind: "PodList", Items: items})
		case "/api/v1/namespaces/operator-system/services":
			writeAPIObject(w, &corev1.ServiceList{APIVersion: "v1", Kind: "ServiceList"})
		case "/apis/apps/v1/namespaces/operator-system/deployments":
			writeAPIObject(w, &appsv1.DeploymentList{APIVersion: "apps/v1", Kind: "DeploymentList", Items: []appsv1.Deployment{*dep.DeepCopy()}})
		case "/apis/apps/v1/namespaces/operator-system/replicasets":
			items := make([]appsv1.ReplicaSet, len(replicasets))
			for i := range replicasets {
				items[i] = *replicasets[i].DeepCopy()
			}
			writeAPIObject(w, &appsv1.ReplicaSetList{APIVersion: "apps/v1", Kind: "ReplicaSetList", Items: items})
		default:
			http.Error(w, "unexpected request: "+r.Method+" "+r.URL.String(), http.StatusNotFound)
		}
	}))
	serverFixture.URL = server.URL
	t.Cleanup(func() {
		close(serverFixture.shutdown)
		server.Close()
	})
	return serverFixture
}

func writeAPIObject(w http.ResponseWriter, obj any) {
	if err := json.NewEncoder(w).Encode(obj); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func cloneLabels(labels map[string]string) map[string]string {
	copy := make(map[string]string, len(labels))
	maps.Copy(copy, labels)
	return copy
}

//go:fix inline
