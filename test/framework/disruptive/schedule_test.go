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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

type report struct {
	mu       sync.Mutex
	messages []string
}

func (r *report) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.messages = append(r.messages, fmt.Sprintf(format, args...))
}
func (*report) Logf(string, ...any) {}
func (*report) Helper()             {}

func TestScheduleContinuesSamplingThroughPostAfterTransientFailure(t *testing.T) {
	var order []string
	var mu sync.Mutex
	add := func(v string) { mu.Lock(); order = append(order, v); mu.Unlock() }
	periodic := make(chan struct{}, 10)
	postSampling := make(chan struct{}, 1)
	inPost := atomic.Bool{}
	var samples atomic.Int32
	check := ContinualCheck{Name: "availability", Check: func(_ context.Context, reporter T, _ *envconf.Config, _ string) error {
		n := samples.Add(1)
		if n == 1 { // initial sample
			return nil
		}
		select {
		case periodic <- struct{}{}:
		default:
		}
		if inPost.Load() {
			select {
			case postSampling <- struct{}{}:
			default:
			}
		}
		if n == 2 {
			reporter.Errorf("transient")
		}
		return nil
	}}
	s := schedule{
		base: func(context.Context) error { add("base"); return nil },
		pre:  []phase{func(context.Context) error { add("pre"); return nil }},
		checks: []continualCheck{{
			name: check.Name, interval: time.Millisecond,
			setup:   func(context.Context) error { add("setup"); return nil },
			initial: func(ctx context.Context) error { add("initial"); return (Suite{}).sample(t, ctx, check, nil) },
			sample:  func(ctx context.Context) error { return (Suite{}).sample(t, ctx, check, nil) },
		}},
		disrupt: func(context.Context) error {
			add("disrupt")
			for range 2 {
				select {
				case <-periodic:
				case <-time.After(time.Second):
					return errors.New("sampler did not continue after transient failure")
				}
			}
			return nil
		},
		post: []phase{func(context.Context) error {
			add("post")
			inPost.Store(true)
			select {
			case <-postSampling:
				return nil
			case <-time.After(time.Second):
				return errors.New("sampling stopped before post-check")
			}
		}},
	}
	r := &report{}
	if s.run(context.Background(), r) {
		t.Fatal("sample failure should make the schedule fail")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(order) < 6 || strings.Join(order[:5], ",") != "base,pre,setup,initial,disrupt" || order[len(order)-1] != "post" {
		t.Fatalf("unexpected phase order: %v", order)
	}
	if samples.Load() < 5 {
		t.Fatalf("sampling stopped after transient failure: %d samples", samples.Load())
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.messages) == 0 {
		t.Fatal("transient sample failure was not reported")
	}
}

func TestScheduleFailureGates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check continualCheck
		base  phase
		pre   []phase
	}{
		{name: "base", base: func(context.Context) error { return errors.New("base") }},
		{name: "pre", base: func(context.Context) error { return nil }, pre: []phase{func(context.Context) error { return errors.New("pre") }}},
		{name: "setup", base: func(context.Context) error { return nil }, check: continualCheck{name: "check", interval: time.Second, setup: func(context.Context) error { return errors.New("setup") }, initial: func(context.Context) error { t.Error("initial ran"); return nil }, sample: func(context.Context) error { return nil }}},
		{name: "initial", base: func(context.Context) error { return nil }, check: continualCheck{name: "check", interval: time.Second, setup: func(context.Context) error { return nil }, initial: func(context.Context) error { return errors.New("initial") }, sample: func(context.Context) error { return nil }}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := schedule{base: tc.base, pre: tc.pre, checks: []continualCheck{tc.check}, disrupt: func(context.Context) error { t.Error("disruption ran"); return nil }}
			r := &report{}
			if s.run(context.Background(), r) {
				t.Fatal("failed gate returned success")
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if len(r.messages) == 0 {
				t.Fatal("gate failure was not reported")
			}
		})
	}
}

func TestScheduleReturnsFailureForDisruptionAndPost(t *testing.T) {
	r := &report{}
	s := schedule{
		base:    func(context.Context) error { return nil },
		disrupt: func(context.Context) error { return errors.New("disrupt") },
		post:    []phase{func(context.Context) error { return errors.New("post") }},
	}
	if s.run(context.Background(), r) {
		t.Fatal("failed disruption/post returned success")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.messages) != 2 {
		t.Fatalf("reported %d failures, want disruption and post", len(r.messages))
	}
}

