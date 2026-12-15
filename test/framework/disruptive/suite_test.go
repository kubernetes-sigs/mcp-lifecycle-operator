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
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/env"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

type testContextKey string

// TestMain provides enough real Go test parallelism for Suite lifecycle tests on
// low-GOMAXPROCS workers, without overriding an explicitly requested capacity.
func TestMain(m *testing.M) {
	flag.Parse()
	parallelExplicit := false
	flag.Visit(func(f *flag.Flag) {
		parallelExplicit = parallelExplicit || f.Name == "test.parallel"
	})
	if !parallelExplicit {
		if parallel, err := integerFlag("test.parallel"); err == nil && parallel < 3 {
			_ = flag.Set("test.parallel", "3")
		}
	}
	os.Exit(m.Run())
}

//nolint:gocyclo // This covers the full native subtest lifecycle and caller boundary.
func TestSuiteRunsFeaturesAndCleansNamespaceAfterContinualChildren(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var creates, deletes, samples atomic.Int32
	var deleteFinished atomic.Bool
	var deletedAfter int32
	var createdUID, deleteUID types.UID
	crClient := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if ns, ok := obj.(*corev1.Namespace); ok {
				createdUID = types.UID(fmt.Sprintf("suite-%d", creates.Add(1)))
				ns.UID = createdUID
			}
			return c.Create(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deletedAfter = samples.Load()
			deletes.Add(1)
			var deleteOptions client.DeleteOptions
			for _, opt := range opts {
				opt.ApplyToDelete(&deleteOptions)
			}
			if deleteOptions.Preconditions != nil && deleteOptions.Preconditions.UID != nil {
				deleteUID = *deleteOptions.Preconditions.UID
			}
			err := c.Delete(ctx, obj, opts...)
			if err == nil {
				deleteFinished.Store(true)
			}
			return err
		},
	}).Build()
	var replacementDeletes atomic.Int32
	replacementClient := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			replacementDeletes.Add(1)
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
	cfg := envconf.New().WithClient(klient.NewFromCRClient(crClient))
	testenv, err := env.NewWithContext(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var order []string
	add := func(value string) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, value)
	}
	periodicStarted := make(chan struct{})
	releasePeriodic := make(chan struct{})
	postSample := make(chan struct{}, 1)
	inPost := atomic.Bool{}
	inSample := atomic.Bool{}
	var namespace string
	operation := func(name string, fn func(*testing.T)) Operation {
		return func(ns string) features.Feature {
			if namespace == "" {
				namespace = ns
			} else if namespace != ns {
				t.Errorf("operations received namespaces %q and %q", namespace, ns)
			}
			return features.New(name).Assess("run", func(ctx context.Context, step *testing.T, _ *envconf.Config) context.Context {
				if fn != nil {
					fn(step)
				}
				return ctx
			}).Feature()
		}
	}
	t.Cleanup(func() {
		if creates.Load() != 1 || deletes.Load() != 1 || createdUID == "" || deleteUID != createdUID {
			t.Errorf("namespace ownership create/delete = %d/%d, UIDs %q/%q; want one create and UID-preconditioned cleanup", creates.Load(), deletes.Load(), createdUID, deleteUID)
		}
		if replacementDeletes.Load() != 0 {
			t.Errorf("namespace cleanup used the replacement client %d times, want the original client", replacementDeletes.Load())
		}
		if deletedAfter < 3 {
			t.Errorf("namespace deleted after %d samples, want initial, periodic, and final", deletedAfter)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(order) < 5 || strings.Join(order[:2], ",") != "base,pre" || order[len(order)-2] != "post" || order[len(order)-1] != "suite-returned" {
			t.Errorf("unexpected feature order or premature Suite.Run return: %v", order)
		}
	})

	suite := Suite{
		Installations: Installations{
			Base: []Operation{operation("base", func(*testing.T) { add("base") })},
			Disrupt: []Operation{operation("disrupt", func(step *testing.T) {
				add("disrupt")
				select {
				case <-periodicStarted:
				case <-time.After(5 * time.Second):
					step.Error("periodic sample did not run")
				}
			})},
		},
		Tests: Tests{
			PreDisrupt: []Operation{func(string) features.Feature {
				return features.New("pre").Assess("run", func(ctx context.Context, _ *testing.T, _ *envconf.Config) context.Context {
					add("pre")
					return context.WithValue(ctx, testContextKey("pre"), "available")
				}).Feature()
			}},
			PostDisrupt: []Operation{operation("post", func(step *testing.T) {
				add("post")
				inPost.Store(true)
				close(releasePeriodic)
				select {
				case <-postSample:
				case <-time.After(5 * time.Second):
					step.Error("continual sampling stopped before post-check")
				}
				if inSample.Load() {
					step.Error("post-check overlapped an unfinished sample")
				}
			})},
			Continual: []ContinualCheck{{
				Name: "stable availability",
				Setup: func(ctx context.Context, child *testing.T, setupCfg *envconf.Config) context.Context {
					if ctx.Value(testContextKey("pre")) != "available" {
						child.Error("continual setup lost the pre-operation context")
					}
					setupCfg.WithClient(klient.NewFromCRClient(replacementClient))
					return context.WithValue(context.WithoutCancel(ctx), testContextKey("setup"), "available")
				},
				Check: func(ctx context.Context, reporter T, _ *envconf.Config) {
					if ctx.Value(testContextKey("pre")) != "available" || ctx.Value(testContextKey("setup")) != "available" {
						reporter.Errorf("continual sample lost setup context values")
					}
					if _, ok := ctx.Deadline(); !ok {
						reporter.Errorf("continual sample lost the Suite work deadline")
					}
					n := samples.Add(1)
					if n == 2 {
						inSample.Store(true)
						close(periodicStarted)
						select {
						case <-releasePeriodic:
						case <-ctx.Done():
							reporter.Errorf("normal completion canceled an in-flight sample: %v", ctx.Err())
						case <-time.After(5 * time.Second):
							reporter.Errorf("in-flight sample was not released")
						}
						inSample.Store(false)
					}
					if inPost.Load() && n >= 3 {
						select {
						case postSample <- struct{}{}:
						default:
						}
					}
					reporter.Logf("sample %d", n)
				},
				Interval: time.Millisecond,
			}},
		},
	}
	outerFeature := features.New("outer").Assess("suite", func(ctx context.Context, assess *testing.T, _ *envconf.Config) context.Context {
		featureCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		featureEnv, err := env.NewWithContext(featureCtx, cfg)
		if err != nil {
			assess.Fatal(err)
		}
		suite.Run(assess, featureEnv)
		if inSample.Load() || !deleteFinished.Load() {
			assess.Error("Suite.Run returned before samples finished or namespace cleanup completed")
		}
		add("suite-returned")
		return ctx
	}).Feature()
	testenv.Test(t, outerFeature)
}

