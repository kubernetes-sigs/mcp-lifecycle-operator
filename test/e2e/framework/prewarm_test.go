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

package framework

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/types"
)

func TestDefaultPrewarmPolicyFromEnvironment(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  PrewarmFailurePolicy
	}{
		{value: "", want: PrewarmFailLate},
		{value: "warn-only", want: PrewarmWarnOnly},
		{value: "fail-late", want: PrewarmFailLate},
		{value: "fail-fast", want: PrewarmFailFast},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv(envPrewarmFailurePolicy, tc.value)
			if got := defaultPrewarmPolicy(); got != tc.want {
				t.Fatalf("defaultPrewarmPolicy() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDefaultPrewarmPolicyRejectsInvalidEnvironmentValue(t *testing.T) {
	const invalid = "ignore-errors"
	t.Setenv(envPrewarmFailurePolicy, invalid)
	defer func() {
		got := recover()
		if got == nil || !strings.Contains(fmt.Sprint(got), envPrewarmFailurePolicy) || !strings.Contains(fmt.Sprint(got), invalid) {
			t.Fatalf("defaultPrewarmPolicy() panic = %v, want error naming %s and %q", got, envPrewarmFailurePolicy, invalid)
		}
	}()
	defaultPrewarmPolicy()
}

func TestSetupPrewarmImagesPolicies(t *testing.T) {
	prewarmErr := errors.New("prewarm image test/image: pull failed")
	for _, tc := range []struct {
		name      string
		policy    PrewarmFailurePolicy
		testCode  int
		wantRan   bool
		wantCode  int
		wantLog   string
		wantSetup bool
	}{
		{name: "warn only", policy: PrewarmWarnOnly, wantRan: true, wantCode: 0, wantLog: "prewarm warning", wantSetup: true},
		{name: "fail late", policy: PrewarmFailLate, wantRan: true, wantCode: 1, wantLog: "prewarm failure after tests", wantSetup: true},
		{name: "late failure preserves test failure", policy: PrewarmFailLate, testCode: 7, wantRan: true, wantCode: 7, wantLog: "prewarm failure after tests", wantSetup: true},
		{name: "fail fast", policy: PrewarmFailFast, wantRan: false, wantCode: 1, wantSetup: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			oldOutput := log.Writer()
			log.SetOutput(&output)
			t.Cleanup(func() { log.SetOutput(oldOutput) })

			env := &prewarmTestEnvironment{testCode: tc.testCode}
			configured := setupPrewarmImages(env, tc.policy, func(context.Context, *envconf.Config, ...string) error {
				return prewarmErr
			}, "test/image")
			cleanupRan := false
			configured = configured.Finish(func(ctx context.Context, _ *envconf.Config) (context.Context, error) {
				cleanupRan = true
				return ctx, nil
			})
			code := configured.Run(nil)
			if env.testsRan != tc.wantRan || code != tc.wantCode || !cleanupRan {
				t.Fatalf("Run() = %d, testsRan=%v, cleanupRan=%v; want %d, %v, true", code, env.testsRan, cleanupRan, tc.wantCode, tc.wantRan)
			}
			wantFinish := 1 // cleanup hook
			if tc.policy == PrewarmFailLate {
				wantFinish++
			}
			if len(env.setup) != 1 || len(env.finish) != wantFinish {
				t.Fatalf("registered setup=%d finish=%d", len(env.setup), len(env.finish))
			}
			if tc.wantSetup && !strings.Contains(output.String(), tc.wantLog) {
				t.Errorf("output %q does not contain %q", output.String(), tc.wantLog)
			}
			if !tc.wantSetup && output.Len() != 0 {
				t.Errorf("fail-fast unexpectedly logged warning: %q", output.String())
			}
		})
	}
}

func TestRunScenarioWithPrewarmWarnOnlyContinues(t *testing.T) {
	var output bytes.Buffer
	oldOutput := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(oldOutput) })

	ran := false
	RunScenarioWithPrewarm(t, PrewarmWarnOnly, errors.New("injected prewarm failure"), func() { ran = true })
	if !ran || !strings.Contains(output.String(), "prewarm warning") {
		t.Fatalf("scenario ran=%v, output=%q; want scenario to continue with a warning", ran, output.String())
	}
}

func TestPrewarmImagesCleansNamespaceAfterPartialFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	base := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*appsv1.DaemonSet); ok {
				return errors.New("injected DaemonSet creation failure")
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	cfg := envconf.New().WithClient(klient.NewFromCRClient(base))

	err := PrewarmImages(context.Background(), cfg, "registry.test/image:tag")
	if err == nil || !strings.Contains(err.Error(), "registry.test/image:tag") {
		t.Fatalf("PrewarmImages() error = %v, want failed image diagnostic", err)
	}
	if err := base.Get(context.Background(), client.ObjectKey{Name: "e2e-prewarm"}, &corev1.Namespace{}); err == nil {
		t.Fatal("prewarm namespace remained after partial failure")
	}
}

func TestPrewarmImagesCleansNamespaceAfterSuccess(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	base := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if ds, ok := obj.(*appsv1.DaemonSet); ok {
				ds.Status.DesiredNumberScheduled = 1
				ds.Status.NumberReady = 1
			}
			return nil
		},
	}).Build()
	cfg := envconf.New().WithClient(klient.NewFromCRClient(base))

	if err := PrewarmImages(context.Background(), cfg, "registry.test/image:tag"); err != nil {
		t.Fatalf("PrewarmImages() = %v", err)
	}
	if err := base.Get(context.Background(), client.ObjectKey{Name: "e2e-prewarm"}, &corev1.Namespace{}); err == nil {
		t.Fatal("prewarm namespace remained after success")
	}
}

func TestPrewarmPodDetails(t *testing.T) {
	got := prewarmPodDetails([]corev1.Pod{{
		Name: "prewarm-pod",
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "pull", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason: "ImagePullBackOff", Message: "unauthorized",
			}},
		}}},
	}})
	for _, want := range []string{"prewarm-pod", "pull", "ImagePullBackOff", "unauthorized"} {
		if !strings.Contains(got, want) {
			t.Errorf("pod diagnostics %q do not contain %q", got, want)
		}
	}
}

type prewarmTestEnvironment struct {
	types.Environment
	setup    []types.EnvFunc
	finish   []types.EnvFunc
	testCode int
	testsRan bool
}

func (e *prewarmTestEnvironment) Setup(funcs ...types.EnvFunc) types.Environment {
	e.setup = append(e.setup, funcs...)
	return e
}

func (e *prewarmTestEnvironment) Finish(funcs ...types.EnvFunc) types.Environment {
	e.finish = append(e.finish, funcs...)
	return e
}

func (e *prewarmTestEnvironment) Run(_ *testing.M) int {
	ctx := context.Background()
	cfg := envconf.New()
	var setupErr error
	for _, fn := range e.setup {
		if ctx, setupErr = fn(ctx, cfg); setupErr != nil {
			break
		}
	}
	if setupErr == nil {
		e.testsRan = true
	}
	for _, fn := range e.finish {
		ctx, _ = fn(ctx, cfg)
	}
	if setupErr != nil {
		return 1
	}
	return e.testCode
}
