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

// Package disruptive provides scenario-agnostic orchestration for tests that
// sample system behavior while feature operations run.
package disruptive

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/e2e-framework/pkg/env"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

const sampleTimeout = 30 * time.Second
const cleanupReserve = 15 * time.Second
const minimumRunBudget = 30 * time.Second

// T excludes Fatal methods so a failed availability sample cannot stop the
// continual sampling window.
type T interface {
	Errorf(string, ...any)
	Logf(string, ...any)
	Helper()
}

// Operation builds a feature for the scenario's owned namespace.
type Operation = func(ns string) features.Feature

type ContinualCheck struct {
	Name string
	// Setup uses *testing.T for e2e-framework callback interoperability. Suite
	// owns child scheduling; Setup must not call t.Parallel.
	Setup func(context.Context, *testing.T, *envconf.Config) context.Context
	// Check may run concurrently. Do not mutate the shared cfg client's resource
	// wrapper; create a private reader in Setup when needed.
	Check    func(context.Context, T, *envconf.Config)
	Interval time.Duration
}

type Installations struct {
	Base    []Operation
	Disrupt []Operation
}

type Tests struct {
	PreDisrupt  []Operation
	PostDisrupt []Operation
	Continual   []ContinualCheck
}

type Suite struct {
	Installations Installations
	Tests         Tests
}

type runBudget struct {
	workDeadline    time.Time
	finalDeadline   time.Time
	cleanupDeadline time.Time
	final           time.Duration
	cleanup         time.Duration
}

// Run creates one owned namespace, runs required setup phases in order, then
// starts continual subtests alongside one disruptive-flow subtest. The enclosing
// subtest joins parallel children before Run returns to its caller.
func (s Suite) Run(t *testing.T, testenv env.Environment) {
	t.Helper()
	t.Run("DisruptiveSuite", func(suite *testing.T) {
		s.run(suite, testenv)
	})
}

func (s Suite) run(t *testing.T, testenv env.Environment) {
	t.Helper()
	if testenv == nil {
		t.Fatal("disruptive suite requires an environment")
	}
	cfg := testenv.EnvConf()
	if err := validateRun(cfg, len(s.Tests.Continual)); err != nil {
		t.Fatal(err)
	}
	if err := validateChecks(s.Tests.Continual); err != nil {
		t.Fatal(err)
	}
	deadline, hasDeadline := t.Deadline()
	if !hasDeadline {
		t.Fatal("disruptive suite requires a Go test deadline")
	}
	budget, err := newRunBudget(time.Now(), deadline)
	if err != nil {
		t.Fatal(err)
	}
	if err := t.Context().Err(); err != nil {
		t.Errorf("disruptive suite canceled before startup: %v", err)
		return
	}

	nsName := envconf.RandomName("disruptive-", 32)
	base, err := buildOperations("Base", s.Installations.Base, nsName)
	if err != nil {
		t.Fatal(err)
	}
	pre, err := buildOperations("PreDisrupt", s.Tests.PreDisrupt, nsName)
	if err != nil {
		t.Fatal(err)
	}
	disrupt, err := buildOperations("Disrupt", s.Installations.Disrupt, nsName)
	if err != nil {
		t.Fatal(err)
	}
	post, err := buildOperations("PostDisrupt", s.Tests.PostDisrupt, nsName)
	if err != nil {
		t.Fatal(err)
	}

	workCtx, cancelWork := context.WithDeadline(context.WithoutCancel(t.Context()), budget.workDeadline)
	t.Cleanup(cancelWork)
	resources := cfg.Client().Resources()
	ns := &corev1.Namespace{}
	ns.Name = nsName
	if err := resources.Create(workCtx, ns); err != nil {
		t.Fatalf("create disruptive namespace %q: %v", nsName, err)
	}
	t.Cleanup(func() {
		if ns.UID == "" {
			t.Errorf("cannot safely delete disruptive namespace %q without its UID", nsName)
			return
		}
		cleanupDeadline := time.Now().Add(budget.cleanup)
		if cleanupDeadline.After(budget.cleanupDeadline) {
			cleanupDeadline = budget.cleanupDeadline
		}
		cleanupCtx, cancel := context.WithDeadline(context.Background(), cleanupDeadline)
		defer cancel()
		uid := ns.UID
		err := resources.Delete(cleanupCtx, ns, func(opts *metav1.DeleteOptions) {
			opts.Preconditions = &metav1.Preconditions{UID: &uid}
		})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete disruptive namespace %q: %v", nsName, err)
		}
	})

	ctx, ok := runOperations(t, testenv, workCtx, base)
	if !ok {
		return
	}
	ctx, ok = runOperations(t, testenv, ctx, pre)
	if !ok {
		return
	}

	stop := make(chan struct{})
	if !startContinualChecks(t, ctx, cfg, budget, stop, s.Tests.Continual) {
		return
	}
	runDisruptiveFlow(t, testenv, ctx, disrupt, post, stop)
}