func TestScheduleCanceledContextDoesNotStartPhases(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	s := schedule{
		base:    func(context.Context) error { called = true; return nil },
		disrupt: func(context.Context) error { called = true; return nil },
		post:    []phase{func(context.Context) error { called = true; return nil }},
	}
	if s.run(ctx, &report{}) || called {
		t.Fatalf("canceled schedule ran a phase or succeeded: called=%v", called)
	}
}

func TestScheduleCancelsAndJoinsInFlightSampler(t *testing.T) {
	started := make(chan struct{})
	var calls atomic.Int32
	check := func(ctx context.Context) error {
		switch calls.Add(1) {
		case 1: // initial sample
			return nil
		case 2: // periodic sample, must be canceled at window closure
			close(started)
			<-ctx.Done()
			return ctx.Err()
		default: // final sample has a fresh bounded context
			if ctx.Err() != nil {
				return fmt.Errorf("final sample context is canceled: %w", ctx.Err())
			}
			if _, ok := ctx.Deadline(); !ok {
				return errors.New("final sample context has no deadline")
			}
			return nil
		}
	}
	s := schedule{
		base: func(context.Context) error { return nil },
		checks: []continualCheck{{
			name: "blocked", interval: time.Millisecond,
			setup:   func(context.Context) error { return nil },
			initial: check,
			sample:  check,
		}},
		disrupt: func(context.Context) error {
			select {
			case <-started:
				return nil
			case <-time.After(time.Second):
				return errors.New("sampler did not start")
			}
		},
	}
	start := time.Now()
	r := &report{}
	if !s.run(context.Background(), r) {
		t.Fatalf("normal window closure failed: %v", r.messages)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("sampler shutdown took %v", elapsed)
	}
	if calls.Load() != 3 {
		t.Fatalf("got %d samples, want initial, in-flight, and final", calls.Load())
	}
}

func TestSchedulePreservesFailureJoinedWithWindowCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{})
	var samples atomic.Int32
	violation := errors.New("observed endpoint outage")
	r := &report{}
	s := schedule{
		base: func(context.Context) error { return nil },
		checks: []continualCheck{{
			name: "availability", interval: time.Millisecond,
			setup: func(context.Context) error { return nil }, initial: func(context.Context) error { return nil },
			sample: func(ctx context.Context) error {
				if samples.Add(1) == 1 {
					close(started)
					<-ctx.Done()
					return errors.Join(violation, ctx.Err())
				}
				return nil // the final sample recovers, but cannot erase the outage
			},
		}},
		disrupt: func(ctx context.Context) error {
			select {
			case <-started:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	if s.run(ctx, r) || samples.Load() != 2 {
		t.Fatalf("outage was masked or final sample did not run: samples=%d", samples.Load())
	}
	if len(r.messages) != 1 || !strings.Contains(r.messages[0], violation.Error()) {
		t.Fatalf("independent failure was lost at shutdown: %v", r.messages)
	}
}

func TestCancellationOnly(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{context.Canceled, true},
		{fmt.Errorf("wrapped: %w", context.Canceled), true},
		{errors.Join(context.Canceled, context.Canceled), true},
		{fmt.Errorf("wrapped: %w", errors.Join(context.Canceled, errors.New("outage"))), false},
		{context.DeadlineExceeded, false},
	} {
		if got := cancellationOnly(tc.err); got != tc.want {
			t.Errorf("cancellationOnly(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestSamplePeriodicSkipsCanceledWindow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	if samplePeriodic(ctx, context.Background(), continualCheck{sample: func(context.Context) error {
		called = true
		return nil
	}}, &report{}, &atomic.Bool{}) {
		t.Fatal("canceled window was treated as active")
	}
	if called {
		t.Fatal("sample ran after window cancellation")
	}
}

func TestScheduleCancellationSkipsPostAndFinalSampleIsFresh(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	check := func(ctx context.Context) error {
		n := calls.Add(1)
		if n == 1 {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, ok := ctx.Deadline(); !ok {
			return errors.New("sample context has no deadline")
		}
		return nil
	}
	postCalled := false
	s := schedule{
		base: func(context.Context) error { return nil },
		checks: []continualCheck{{
			name: "cancel", interval: time.Hour,
			setup: func(context.Context) error { return nil }, initial: check, sample: check,
		}},
		disrupt: func(context.Context) error { cancel(); return nil },
		post:    []phase{func(context.Context) error { postCalled = true; return nil }},
	}
	if s.run(ctx, &report{}) || postCalled {
		t.Fatalf("canceled schedule ran post or succeeded: post=%v", postCalled)
	}
	if calls.Load() != 2 {
		t.Fatalf("got %d samples, want initial and fresh final", calls.Load())
	}
}
