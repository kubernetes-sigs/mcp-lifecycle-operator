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

package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

func TestParseTimeoutSeconds(t *testing.T) {
	const def = 42 * time.Second
	cases := []struct {
		name string
		in   string
		want time.Duration
	}{
		{"empty falls back to default", "", def},
		{"non-numeric falls back to default", "abc", def},
		{"zero falls back to default", "0", def},
		{"negative falls back to default", "-5", def},
		{"positive is seconds", "90", 90 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseTimeoutSeconds(tc.in, def); got != tc.want {
				t.Errorf("parseTimeoutSeconds(%q) = %v; want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestTimeoutFor(t *testing.T) {
	d := testDispatcher(&fakeExecutor{}) // defaultTimeout = 60s
	cases := []struct {
		name    string
		seconds int
		want    time.Duration
	}{
		{"zero uses dispatcher default", 0, 60 * time.Second},
		{"negative uses dispatcher default", -1, 60 * time.Second},
		{"positive caller value honoured", 30, 30 * time.Second},
		{"above cap is clamped to maxTimeout", int(maxTimeout.Seconds()) + 60, maxTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := d.timeoutFor(tc.seconds); got != tc.want {
				t.Errorf("timeoutFor(%d) = %v; want %v", tc.seconds, got, tc.want)
			}
		})
	}
}

// TestBuildDispatcherRequiresOpenShellConfig confirms the dispatcher refuses to
// start without the OpenShell gateway configuration, so the failure is a clear
// configuration error rather than a failure on the first execution.
func TestBuildDispatcherRequiresOpenShellConfig(t *testing.T) {
	t.Setenv(codemode.EnvOpenShellConfigDir, "")
	if _, _, err := buildDispatcher(); err == nil || !strings.Contains(err.Error(), "gateway configuration") {
		t.Fatalf("buildDispatcher error = %v, want missing gateway configuration error", err)
	}
}

type recordingSweeper struct{ namespaces, toolsets []string }

func (s *recordingSweeper) SweepOrphans(_ context.Context, namespace, toolset string) (int, error) {
	s.namespaces = append(s.namespaces, namespace)
	s.toolsets = append(s.toolsets, toolset)
	return 0, nil
}

// TestSweepOrphansRunsAtStartup checks that the dispatcher sweeps its own
// toolset immediately rather than only after the first interval.
func TestSweepOrphansRunsAtStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sweeper := &recordingSweeper{}
	sweepOrphans(ctx, logr.Discard(), sweeper, "tenant", "ops")
	if len(sweeper.toolsets) != 1 || sweeper.namespaces[0] != "tenant" || sweeper.toolsets[0] != "ops" {
		t.Fatalf("sweeps = %v %v; want one sweep of tenant/ops", sweeper.namespaces, sweeper.toolsets)
	}
}