func TestValidateChecksLeavesSubtestUniquificationToGo(t *testing.T) {
	check := func(name string) ContinualCheck {
		return ContinualCheck{Name: name, Setup: func(ctx context.Context, _ *testing.T, _ *envconf.Config) context.Context {
			return ctx
		}, Check: func(context.Context, T, *envconf.Config) {}, Interval: time.Second}
	}
	for _, name := range []string{"same name", "same_name", "same", "same"} {
		if err := validateChecks([]ContinualCheck{check(name)}); err != nil {
			t.Errorf("rejected printable continual subtest name %q: %v", name, err)
		}
	}
	for _, name := range []string{"bad/name", "bad\nname", "bad\x01name"} {
		if err := validateChecks([]ContinualCheck{check(name)}); err == nil {
			t.Errorf("accepted invalid continual subtest name %q", name)
		}
	}
}

func TestSuiteFaultsAndCancellationSubprocesses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mode      string
		args      []string
		want      []string
		omit      []string
		wantOrder []string
		countText string
		wantCount int
	}{
		{name: "failed required base gates later phases", mode: "fault", want: []string{"Base/01", "base-feature"}, omit: []string{"pre-ran", "disrupt-ran"}},
		{name: "skipped required feature gates later phases", mode: "skip", want: []string{`required feature "base-feature" was skipped`}, omit: []string{"pre-ran", "disrupt-ran"}},
		{name: "skipped mandatory step gates later phases", mode: "step-skip", want: []string{`required feature "base-feature" was skipped`}, omit: []string{"pre-ran", "disrupt-ran"}},
		{name: "skipped continual setup gates disruption", mode: "setup-skip", want: []string{`required continual check setup "setup" was skipped`}, omit: []string{"disrupt-ran"}},
		{name: "failed continual setup gates its check", mode: "setup-error", want: []string{"setup failed"}, omit: []string{"setup-check-ran", "disrupt-ran"}, wantOrder: []string{"queued-final-marker", "NAMESPACE_DELETE_MARKER"}},
		{name: "failed later initial sample releases earlier child", mode: "initial-error", want: []string{"initial sample failed"}, omit: []string{"disrupt-ran"}, wantOrder: []string{"queued-final-marker", "NAMESPACE_DELETE_MARKER"}},
		{name: "canceled startup releases queued child", mode: "setup-cancel", want: []string{"context canceled before initial sample"}, omit: []string{"disrupt-ran"}, wantOrder: []string{"queued-final-marker", "NAMESPACE_DELETE_MARKER"}},
		{name: "cancellation during initial sample gates disruption", mode: "setup-cancel-initial", want: []string{"context canceled during initial sample"}, omit: []string{"disrupt-ran"}, wantOrder: []string{"queued-final-marker", "NAMESPACE_DELETE_MARKER"}},
		{name: "canceled source with detached setup skips initial check", mode: "setup-cancel-parent", want: []string{"context canceled before initial sample"}, omit: []string{"detached-check-ran", "disrupt-ran"}, wantOrder: []string{"queued-final-marker", "NAMESPACE_DELETE_MARKER"}},
		{name: "setup panic releases queued child", mode: "setup-panic", want: []string{"panic in continual setup"}, omit: []string{"disrupt-ran"}, wantOrder: []string{"queued-final-marker", "NAMESPACE_DELETE_MARKER"}},
		{name: "assessment panic joins in-flight sample", mode: "flow-panic", want: []string{"panic in feature step"}, wantOrder: []string{"periodic-finished-marker", "queued-final-marker", "NAMESPACE_DELETE_MARKER"}},
		{name: "failed disruption still runs both post features", mode: "post-after-failure", want: []string{"disrupt failed", "post-one-ran", "post-two-ran"}},
		{name: "periodic failure does not suppress flow", mode: "periodic-error", want: []string{"periodic failed", "disrupt-ran", "post-one-ran", "post-two-ran"}},
		{name: "setup cancellation ends sampling while flow remains active", mode: "setup-cancel-active", want: []string{"continual sampling context canceled", "flow-active-after-setup-cancel", "fresh final sample", "NAMESPACE_DELETE_MARKER"}, omit: []string{"setup-cancel-final-timeout"}, countText: "continual sampling context canceled", wantCount: 1},
		{name: "detached source cancellation at terminal boundary", mode: "source-cancel-terminal", want: []string{"continual sampling context canceled", "terminal-fresh-final-sample", "TERMINAL_FINAL_SAMPLES=1 NAMESPACE_DELETES=1", "NAMESPACE_DELETE_MARKER"}, omit: []string{"terminal-cancellation-false-green"}, countText: "continual sampling context canceled", wantCount: 1},
		{name: "Go fail-fast rejected before namespace creation", mode: "parallel", args: []string{"-test.failfast=true"}, want: []string{"does not support -test.failfast"}, omit: []string{"NAMESPACE_CREATE_MARKER"}},
		{name: "parallel budget checked before namespace creation", mode: "parallel", args: []string{"-test.parallel=1"}, want: []string{"needs at least 2 Go parallel slots"}, omit: []string{"NAMESPACE_CREATE_MARKER"}},
		{name: "short test deadline fails gracefully", mode: "deadline", args: []string{"-test.timeout=45s"}, want: []string{"periodic request canceled", "final request exhausted its budget", "cleanup-budget-exhausted-marker"}, wantOrder: []string{"final-budget-exhausted-marker", "cleanup-budget-exhausted-marker", "NAMESPACE_DELETE_MARKER"}, omit: []string{"panic: test timed out", "periodic request exceeded work deadline"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"-test.run=^TestSuiteScenarioHelper$", "-test.timeout=90s", "-test.parallel=3", "-test.v"}
			if coverDir := flag.Lookup("test.gocoverdir"); coverDir != nil && coverDir.Value.String() != "" {
				args = append(args, "-test.gocoverdir="+coverDir.Value.String())
			}
			args = append(args, tc.args...)
			cmd := exec.Command(os.Args[0], args...)
			cmd.Env = append(os.Environ(), "DISRUPTIVE_SUITE_HELPER="+tc.mode)
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("helper unexpectedly passed: %s", out)
			}
			for _, value := range tc.want {
				if !strings.Contains(string(out), value) {
					t.Errorf("helper output missing %q: %s", value, out)
				}
			}
			for _, value := range tc.omit {
				if strings.Contains(string(out), value) {
					t.Errorf("helper output unexpectedly contains %q: %s", value, out)
				}
			}
			if tc.countText != "" && strings.Count(string(out), tc.countText) != tc.wantCount {
				t.Errorf("helper output contains %d occurrences of %q, want %d: %s", strings.Count(string(out), tc.countText), tc.countText, tc.wantCount, out)
			}
			previous := -1
			for _, value := range tc.wantOrder {
				position := strings.Index(string(out), value)
				if position < 0 || position <= previous {
					t.Errorf("helper output does not show %q in expected order: %s", value, out)
				}
				previous = position
			}
		})
	}
}

