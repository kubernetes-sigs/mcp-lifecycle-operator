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
	"sync"
	"sync/atomic"
	"time"
)

const sampleTimeout = 30 * time.Second

type phase func(context.Context) error

type continualCheck struct {
	name     string
	setup    phase
	initial  phase
	sample   phase
	interval time.Duration
}

type schedule struct {
	base    phase
	pre     []phase
	checks  []continualCheck
	disrupt phase
	post    []phase
}

// run enforces baseline gates and samples until disruption and postchecks finish.
// Sampling failures are reported but do not shorten the window.
func (s schedule) run(ctx context.Context, t T) bool {
	ok := true
	run := func(name string, p phase) bool {
		if err := runPhase(ctx, name, p); err != nil {
			t.Errorf("%s phase failed: %v", name, err)
			ok = false
			return false
		}
		return true
	}
	if !run("base", s.base) {
		return false
	}
	for i, p := range s.pre {
		if !run(fmt.Sprintf("pre-check %d", i), p) {
			return false
		}
	}
	for i, check := range s.checks {
		if check.name == "" || check.setup == nil || check.initial == nil || check.sample == nil || check.interval <= 0 {
			t.Errorf("invalid continual check %d: name, setup, initial sample, sample, and positive interval are required", i)
			return false
		}
	}
	for _, check := range s.checks {
		if !run(fmt.Sprintf("continual setup %s", check.name), check.setup) {
			return false
		}
	}
	for _, check := range s.checks {
		sampleCtx, sampleCancel := context.WithTimeout(ctx, sampleTimeout)
		err := runPhase(sampleCtx, fmt.Sprintf("initial sample %s", check.name), check.initial)
		sampleCancel()
		if err != nil {
			t.Errorf("initial sample %s phase failed: %v", check.name, err)
			return false
		}
	}

	windowCtx, cancel := context.WithCancel(ctx)
	var failed atomic.Bool
	var wg sync.WaitGroup
	for _, check := range s.checks {
		wg.Add(1)
		go func(check continualCheck) {
			defer wg.Done()
			ticker := time.NewTicker(check.interval)
			defer ticker.Stop()
			for {
				select {
				case <-windowCtx.Done():
					return
				case <-ticker.C:
					if !samplePeriodic(windowCtx, ctx, check, t, &failed) {
						return
					}
				}
			}
		}(check)
	}

	if err := runPhase(ctx, "disruptive operation", s.disrupt); err != nil {
		t.Errorf("disruptive operation failed: %v", err)
		ok = false
	}
	for i, p := range s.post {
		if err := runPhase(ctx, fmt.Sprintf("post-check %d", i), p); err != nil {
			t.Errorf("post-check %d failed: %v", i, err)
			ok = false
		}
	}

	if err := ctx.Err(); err != nil {
		t.Errorf("sampling window canceled: %v", err)
		ok = false
	}
	cancel()
	wg.Wait()
	for _, check := range s.checks {
		finalCtx, finalCancel := context.WithTimeout(context.WithoutCancel(ctx), sampleTimeout)
		if err := check.sample(finalCtx); err != nil {
			t.Errorf("final sample %s failed: %v", check.name, err)
			ok = false
		}
		finalCancel()
	}
	return ok && !failed.Load()
}

func samplePeriodic(windowCtx, ctx context.Context, check continualCheck, t T, failed *atomic.Bool) bool {
	if windowCtx.Err() != nil {
		return false
	}
	sampleCtx, sampleCancel := context.WithTimeout(windowCtx, sampleTimeout)
	defer sampleCancel()
	if err := check.sample(sampleCtx); err != nil {
		// Closing a successful window interrupts an unfinished sample.
		// It is not an outage; the fresh final sample still has to pass.
		if windowCtx.Err() == nil || ctx.Err() != nil || !cancellationOnly(err) {
			t.Errorf("continual sample %s failed: %v", check.name, err)
			failed.Store(true)
		}
	}
	return true
}

// cancellationOnly distinguishes an interrupted request from a sample that also
// observed a genuine failure before shutdown (for example errors.Join).
func cancellationOnly(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !cancellationOnly(child) {
				return false
			}
		}
		return true
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return cancellationOnly(wrapped)
	}
	return errors.Is(err, context.Canceled)
}

func runPhase(ctx context.Context, name string, p phase) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s canceled: %w", name, err)
	}
	if p == nil {
		return fmt.Errorf("%s is nil", name)
	}
	return p(ctx)
}
