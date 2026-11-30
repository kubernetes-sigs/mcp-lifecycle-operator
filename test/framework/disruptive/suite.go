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
// sample system behavior while an operation is in progress.
package disruptive

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

// T deliberately excludes FailNow and Fatal methods, so a failed sample cannot
// end the sampling window early.
type T interface {
	Errorf(string, ...any)
	Logf(string, ...any)
	Helper()
}

// Operation runs one phase of a disruptive scenario.
type Operation func(context.Context, *testing.T, *envconf.Config, string) error

// ContinualCheck sets up a resource once and checks it repeatedly. Check gets
// only T, preventing Fatal/FailNow from prematurely ending sampling.
type ContinualCheck struct {
	Name     string
	Setup    func(context.Context, *testing.T, *envconf.Config, string) error
	Check    func(context.Context, T, *envconf.Config, string) error
	Interval time.Duration
}

// Suite runs Base and Pre synchronously, then gates disruption on successful
// continual setup and initial samples. Sample failures are non-fatal to the window.
type Suite struct {
	Base      Operation
	Pre       []Operation
	Disrupt   Operation
	Post      []Operation
	Checks    []ContinualCheck
	Namespace string
}

func (s Suite) Run(t *testing.T, cfg *envconf.Config) {
	t.Helper()
	ctx := t.Context()
	if err := ctx.Err(); err != nil {
		t.Errorf("disruptive suite canceled: %v", err)
		return
	}
	if s.Namespace == "" {
		t.Fatal("disruptive suite requires a namespace")
	}
	ns := &corev1.Namespace{Name: s.Namespace}
	if err := cfg.Client().Resources().Create(ctx, ns); err != nil {
		t.Fatalf("create disruptive namespace %q: %v", s.Namespace, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := cfg.Client().Resources().Delete(cleanupCtx, ns); err != nil {
			t.Errorf("delete disruptive namespace %q: %v", s.Namespace, err)
		}
	})

	schedule := schedule{base: s.phase(t, "Base", s.Base, cfg), disrupt: s.phase(t, "Disrupt", s.Disrupt, cfg)}
	for i, op := range s.Pre {
		schedule.pre = append(schedule.pre, s.phase(t, fmt.Sprintf("Pre/%02d", i), op, cfg))
	}
	for _, check := range s.Checks {
		if check.Name == "" || check.Setup == nil || check.Check == nil || check.Interval <= 0 {
			t.Fatalf("invalid continual check %q: name, setup, check, and a positive interval are required", check.Name)
			return
		}
		schedule.checks = append(schedule.checks, continualCheck{
			name:     check.Name,
			interval: check.Interval,
			setup: func(ctx context.Context) error {
				return s.setup(t, ctx, check, cfg)
			},
			initial: func(ctx context.Context) error {
				var checkErr error
				ok := t.Run("InitialSample/"+check.Name, func(child *testing.T) {
					checkErr = s.sample(child, ctx, check, cfg)
					if checkErr != nil {
						child.Errorf("initial sample failed: %v", checkErr)
					}
				})
				if checkErr != nil {
					return checkErr
				}
				if !ok {
					return fmt.Errorf("initial sample %q failed", check.Name)
				}
				return nil
			},
			sample: func(ctx context.Context) error { return s.sample(t, ctx, check, cfg) },
		})
	}
	for i, op := range s.Post {
		schedule.post = append(schedule.post, s.phase(t, fmt.Sprintf("Post/%02d", i), op, cfg))
	}
	schedule.run(ctx, t)
}

func (s Suite) phase(parent *testing.T, name string, op Operation, cfg *envconf.Config) phase {
	return func(ctx context.Context) error {
		if op == nil {
			return fmt.Errorf("%s operation is nil", name)
		}
		var phaseErr error
		ok := parent.Run(name, func(t *testing.T) {
			if err := ctx.Err(); err != nil {
				phaseErr = err
				t.Errorf("%s canceled: %v", name, err)
				return
			}
			phaseErr = op(ctx, t, cfg, s.Namespace)
			if phaseErr != nil {
				t.Errorf("%s failed: %v", name, phaseErr)
			}
		})
		if phaseErr != nil {
			return phaseErr
		}
		if !ok {
			return fmt.Errorf("%s subtest failed", name)
		}
		return nil
	}
}

func (s Suite) sample(parent *testing.T, ctx context.Context, check ContinualCheck, cfg *envconf.Config) error {
	reporter := &sampleT{parent: parent}
	return errors.Join(check.Check(ctx, reporter, cfg, s.Namespace), errors.Join(reporter.errors...))
}

func (s Suite) setup(parent *testing.T, ctx context.Context, check ContinualCheck, cfg *envconf.Config) error {
	var setupErr error
	ok := parent.Run("ContinualSetup/"+check.Name, func(t *testing.T) {
		if err := ctx.Err(); err != nil {
			setupErr = err
			t.Errorf("continual setup canceled: %v", err)
			return
		}
		setupErr = check.Setup(ctx, t, cfg, s.Namespace)
		if setupErr != nil {
			t.Errorf("continual setup failed: %v", setupErr)
		}
	})
	if setupErr != nil {
		return setupErr
	}
	if !ok {
		return fmt.Errorf("continual setup %q failed", check.Name)
	}
	return nil
}

type sampleT struct {
	parent *testing.T
	errors []error
}

func (t *sampleT) Errorf(format string, args ...any) {
	t.errors = append(t.errors, fmt.Errorf(format, args...))
}
func (t *sampleT) Logf(format string, args ...any) { t.parent.Logf(format, args...) }
func (t *sampleT) Helper()                         { t.parent.Helper() }