//nolint:gocyclo // Subprocess scenarios share setup to exercise real Go test behavior.
func TestSuiteScenarioHelper(t *testing.T) {
	mode := os.Getenv("DISRUPTIVE_SUITE_HELPER")
	if mode == "" {
		return
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var namespaceDeletes atomic.Int32
	crClient := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Namespace); ok {
				if _, err := fmt.Fprintln(os.Stdout, "NAMESPACE_CREATE_MARKER"); err != nil {
					t.Fatal(err)
				}
				obj.SetUID("suite-helper")
			}
			return c.Create(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			namespaceDeletes.Add(1)
			if mode == "deadline" {
				<-ctx.Done()
				if _, err := fmt.Fprintln(os.Stdout, "cleanup-budget-exhausted-marker"); err != nil {
					t.Errorf("write cleanup budget marker: %v", err)
				}
			}
			if _, err := fmt.Fprintln(os.Stdout, "NAMESPACE_DELETE_MARKER"); err != nil {
				t.Errorf("write cleanup marker: %v", err)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
	cfg := envconf.New().WithClient(klient.NewFromCRClient(crClient))
	testenv, err := env.NewWithContext(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	feature := func(name string, fn func(context.Context, *testing.T)) Operation {
		return func(string) features.Feature {
			return features.New(name).Assess("run", func(ctx context.Context, step *testing.T, _ *envconf.Config) context.Context {
				if fn != nil {
					fn(ctx, step)
				}
				return ctx
			}).Feature()
		}
	}
	mark := func(value string) {
		if _, err := fmt.Fprintln(os.Stdout, value); err != nil {
			t.Errorf("write marker %q: %v", value, err)
		}
	}
	check := func(name string, setup func(context.Context, *testing.T) context.Context, fn func(context.Context, T, int32)) ContinualCheck {
		var calls atomic.Int32
		return ContinualCheck{Name: name, Setup: func(ctx context.Context, child *testing.T, _ *envconf.Config) context.Context {
			if setup != nil {
				return setup(ctx, child)
			}
			return ctx
		}, Check: func(ctx context.Context, reporter T, _ *envconf.Config) {
			fn(ctx, reporter, calls.Add(1))
		}, Interval: time.Millisecond}
	}

	switch mode {
	case "fault", "skip", "step-skip":
		baseStep := func(_ context.Context, step *testing.T) { step.Error("base-feature failed") }
		if mode == "skip" || mode == "step-skip" {
			baseStep = func(_ context.Context, step *testing.T) { step.Skip("required feature skipped") }
		}
		Suite{
			Installations: Installations{
				Base:    []Operation{feature("base-feature", baseStep)},
				Disrupt: []Operation{feature("disrupt", func(_ context.Context, step *testing.T) { step.Log("disrupt-ran") })},
			},
			Tests: Tests{PreDisrupt: []Operation{feature("pre", func(_ context.Context, step *testing.T) { step.Log("pre-ran") })}},
		}.Run(t, testenv)
	case "setup-skip":
		Suite{
			Installations: Installations{Disrupt: []Operation{feature("disrupt", func(_ context.Context, step *testing.T) { step.Log("disrupt-ran") })}},
			Tests: Tests{Continual: []ContinualCheck{{
				Name: "setup",
				Setup: func(_ context.Context, step *testing.T, _ *envconf.Config) context.Context {
					step.Skip("continual setup skipped")
					return context.Background()
				},
				Check: func(context.Context, T, *envconf.Config) {}, Interval: time.Second,
			}}},
		}.Run(t, testenv)
	case "setup-error", "initial-error", "setup-cancel", "setup-cancel-initial", "setup-cancel-parent", "setup-panic":
		first := check("queued", nil, func(_ context.Context, _ T, calls int32) {
			if calls > 1 {
				mark("queued-final-marker")
			}
		})
		var cancel context.CancelFunc
		second := check("later", func(ctx context.Context, child *testing.T) context.Context {
			switch mode {
			case "setup-error":
				child.Error("setup failed")
			case "setup-cancel":
				cancel()
			case "setup-cancel-initial":
				var setupCtx context.Context
				setupCtx, cancel = context.WithCancel(ctx)
				return setupCtx
			case "setup-cancel-parent":
				cancel()
				return context.Background()
			case "setup-panic":
				panic("setup panic")
			}
			return ctx
		}, func(ctx context.Context, reporter T, calls int32) {
			if mode == "setup-error" {
				mark("setup-check-ran")
			}
			if mode == "initial-error" && calls == 1 {
				reporter.Errorf("initial sample failed")
			}
			if mode == "setup-cancel-initial" && calls == 1 {
				cancel()
				<-ctx.Done()
			}
			if mode == "setup-cancel-parent" {
				mark("detached-check-ran")
			}
		})
		pre := []Operation(nil)
		if mode == "setup-cancel" || mode == "setup-cancel-parent" {
			pre = []Operation{func(string) features.Feature {
				return features.New("cancel context").Assess("run", func(ctx context.Context, _ *testing.T, _ *envconf.Config) context.Context {
					var child context.Context
					child, cancel = context.WithCancel(ctx)
					return child
				}).Feature()
			}}
		}
		Suite{
			Installations: Installations{Disrupt: []Operation{feature("disrupt", func(_ context.Context, step *testing.T) { step.Log("disrupt-ran") })}},
			Tests:         Tests{PreDisrupt: pre, Continual: []ContinualCheck{first, second}},
		}.Run(t, testenv)
	case "flow-panic":
		periodicStarted, release := make(chan struct{}), make(chan struct{})
		continual := check("in-flight", nil, func(ctx context.Context, _ T, calls int32) {
			if calls == 2 {
				close(periodicStarted)
				<-release
				mark("periodic-finished-marker")
			} else if calls > 2 {
				mark("queued-final-marker")
			}
		})
		Suite{
			Installations: Installations{Disrupt: []Operation{feature("panic", func(_ context.Context, _ *testing.T) {
				<-periodicStarted
				close(release)
				panic("assessment panic")
			})}},
			Tests: Tests{Continual: []ContinualCheck{continual}},
		}.Run(t, testenv)
	case "post-after-failure", "periodic-error":
		var periodicStarted chan struct{}
		var continual []ContinualCheck
		if mode == "periodic-error" {
			periodicStarted = make(chan struct{})
			continual = []ContinualCheck{check("periodic", nil, func(_ context.Context, reporter T, calls int32) {
				if calls == 2 {
					reporter.Errorf("periodic failed")
					close(periodicStarted)
				}
			})}
		}
		disrupt := feature("disrupt", func(_ context.Context, step *testing.T) {
			if mode == "post-after-failure" {
				step.Error("disrupt failed")
				return
			}
			select {
			case <-periodicStarted:
			case <-time.After(5 * time.Second):
				step.Error("periodic sample did not run")
			}
			step.Log("disrupt-ran")
		})
		Suite{
			Installations: Installations{Disrupt: []Operation{disrupt}},
			Tests: Tests{
				PostDisrupt: []Operation{feature("post one", func(_ context.Context, step *testing.T) { step.Log("post-one-ran") }), feature("post two", func(_ context.Context, step *testing.T) { step.Log("post-two-ran") })},
				Continual:   continual,
			},
		}.Run(t, testenv)
	case "deadline":
		workDeadline := make(chan time.Time, 1)
		continual := check("deadline", func(context.Context, *testing.T) context.Context {
			return context.Background()
		}, func(ctx context.Context, reporter T, calls int32) {
			if calls == 2 {
				sampleDeadline, hasDeadline := ctx.Deadline()
				var suiteDeadline time.Time
				select {
				case suiteDeadline = <-workDeadline:
				case <-time.After(5 * time.Second):
					reporter.Errorf("work deadline was not published")
				}
				if !hasDeadline || sampleDeadline.After(suiteDeadline) {
					reporter.Errorf("periodic request exceeded work deadline")
				}
				<-ctx.Done()
				reporter.Errorf("periodic request canceled: %v", ctx.Err())
			} else if calls > 2 {
				<-ctx.Done()
				reporter.Errorf("final request exhausted its budget: %v", ctx.Err())
				mark("final-budget-exhausted-marker")
			}
		})
		Suite{
			Installations: Installations{Disrupt: []Operation{feature("wait for work deadline", func(ctx context.Context, step *testing.T) {
				deadline, _ := ctx.Deadline()
				workDeadline <- deadline
				<-ctx.Done()
				step.Errorf("operation canceled at work deadline: %v", ctx.Err())
			})}},
			Tests: Tests{Continual: []ContinualCheck{continual}},
		}.Run(t, testenv)
	case "setup-cancel-active":
		var cancel context.CancelFunc
		started, finalDone := make(chan struct{}), make(chan struct{})
		continual := check("cancellation", func(ctx context.Context, _ *testing.T) context.Context {
			setupCtx, stop := context.WithCancel(ctx)
			cancel = stop
			return setupCtx
		}, func(ctx context.Context, reporter T, calls int32) {
			if calls == 2 {
				close(started)
				<-ctx.Done()
			} else if calls > 2 {
				reporter.Logf("fresh final sample")
				close(finalDone)
			}
		})
		Suite{
			Installations: Installations{Disrupt: []Operation{feature("cancel sample", func(_ context.Context, _ *testing.T) {
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					return
				}
				cancel()
				select {
				case <-finalDone:
					mark("flow-active-after-setup-cancel")
				case <-time.After(time.Second):
					mark("setup-cancel-final-timeout")
				}
			})}},
			Tests: Tests{Continual: []ContinualCheck{continual}},
		}.Run(t, testenv)
	case "source-cancel-terminal":
		var source *delayedAfterFuncContext
		var finalSamples atomic.Int32
		var calls atomic.Int32
		passed := t.Run("terminal", func(trial *testing.T) {
			Suite{
				Installations: Installations{Disrupt: []Operation{feature("cancel source", func(_ context.Context, _ *testing.T) {
					source.cancel()
				})}},
				Tests: Tests{
					PreDisrupt: []Operation{func(string) features.Feature {
						return features.New("derive source").Assess("run", func(ctx context.Context, _ *testing.T, _ *envconf.Config) context.Context {
							source = newDelayedAfterFuncContext(ctx)
							return source
						}).Feature()
					}},
					Continual: []ContinualCheck{{Name: "detached", Interval: time.Hour,
						Setup: func(context.Context, *testing.T, *envconf.Config) context.Context {
							return context.WithValue(context.Background(), testContextKey("terminal"), "retained")
						},
						Check: func(ctx context.Context, reporter T, _ *envconf.Config) {
							if calls.Add(1) != 2 {
								return
							}
							finalSamples.Add(1)
							if ctx.Err() != nil {
								reporter.Errorf("terminal final sample context canceled: %v", ctx.Err())
							}
							if ctx.Value(testContextKey("terminal")) != "retained" {
								reporter.Errorf("terminal final sample lost setup value")
							}
							if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) <= 0 || time.Until(deadline) > sampleTimeout {
								reporter.Errorf("terminal final sample has no bounded deadline")
							}
							mark("terminal-fresh-final-sample")
							source.releaseAndWait()
						},
					}},
				},
			}.Run(trial, testenv)
		})
		if passed {
			mark("terminal-cancellation-false-green")
		}
		fmt.Printf("TERMINAL_FINAL_SAMPLES=%d NAMESPACE_DELETES=%d\n", finalSamples.Load(), namespaceDeletes.Load())
	case "cancel":
		var cancel context.CancelFunc
		started := make(chan struct{})
		var checks atomic.Int32
		Suite{
			Installations: Installations{Disrupt: []Operation{feature("cancel sample", func(_ context.Context, step *testing.T) {
				select {
				case <-started:
					cancel()
				case <-time.After(5 * time.Second):
					step.Error("periodic sample did not start")
				}
			})}},
			Tests: Tests{Continual: []ContinualCheck{{
				Name: "cancellation",
				Setup: func(ctx context.Context, _ *testing.T, _ *envconf.Config) context.Context {
					setupCtx, stop := context.WithCancel(ctx)
					cancel = stop
					return setupCtx
				},
				Check: func(ctx context.Context, reporter T, _ *envconf.Config) {
					switch checks.Add(1) {
					case 2:
						close(started)
						<-ctx.Done()
						reporter.Errorf("periodic request canceled: %v", ctx.Err())
					case 3:
						reporter.Logf("fresh final sample")
					}
				},
				Interval: time.Millisecond,
			}}},
		}.Run(t, testenv)
	case "parallel":
		Suite{Tests: Tests{Continual: []ContinualCheck{{
			Name:  "budget",
			Setup: func(ctx context.Context, _ *testing.T, _ *envconf.Config) context.Context { return ctx },
			Check: func(context.Context, T, *envconf.Config) {}, Interval: time.Second,
		}}}}.Run(t, testenv)
	default:
		t.Fatalf("unknown helper mode %q", mode)
	}
}