func runOperations(t *testing.T, testenv env.Environment, ctx context.Context, operations []namedOperation) (context.Context, bool) {
	for _, op := range operations {
		var ok bool
		ctx, ok = runOperation(t, testenv, ctx, op)
		if !ok {
			return ctx, false
		}
	}
	return ctx, true
}

func startContinualChecks(t *testing.T, ctx context.Context, cfg *envconf.Config, budget runBudget, stop chan struct{}, checks []ContinualCheck) bool {
	for _, check := range checks {
		started := t.Run("Continual/"+check.Name, func(child *testing.T) {
			runContinualCheck(child, ctx, cfg, budget, stop, check)
		})
		if !started {
			close(stop)
			return false
		}
	}
	return true
}

func runContinualCheck(child *testing.T, ctx context.Context, cfg *envconf.Config, budget runBudget, stop chan struct{}, check ContinualCheck) {
	defer func() {
		if child.Skipped() {
			child.Errorf("required continual check setup %q was skipped", check.Name)
		}
	}()
	if err := ctx.Err(); err != nil {
		child.Errorf("continual setup %q not started: %v", check.Name, err)
		return
	}

	checkCtx, cancel := context.WithCancel(ctx)
	stopChild := context.AfterFunc(child.Context(), cancel)
	defer func() {
		stopChild()
		cancel()
	}()
	setupCtx, setupOK := setupCheck(child, checkCtx, check, cfg)
	if !setupOK || setupCtx == nil || child.Failed() || child.Skipped() {
		if setupCtx == nil && setupOK {
			child.Errorf("continual setup %q returned a nil context", check.Name)
		}
		return
	}
	requestDeadline := budget.workDeadline
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(requestDeadline) {
		requestDeadline = deadline
	}
	requestCtx, cancelRequests := context.WithDeadline(setupCtx, requestDeadline)
	stopCheck := context.AfterFunc(ctx, cancelRequests)
	defer func() {
		stopCheck()
		cancelRequests()
	}()
	if err := contextErr(ctx, requestCtx); err != nil {
		child.Errorf("continual setup %q context canceled before initial sample: %v", check.Name, err)
		return
	}
	initialSamplePassed := sample(child, requestCtx, check, cfg)
	if err := contextErr(ctx, requestCtx); err != nil {
		child.Errorf("continual setup %q context canceled during initial sample: %v", check.Name, err)
		return
	}
	if !initialSamplePassed || child.Failed() || child.Skipped() {
		return
	}

	child.Parallel()
	ticker := time.NewTicker(check.Interval)
	defer ticker.Stop()
	finish := func() {
		if err := contextErr(ctx, requestCtx); err != nil {
			child.Errorf("continual sampling context canceled: %v", err)
		}
		finalSample(child, setupCtx, check, cfg, budget)
	}
	for {
		select {
		case <-stop:
			finish()
			return
		case <-requestCtx.Done():
			finish()
			return
		case <-ticker.C:
			select {
			case <-stop:
				finish()
				return
			default:
			}
			if requestCtx.Err() != nil {
				finish()
				return
			}
			sample(child, requestCtx, check, cfg)
			if requestCtx.Err() != nil {
				finish()
				return
			}
		}
	}
}

func runDisruptiveFlow(t *testing.T, testenv env.Environment, ctx context.Context, disrupt, post []namedOperation, stop chan struct{}) {
	t.Run("DisruptiveFlow", func(flow *testing.T) {
		flow.Parallel()
		defer close(stop)
		flowCtx := ctx
		for _, op := range disrupt {
			var ok bool
			flowCtx, ok = runOperation(flow, testenv, flowCtx, op)
			if !ok {
				break
			}
		}
		for _, op := range post {
			flowCtx, _ = runOperation(flow, testenv, flowCtx, op)
		}
	})
}

