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
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/cache"
)

func TestCacheOptions(t *testing.T) {
	t.Parallel()

	opts, err := CacheOptions("codemode")
	if err != nil {
		t.Fatalf("CacheOptions() unexpected error: %v", err)
	}

	var byObject cache.ByObject
	foundPod := false
	for obj, cfg := range opts.ByObject {
		if _, ok := obj.(*corev1.Pod); ok {
			byObject = cfg
			foundPod = true
			break
		}
	}
	if !foundPod {
		t.Fatal("CacheOptions().ByObject missing Pod entry")
	}
	if byObject.Label == nil {
		t.Fatal("Pod ByObject.Label is nil")
	}
	if !byObject.Label.Matches(labels.Set{LabelKeyMCPServer: "demo"}) {
		t.Fatalf("Pod label selector does not match managed pod labels: %v", byObject.Label)
	}
	if byObject.Label.Matches(labels.Set{"app": "other"}) {
		t.Fatalf("Pod label selector unexpectedly matched unmanaged pod labels")
	}
	if byObject.Transform == nil {
		t.Fatal("Pod ByObject.Transform is nil")
	}

	wantContainerStatuses := []corev1.ContainerStatus{{
		Name:  "mcp",
		Ready: true,
	}}
	// Init-container CrashLoopBackOff with prior exit code and restart count
	// mirrors the fields pod diagnostics read for Ready-condition reporting.
	wantInitContainerStatuses := []corev1.ContainerStatus{{
		Name:         "init",
		Ready:        false,
		RestartCount: 3,
		State: corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: WaitingReasonCrashLoopBackOff},
		},
		LastTerminationState: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 1},
		},
	}}

	pod := &corev1.Pod{
		Name: "p",
		Labels: map[string]string{
			LabelKeyMCPServer: "demo",
		},
		Annotations: map[string]string{"k": "v"},
		ManagedFields: []metav1.ManagedFieldsEntry{
			{Manager: "kubectl"},
		},
		Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyAlways},
		Status: corev1.PodStatus{
			Phase:                 corev1.PodRunning,
			ContainerStatuses:     wantContainerStatuses,
			InitContainerStatuses: wantInitContainerStatuses,
		},
	}
	out, err := byObject.Transform(pod)
	if err != nil {
		t.Fatalf("Transform() unexpected error: %v", err)
	}
	transformed, ok := out.(*corev1.Pod)
	if !ok {
		t.Fatalf("Transform() type = %T, want *corev1.Pod", out)
	}
	if transformed.Spec.RestartPolicy != "" {
		t.Fatalf("Spec was not cleared: %+v", transformed.Spec)
	}
	if transformed.Annotations != nil {
		t.Fatalf("Annotations = %v, want nil", transformed.Annotations)
	}
	if transformed.ManagedFields != nil {
		t.Fatalf("ManagedFields = %v, want nil", transformed.ManagedFields)
	}
	if got := transformed.Labels[LabelKeyMCPServer]; got != "demo" {
		t.Fatalf("Labels[%q] = %q, want demo (findMCPServersForPod maps pods via this label)", LabelKeyMCPServer, got)
	}
	if transformed.Status.Phase != "" {
		t.Fatalf("Status.Phase = %q, want empty", transformed.Status.Phase)
	}
	if !reflect.DeepEqual(transformed.Status.ContainerStatuses, wantContainerStatuses) {
		t.Fatalf("ContainerStatuses = %#v, want %#v", transformed.Status.ContainerStatuses, wantContainerStatuses)
	}
	if !reflect.DeepEqual(transformed.Status.InitContainerStatuses, wantInitContainerStatuses) {
		t.Fatalf("InitContainerStatuses = %#v, want %#v", transformed.Status.InitContainerStatuses, wantInitContainerStatuses)
	}
}

func TestStripPodForDiagnostics(t *testing.T) {
	t.Parallel()

	t.Run("non-pod passthrough", func(t *testing.T) {
		t.Parallel()
		in := &corev1.Service{Name: "svc"}
		out, err := stripPodForDiagnostics(in)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out != in {
			t.Fatalf("expected same object pointer for non-pod input")
		}
	})
}

func TestCacheOptionsScopeServiceAccounts(t *testing.T) {
	t.Parallel()

	accounts := func(namespace string) cache.ByObject {
		t.Helper()
		opts, err := CacheOptions(namespace)
		if err != nil {
			t.Fatalf("CacheOptions(%q) unexpected error: %v", namespace, err)
		}
		for obj, cfg := range opts.ByObject {
			if _, ok := obj.(*corev1.ServiceAccount); ok {
				return cfg
			}
		}
		t.Fatalf("CacheOptions(%q).ByObject missing ServiceAccount entry", namespace)
		return cache.ByObject{}
	}

	scoped := accounts("codemode")
	if _, ok := scoped.Namespaces["codemode"]; !ok || len(scoped.Namespaces) != 1 {
		t.Fatalf("ServiceAccount namespaces = %v, want only codemode", scoped.Namespaces)
	}

	unscoped := accounts("")
	if unscoped.Label == nil || !unscoped.Label.Matches(labels.Set{labelComponent: dispatcherComponent}) ||
		unscoped.Label.Matches(labels.Set{"app": "other"}) {
		t.Fatalf("ServiceAccount selector without a namespace = %v, want dispatcher ServiceAccounts only", unscoped.Label)
	}
}
