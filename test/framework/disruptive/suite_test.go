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

package disruptive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

func TestSuiteKeepsNamespaceUntilAllSamplesComplete(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var samples atomic.Int32
	var namespaceCreates atomic.Int32
	var deletedAfterSamples int32
	crClient := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			obj.SetUID(types.UID(fmt.Sprintf("suite-test-%d", namespaceCreates.Add(1))))
			return c.Create(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deletedAfterSamples = samples.Load()
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
	cfg := envconf.New().WithClient(klient.NewFromCRClient(crClient))
	r := cfg.Client().Resources()
	const namespace = "disruptive-suite-test"
	var uid string
	checkNamespace := func(ctx context.Context) error {
		var ns corev1.Namespace
		if err := r.Get(ctx, namespace, "", &ns); err != nil {
			return err
		}
		if ns.DeletionTimestamp != nil || (uid != "" && string(ns.UID) != uid) {
			return fmt.Errorf("namespace changed or was deleted during the sampling window")
		}
		return nil
	}
	t.Cleanup(func() {
		var ns corev1.Namespace
		err := r.Get(context.Background(), namespace, "", &ns)
		if !apierrors.IsNotFound(err) {
			t.Errorf("suite did not delete its namespace: namespace=%+v, error=%v", ns, err)
		}
		if deletedAfterSamples < 3 {
			t.Errorf("namespace deleted after %d samples, want initial, periodic, and final", deletedAfterSamples)
		}
		if namespaceCreates.Load() != 1 {
			t.Errorf("namespace was created %d times, want exactly once", namespaceCreates.Load())
		}
	})
	periodicStarted := make(chan struct{})
	op := func(ctx context.Context, _ *testing.T, got *envconf.Config, ns string) error {
		if got != cfg || ns != namespace {
			return fmt.Errorf("operation received wrong config or namespace")
		}
		return checkNamespace(ctx)
	}
	Suite{
		Namespace: namespace,
		Base: func(ctx context.Context, t *testing.T, cfg *envconf.Config, ns string) error {
			var obj corev1.Namespace
			if err := r.Get(ctx, ns, "", &obj); err != nil {
				return err
			}
			uid = string(obj.UID)
			return op(ctx, t, cfg, ns)
		},
		Pre: []Operation{op},
		Checks: []ContinualCheck{{
			Name:  "namespace survives",
			Setup: op,
			Check: func(ctx context.Context, reporter T, _ *envconf.Config, _ string) error {
				reporter.Helper()
				n := samples.Add(1)
				if n == 2 {
					close(periodicStarted)
					reporter.Logf("periodic sampling started")
				}
				return checkNamespace(ctx)
			},
			Interval: time.Millisecond,
		}},
		Disrupt: func(ctx context.Context, _ *testing.T, _ *envconf.Config, _ string) error {
			select {
			case <-periodicStarted:
				return checkNamespace(ctx)
			case <-time.After(5 * time.Second):
				return fmt.Errorf("periodic sampler did not start")
			}
		},
		Post: []Operation{op},
	}.Run(t, cfg)
	if samples.Load() < 3 {
		t.Errorf("got %d samples, want initial, periodic, and final", samples.Load())
	}
}

func TestSuitePhaseMarksFailingSubtest(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestSuitePhaseFailureHelper$")
	cmd.Env = append(os.Environ(), "DISRUPTIVE_PHASE_FAILURE_HELPER=1")
	output, err := cmd.CombinedOutput()
	text := string(output)
	if err == nil || !strings.Contains(text, "TestSuitePhaseFailureHelper/Base") || !strings.Contains(text, "ContinualSetup/check") {
		t.Fatalf("expected failed Base and continual setup subtests, got err=%v output=%s", err, output)
	}
}

func TestSuitePhaseFailureHelper(t *testing.T) {
	if os.Getenv("DISRUPTIVE_PHASE_FAILURE_HELPER") != "1" {
		return
	}
	err := (Suite{}).phase(t, "Base", func(context.Context, *testing.T, *envconf.Config, string) error {
		return errors.New("phase failed")
	}, nil)(context.Background())
	if err != nil {
		t.Errorf("phase failed: %v", err)
	}
	check := ContinualCheck{Name: "check", Setup: func(context.Context, *testing.T, *envconf.Config, string) error {
		return errors.New("setup failed")
	}}
	if err := (Suite{}).setup(t, context.Background(), check, nil); err != nil {
		t.Errorf("setup failed: %v", err)
	}
}