func newRunBudget(now, deadline time.Time) (runBudget, error) {
	remaining := deadline.Sub(now)
	if remaining < minimumRunBudget {
		return runBudget{}, fmt.Errorf("disruptive suite needs at least %s remaining before the Go test deadline; only %s remains", minimumRunBudget, remaining.Round(time.Millisecond))
	}
	// Leave time to report failures and return before the Go watchdog fires.
	deadline = deadline.Add(-time.Second)
	remaining = deadline.Sub(now)
	final := min(sampleTimeout, remaining/3)
	cleanup := min(cleanupReserve, remaining/6)
	return runBudget{
		workDeadline:    deadline.Add(-(final + cleanup)),
		finalDeadline:   deadline.Add(-cleanup),
		cleanupDeadline: deadline,
		final:           final,
		cleanup:         cleanup,
	}, nil
}

type namedOperation struct {
	name    string
	feature features.Feature
}

func buildOperations(phase string, operations []Operation, ns string) ([]namedOperation, error) {
	built := make([]namedOperation, 0, len(operations))
	for i, operation := range operations {
		name := fmt.Sprintf("%s/%02d", phase, i+1)
		if operation == nil {
			return nil, fmt.Errorf("%s operation is nil", name)
		}
		feature := operation(ns)
		if feature == nil || len(feature.Steps()) == 0 {
			return nil, fmt.Errorf("%s operation must build a non-empty feature", name)
		}
		built = append(built, namedOperation{name: name, feature: feature})
	}
	return built, nil
}

func runOperation(t *testing.T, testenv env.Environment, ctx context.Context, op namedOperation) (context.Context, bool) {
	t.Helper()
	if err := ctx.Err(); err != nil {
		t.Errorf("required operation %s not run because its context is canceled: %v", op.name, err)
		return ctx, false
	}
	var next context.Context
	var entered, completed, skipped atomic.Bool
	ran := t.Run(op.name, func(phase *testing.T) {
		entered.Store(true)
		defer func() {
			if value := recover(); value != nil {
				phase.Errorf("panic in required operation %s: %v\n%s", op.name, value, debug.Stack())
			}
			completed.Store(true)
			if phase.Skipped() {
				phase.Errorf("required operation %s was skipped", op.name)
			}
		}()
		next = testenv.WithContext(ctx).Test(phase, observedFeature{Feature: op.feature, skipped: &skipped})
		if skipped.Load() {
			phase.Errorf("required feature %q was skipped", op.feature.Name())
		}
	})
	if !entered.Load() || !completed.Load() {
		t.Errorf("required operation %s callback did not execute and complete (Run=%t, entered=%t, completed=%t)", op.name, ran, entered.Load(), completed.Load())
		return ctx, false
	}
	if next == nil {
		next = ctx
	}
	return next, ran
}

type observedFeature struct {
	features.Feature
	skipped *atomic.Bool
}

func (f observedFeature) Steps() []features.Step {
	steps := f.Feature.Steps()
	observed := make([]features.Step, len(steps))
	for i, step := range steps {
		observed[i] = observedStep{Step: step, skipped: f.skipped}
	}
	return observed
}

func (f observedFeature) Description() string {
	if described, ok := f.Feature.(interface{ Description() string }); ok {
		return described.Description()
	}
	return ""
}

type observedStep struct {
	features.Step
	skipped *atomic.Bool
}

func (s observedStep) Func() features.Func {
	fn := s.Step.Func()
	return func(ctx context.Context, t *testing.T, cfg *envconf.Config) (next context.Context) {
		defer func() {
			if value := recover(); value != nil {
				t.Errorf("panic in feature step: %v\n%s", value, debug.Stack())
				next = ctx
			}
			if t.Skipped() {
				s.skipped.Store(true)
			}
		}()
		return fn(ctx, t, cfg)
	}
}

func (s observedStep) Description() string {
	if described, ok := s.Step.(interface{ Description() string }); ok {
		return described.Description()
	}
	return ""
}

func validateChecks(checks []ContinualCheck) error {
	for _, check := range checks {
		if strings.TrimSpace(check.Name) == "" || strings.Contains(check.Name, "/") || check.Setup == nil || check.Check == nil || check.Interval <= 0 {
			return fmt.Errorf("invalid continual check %q: name (without slash), setup, check, and positive interval are required", check.Name)
		}
		for _, r := range check.Name {
			if !unicode.IsPrint(r) || unicode.IsControl(r) {
				return fmt.Errorf("invalid continual check name %q: control and non-printable characters are not allowed", check.Name)
			}
		}
	}
	return nil
}

