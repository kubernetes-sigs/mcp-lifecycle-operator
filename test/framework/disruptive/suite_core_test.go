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
	"strings"
	"sync"
	"testing"
	"time"

	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

func TestValidateRun(t *testing.T) {
	cfg := envconf.New()
	defaults := map[string]string{
		"test.parallel": "8",
		"test.timeout":  "10m",
		"test.count":    "1",
		"test.failfast": "false",
		"test.run":      "",
		"test.skip":     "",
		"test.short":    "false",
	}
	for _, tc := range []struct {
		name    string
		cfg     *envconf.Config
		flags   map[string]string
		checks  int
		wantErr string
	}{
		{name: "valid", cfg: cfg, flags: defaults, checks: 2},
		{name: "nil config", flags: defaults, wantErr: "requires an environment configuration"},
		{name: "parallel", cfg: cfg, flags: map[string]string{"test.parallel": "2"}, checks: 2, wantErr: "needs at least 3 Go parallel slots"},
		{name: "missing parallel flag", cfg: cfg, flags: map[string]string{"test.timeout": "10m", "test.count": "1"}, wantErr: "-test.parallel is unavailable"},
		{name: "invalid parallel flag", cfg: cfg, flags: map[string]string{"test.parallel": "many"}, wantErr: "invalid -test.parallel value"},
		{name: "missing timeout flag", cfg: cfg, flags: map[string]string{"test.parallel": "8", "test.count": "1"}, wantErr: "-test.timeout is unavailable"},
		{name: "invalid timeout flag", cfg: cfg, flags: map[string]string{"test.parallel": "8", "test.timeout": "later", "test.count": "1"}, wantErr: "invalid -test.timeout value"},
		{name: "nonpositive timeout", cfg: cfg, flags: map[string]string{"test.parallel": "8", "test.timeout": "0s"}, wantErr: "requires a positive -test.timeout"},
		{name: "missing count flag", cfg: cfg, flags: map[string]string{"test.parallel": "8", "test.timeout": "10m"}, wantErr: "-test.count is unavailable"},
		{name: "invalid count flag", cfg: cfg, flags: map[string]string{"test.parallel": "8", "test.timeout": "10m", "test.count": "once"}, wantErr: "invalid -test.count value"},
		{name: "count", cfg: cfg, flags: map[string]string{"test.parallel": "8", "test.timeout": "10m", "test.count": "2"}, wantErr: "requires -test.count=1"},
		{name: "failfast", cfg: cfg, flags: map[string]string{"test.parallel": "8", "test.timeout": "10m", "test.count": "1", "test.failfast": "true"}, wantErr: "does not support -test.failfast"},
		{name: "partial run", cfg: cfg, flags: map[string]string{"test.parallel": "8", "test.timeout": "10m", "test.count": "1", "test.run": "TestSuite/subtest"}, wantErr: "partial subtest selection"},
		{name: "skip", cfg: cfg, flags: map[string]string{"test.parallel": "8", "test.timeout": "10m", "test.count": "1", "test.skip": "skip"}, wantErr: "does not support -test.skip"},
		{name: "short", cfg: cfg, flags: map[string]string{"test.parallel": "8", "test.timeout": "10m", "test.count": "1", "test.short": "true"}, wantErr: "does not support -test.short"},
		{name: "feature filter", cfg: envconf.New().WithFeatureRegex("wanted"), flags: defaults, wantErr: "requires unfiltered features and assessments"},
		{name: "skip feature filter", cfg: envconf.New().WithSkipFeatureRegex("unwanted"), flags: defaults, wantErr: "requires unfiltered features and assessments"},
		{name: "assessment filter", cfg: envconf.New().WithAssessmentRegex("wanted"), flags: defaults, wantErr: "requires unfiltered features and assessments"},
		{name: "skip assessment filter", cfg: envconf.New().WithSkipAssessmentRegex("unwanted"), flags: defaults, wantErr: "requires unfiltered features and assessments"},
		{name: "labels", cfg: envconf.New().WithLabels(map[string][]string{"tier": {"critical"}}), flags: defaults, wantErr: "requires unfiltered features and assessments"},
		{name: "skip labels", cfg: envconf.New().WithSkipLabels(map[string][]string{"tier": {"optional"}}), flags: defaults, wantErr: "requires unfiltered features and assessments"},
		{name: "dry run", cfg: envconf.New().WithDryRunMode(), flags: defaults, wantErr: "does not support framework dry-run or fail-fast mode"},
		{name: "framework failfast", cfg: envconf.New().WithFailFast(), flags: defaults, wantErr: "does not support framework dry-run or fail-fast mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withPrivateFlags(t, tc.flags)
			err := validateRun(tc.cfg, tc.checks)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validateRun() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateRun() error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestFlagParsers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags map[string]string
		parse func(string) (string, error)
		want  string
	}{
		{name: "integer missing", parse: func(name string) (string, error) { _, err := integerFlag(name); return "", err }, want: "is unavailable"},
		{name: "integer invalid", flags: map[string]string{"test.value": "nope"}, parse: func(name string) (string, error) { _, err := integerFlag(name); return "", err }, want: "invalid -test.value"},
		{name: "duration missing", parse: func(name string) (string, error) { _, err := durationFlag(name); return "", err }, want: "is unavailable"},
		{name: "duration invalid", flags: map[string]string{"test.value": "soon"}, parse: func(name string) (string, error) { _, err := durationFlag(name); return "", err }, want: "invalid -test.value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withPrivateFlags(t, tc.flags)
			_, err := tc.parse("test.value")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("parse error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func withPrivateFlags(t *testing.T, values map[string]string) {
	t.Helper()
	old := flag.CommandLine
	fs := flag.NewFlagSet("private-test-flags", flag.ContinueOnError)
	for name, value := range values {
		fs.String(name, value, "test flag")
	}
	flag.CommandLine = fs
	t.Cleanup(func() { flag.CommandLine = old })
}

func TestBuildOperations(t *testing.T) {
	var gotNamespace string
	good := func(ns string) features.Feature {
		gotNamespace = ns
		return features.New("operation").Assess("run", func(ctx context.Context, _ *testing.T, _ *envconf.Config) context.Context {
			return ctx
		}).Feature()
	}
	for _, tc := range []struct {
		name       string
		operations []Operation
		wantErr    string
	}{
		{name: "empty", operations: nil},
		{name: "nil factory", operations: []Operation{nil}, wantErr: "Base/01 operation is nil"},
		{name: "nil feature", operations: []Operation{func(string) features.Feature { return nil }}, wantErr: "Base/01 operation must build a non-empty feature"},
		{name: "empty feature", operations: []Operation{func(string) features.Feature { return features.New("empty").Feature() }}, wantErr: "Base/01 operation must build a non-empty feature"},
		{name: "valid", operations: []Operation{good, good}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := buildOperations("Base", tc.operations, "owned-ns")
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("buildOperations() error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || len(got) != len(tc.operations) {
				t.Fatalf("buildOperations() = %d operations, %v; want %d", len(got), err, len(tc.operations))
			}
			if len(tc.operations) != 0 && gotNamespace != "owned-ns" {
				t.Errorf("factory namespace = %q, want owned-ns", gotNamespace)
			}
			for i, op := range got {
				if op.name != fmt.Sprintf("Base/%02d", i+1) || len(op.feature.Steps()) == 0 {
					t.Errorf("operation %d = %#v; want ordered name and feature steps", i, op)
				}
			}
		})
	}
}

func TestNewRunBudget(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		name      string
		remaining time.Duration
		wantErr   bool
	}{
		{name: "normal", remaining: 10 * time.Minute},
		{name: "short", remaining: 45 * time.Second},
		{name: "minimum accepted", remaining: minimumRunBudget},
		{name: "insufficient", remaining: minimumRunBudget - time.Nanosecond, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deadline := now.Add(tc.remaining)
			budget, err := newRunBudget(now, deadline)
			if tc.wantErr {
				if err == nil {
					t.Fatal("newRunBudget() accepted an insufficient deadline")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			usableDeadline := deadline.Add(-time.Second)
			usable := usableDeadline.Sub(now)
			wantFinal, wantCleanup := min(sampleTimeout, usable/3), min(cleanupReserve, usable/6)
			if budget.final != wantFinal || budget.cleanup != wantCleanup {
				t.Fatalf("final/cleanup = %s/%s, want derived %s/%s", budget.final, budget.cleanup, wantFinal, wantCleanup)
			}
			if budget.cleanupDeadline != usableDeadline || budget.finalDeadline != usableDeadline.Add(-wantCleanup) || budget.workDeadline != budget.finalDeadline.Add(-wantFinal) {
				t.Fatalf("deadlines out of order or missing watchdog margin: %+v", budget)
			}
			if budget.final <= 0 || budget.cleanup <= 0 || !budget.workDeadline.After(now) {
				t.Fatalf("invalid run budget: %+v", budget)
			}
		})
	}
}

type recordingReporter struct {
	errors  []string
	logs    []string
	helpers int
}

func (r *recordingReporter) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}
func (r *recordingReporter) Logf(format string, args ...any) {
	r.logs = append(r.logs, fmt.Sprintf(format, args...))
}
func (r *recordingReporter) Helper() { r.helpers++ }

type describedFeature struct{ features.Feature }

func (describedFeature) Description() string { return "feature description" }

type describedStep struct{ features.Step }

func (describedStep) Description() string { return "step description" }

type bareStep struct{}

func (bareStep) Name() string          { return "bare" }
func (bareStep) Level() features.Level { return features.LevelAssess }
func (bareStep) Func() features.Func {
	return func(ctx context.Context, _ *testing.T, _ *envconf.Config) context.Context { return ctx }
}

type featureWithSteps struct {
	features.Feature
	steps []features.Step
}

func (f featureWithSteps) Steps() []features.Step { return f.steps }

func TestObservedDescriptions(t *testing.T) {
	base := features.New("descriptions").Assess("step", func(ctx context.Context, _ *testing.T, _ *envconf.Config) context.Context { return ctx }).Feature()
	plainStep := base.Steps()[0]
	base = featureWithSteps{Feature: base, steps: []features.Step{describedStep{Step: plainStep}}}
	observed := observedFeature{Feature: describedFeature{Feature: base}}
	if got := observed.Description(); got != "feature description" {
		t.Errorf("feature description = %q", got)
	}
	if got := observed.Steps()[0].(observedStep).Description(); got != "step description" {
		t.Errorf("step description = %q", got)
	}

	plain := observedFeature{Feature: featureWithSteps{Feature: base, steps: []features.Step{bareStep{}}}}
	if got := plain.Description(); got != "" {
		t.Errorf("undescribed feature description = %q", got)
	}
	if got := plain.Steps()[0].(observedStep).Description(); got != "" {
		t.Errorf("undescribed step description = %q", got)
	}
}

type delayedAfterFuncContext struct {
	context.Context
	parent     context.Context
	cancelFunc context.CancelFunc
	release    chan struct{}
	releaseOne sync.Once
	callbacks  sync.WaitGroup
}

func newDelayedAfterFuncContext(parent context.Context) *delayedAfterFuncContext {
	ctx, cancel := context.WithCancel(parent)
	return &delayedAfterFuncContext{
		Context:    ctx,
		parent:     parent,
		cancelFunc: cancel,
		release:    make(chan struct{}),
	}
}

// Value hides the embedded cancel context's private key so AfterFunc uses this
// wrapper, while retaining the parent's values.
func (c *delayedAfterFuncContext) Value(key any) any {
	return context.WithoutCancel(c.parent).Value(key)
}

// AfterFunc delays source callbacks until releaseAndWait. Register callbacks
// before releaseAndWait; releaseAndWait must follow cancellation.
func (c *delayedAfterFuncContext) AfterFunc(fn func()) func() bool {
	c.callbacks.Add(1)
	stop := context.AfterFunc(c.Context, func() {
		defer c.callbacks.Done()
		<-c.release
		fn()
	})
	return func() bool {
		if stop() {
			c.callbacks.Done()
			return true
		}
		return false
	}
}

func (c *delayedAfterFuncContext) cancel() { c.cancelFunc() }

func (c *delayedAfterFuncContext) releaseAndWait() {
	c.releaseOne.Do(func() { close(c.release) })
	c.callbacks.Wait()
}

func TestDelayedAfterFuncContextContract(t *testing.T) {
	deadline := time.Now().Add(time.Minute)
	parent, cancelParent := context.WithDeadline(context.WithValue(context.Background(), testContextKey("parent"), "preserved"), deadline)
	defer cancelParent()
	ctx := newDelayedAfterFuncContext(parent)
	t.Cleanup(func() {
		ctx.cancel()
		ctx.releaseAndWait()
	})
	gotDeadline, ok := ctx.Deadline()
	if !ok || !gotDeadline.Equal(deadline) || ctx.Value(testContextKey("parent")) != "preserved" {
		t.Fatalf("delayed context did not preserve parent deadline/value: %v, %v", gotDeadline, ctx.Value(testContextKey("parent")))
	}
	called := make(chan struct{}, 2)
	stopQueued := ctx.AfterFunc(func() { called <- struct{}{} })
	if !stopQueued() || stopQueued() {
		t.Fatal("AfterFunc stop did not report its one-time removal status")
	}
	ctx.AfterFunc(func() { called <- struct{}{} })
	ctx.cancel()
	select {
	case <-ctx.Done():
	default:
		t.Fatal("Done was not closed synchronously on cancellation")
	}
	firstErr, secondErr := ctx.Err(), ctx.Err()
	if firstErr != context.Canceled || secondErr != firstErr {
		t.Fatalf("Err after cancellation = %v then %v, want stable context.Canceled", firstErr, secondErr)
	}
	select {
	case <-called:
		t.Fatal("callback ran before release")
	default:
	}
	ctx.releaseAndWait()
	select {
	case <-called:
	default:
		t.Fatal("released callback was not run")
	}
	select {
	case <-called:
		t.Fatal("stopped callback was run")
	default:
	}

	parent, cancelParent = context.WithCancel(context.Background())
	parentCanceled := newDelayedAfterFuncContext(parent)
	cancelParent()
	select {
	case <-parentCanceled.Done():
	case <-time.After(time.Second):
		t.Fatal("delayed context did not follow parent cancellation")
	}
	if parentCanceled.Err() != context.Canceled {
		t.Fatalf("parent cancellation Err() = %v, want context.Canceled", parentCanceled.Err())
	}
	parentCanceled.releaseAndWait()

	timedOut, cancelTimeout := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelTimeout()
	expired := newDelayedAfterFuncContext(timedOut)
	if expired.Err() != context.DeadlineExceeded {
		t.Fatalf("expired context Err() = %v, want %v", expired.Err(), context.DeadlineExceeded)
	}
	expired.releaseAndWait()
}

func TestContextErrIncludesDetachedSourceCancellation(t *testing.T) {
	source, cancel := context.WithCancel(context.Background())
	cancel()
	if err := contextErr(source, context.Background()); err != context.Canceled {
		t.Fatalf("contextErr() = %v, want %v", err, context.Canceled)
	}
}

func TestSampleSkipsCanceledRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	if sample(t, ctx, ContinualCheck{Check: func(context.Context, T, *envconf.Config) { called = true }}, envconf.New()) {
		t.Fatal("sample accepted a canceled request")
	}
	if called {
		t.Fatal("Check ran with a canceled request")
	}
}

func TestSampleReporterAndCheckPanic(t *testing.T) {
	recorder := &recordingReporter{}
	reporter := &sampleT{t: recorder}
	reporter.Errorf("sample failed: %d", 7)
	reporter.Logf("sample %d", 1)
	reporter.Helper()
	if !reporter.failed || strings.Join(recorder.errors, ",") != "sample failed: 7" || strings.Join(recorder.logs, ",") != "sample 1" || recorder.helpers != 1 {
		t.Fatalf("reporter state/output = %+v, failed=%t", recorder, reporter.failed)
	}

	recorder = &recordingReporter{}
	callCheck(context.Background(), &sampleT{t: recorder}, ContinualCheck{
		Name:  "panic",
		Check: func(context.Context, T, *envconf.Config) { panic("check broke") },
	}, envconf.New())
	if len(recorder.errors) != 1 || !strings.Contains(recorder.errors[0], `panic in continual check "panic": check broke`) {
		t.Fatalf("panic was not reported through the sample reporter: %v", recorder.errors)
	}
}

func TestValidateChecksRequiredFields(t *testing.T) {
	valid := ContinualCheck{Name: "check", Setup: func(ctx context.Context, _ *testing.T, _ *envconf.Config) context.Context { return ctx }, Check: func(context.Context, T, *envconf.Config) {}, Interval: time.Second}
	for _, tc := range []struct {
		name  string
		check ContinualCheck
	}{
		{name: "blank name", check: ContinualCheck{Setup: valid.Setup, Check: valid.Check, Interval: time.Second}},
		{name: "missing setup", check: ContinualCheck{Name: "check", Check: valid.Check, Interval: time.Second}},
		{name: "missing check", check: ContinualCheck{Name: "check", Setup: valid.Setup, Interval: time.Second}},
		{name: "zero interval", check: ContinualCheck{Name: "check", Setup: valid.Setup, Check: valid.Check}},
		{name: "negative interval", check: ContinualCheck{Name: "check", Setup: valid.Setup, Check: valid.Check, Interval: -time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateChecks([]ContinualCheck{tc.check}); err == nil {
				t.Fatal("validateChecks() accepted an invalid check")
			}
		})
	}
}