func validateRun(cfg *envconf.Config, checkCount int) error {
	if cfg == nil {
		return errors.New("disruptive suite requires an environment configuration")
	}
	parallel, err := integerFlag("test.parallel")
	if err != nil {
		return err
	}
	if parallel < checkCount+1 {
		return fmt.Errorf("disruptive suite needs at least %d Go parallel slots for %d continual checks and the disruptive flow; -test.parallel=%d", checkCount+1, checkCount, parallel)
	}
	if timeout, err := durationFlag("test.timeout"); err != nil || timeout <= 0 {
		if err != nil {
			return err
		}
		return errors.New("disruptive suite requires a positive -test.timeout")
	}
	if count, err := integerFlag("test.count"); err != nil || count != 1 {
		if err != nil {
			return err
		}
		return errors.New("disruptive suite requires -test.count=1")
	}
	if flagString("test.failfast") == "true" {
		return errors.New("disruptive suite does not support -test.failfast")
	}
	if run := flagString("test.run"); strings.Contains(run, "/") {
		return errors.New("disruptive suite does not support partial subtest selection via -test.run")
	}
	if skip := flagString("test.skip"); skip != "" {
		return errors.New("disruptive suite does not support -test.skip")
	}
	if short := flagString("test.short"); short == "true" {
		return errors.New("disruptive suite does not support -test.short")
	}
	if cfg.FeatureRegex() != nil || cfg.SkipFeatureRegex() != nil || cfg.AssessmentRegex() != nil || cfg.SkipAssessmentRegex() != nil || len(cfg.Labels()) != 0 || len(cfg.SkipLabels()) != 0 {
		return errors.New("disruptive suite requires unfiltered features and assessments")
	}
	if cfg.DryRunMode() || cfg.FailFast() {
		return errors.New("disruptive suite does not support framework dry-run or fail-fast mode")
	}
	return nil
}

func integerFlag(name string) (int, error) {
	value := flagString(name)
	if value == "" {
		return 0, fmt.Errorf("required Go test flag -%s is unavailable", name)
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("invalid -%s value %q: %w", name, value, err)
	}
	return parsed, nil
}

func durationFlag(name string) (time.Duration, error) {
	value := flagString(name)
	if value == "" {
		return 0, fmt.Errorf("required Go test flag -%s is unavailable", name)
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("invalid -%s value %q: %w", name, value, err)
	}
	return parsed, nil
}

func flagString(name string) string {
	f := flag.Lookup(name)
	if f == nil {
		return ""
	}
	return f.Value.String()
}

func setupCheck(t *testing.T, ctx context.Context, check ContinualCheck, cfg *envconf.Config) (setupCtx context.Context, ok bool) {
	defer func() {
		if value := recover(); value != nil {
			t.Errorf("panic in continual setup %q: %v\n%s", check.Name, value, debug.Stack())
			setupCtx, ok = nil, false
		}
	}()
	return check.Setup(ctx, t, cfg), true
}

func sample(t *testing.T, ctx context.Context, check ContinualCheck, cfg *envconf.Config) bool {
	t.Helper()
	if ctx.Err() != nil {
		return false
	}
	checkCtx, cancel := context.WithTimeout(ctx, sampleTimeout)
	defer cancel()
	reporter := &sampleT{t: t}
	callCheck(checkCtx, reporter, check, cfg)
	return !reporter.failed
}

func contextErr(ctx, requestCtx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return requestCtx.Err()
}

func finalSample(t *testing.T, ctx context.Context, check ContinualCheck, cfg *envconf.Config, budget runBudget) {
	t.Helper()
	finalDeadline := time.Now().Add(budget.final)
	if budget.finalDeadline.Before(finalDeadline) {
		finalDeadline = budget.finalDeadline
	}
	if !time.Now().Before(finalDeadline) {
		t.Errorf("final sample %q has no remaining deadline budget", check.Name)
		return
	}
	finalCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), finalDeadline)
	defer cancel()
	callCheck(finalCtx, &sampleT{t: t}, check, cfg)
}

func callCheck(ctx context.Context, reporter *sampleT, check ContinualCheck, cfg *envconf.Config) {
	defer func() {
		if value := recover(); value != nil {
			reporter.Errorf("panic in continual check %q: %v\n%s", check.Name, value, debug.Stack())
		}
	}()
	check.Check(ctx, reporter, cfg)
}

type sampleT struct {
	t      T
	failed bool
}

func (t *sampleT) Errorf(format string, args ...any) {
	t.failed = true
	t.t.Errorf(format, args...)
}
func (t *sampleT) Logf(format string, args ...any) { t.t.Logf(format, args...) }
func (t *sampleT) Helper()                         { t.t.Helper() }
