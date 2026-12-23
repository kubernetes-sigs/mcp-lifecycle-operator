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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

// fakeExecutor records the RunnerSpec it is handed and returns canned
// results. It exists entirely in-process: no controller, no reconcile loop, no
// API server. The tests thus show that an execution does not need the
// operator.
type fakeExecutor struct {
	mu       sync.Mutex
	executed []codemode.RunnerSpec
	result   []byte
	err      error
	delay    time.Duration
}

func (f *fakeExecutor) Execute(ctx context.Context, spec codemode.RunnerSpec) ([]byte, error) {
	f.mu.Lock()
	f.executed = append(f.executed, spec)
	f.mu.Unlock()
	if f.delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(f.delay):
		}
	}
	return f.result, f.err
}

func testDispatcher(e executor) *dispatcher {
	return &dispatcher{
		toolset:     "ops-toolset",
		executor:    e,
		namespace:   "demo",
		runnerImage: "quay.io/matzew/codemode-runner:latest",
		endpoints: []codemode.Endpoint{
			{Server: "kubernetes", URL: "http://kubernetes.demo.svc:8080/mcp"},
			{Server: "github", URL: "http://github.demo.svc:8080/mcp"},
		},
		defaultTimeout: 60 * time.Second,
		sem:            make(chan struct{}, maxConcurrentExecutions),
	}
}

func TestRunReturnsSingleCombinedResult(t *testing.T) {
	// Simulate a two-call script whose only output is one combined value.
	fp := &fakeExecutor{result: []byte(`{"result":{"pods":3,"repos":5,"total":8}}`)}
	d := testDispatcher(fp)

	out := d.run(context.Background(), executeCodeInput{
		Code:    "var a = tools.kubernetes.list({}); var b = tools.github.list({}); return a + b;",
		Toolset: "ops-toolset",
	})

	if out.Error != nil {
		t.Fatalf("unexpected error: %+v", out.Error)
	}
	var result map[string]int
	if err := remarshal(out.Result, &result); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if result["total"] != 8 {
		t.Errorf("total = %v; want 8", result["total"])
	}

	// Exactly one execution ran, and it received the full allow-list
	// (containment plumbing).
	if len(fp.executed) != 1 {
		t.Fatalf("executions = %d; want 1", len(fp.executed))
	}
	if got := len(fp.executed[0].AllowedEndpoints); got != 2 {
		t.Errorf("allowed endpoints = %d; want 2", got)
	}
	if fp.executed[0].Code == "" {
		t.Errorf("code was not shipped to the sandbox")
	}
}

func TestRunUnknownToolsetIsInvalidRequest(t *testing.T) {
	fp := &fakeExecutor{result: []byte(`{"result":null}`)}
	d := testDispatcher(fp)

	out := d.run(context.Background(), executeCodeInput{Code: "return 1;", Toolset: "nope"})
	if out.Error == nil || out.Error.Type != errTypeInvalid {
		t.Fatalf("out = %+v; want InvalidRequest", out)
	}
	if len(fp.executed) != 0 {
		t.Errorf("unknown toolset must not start an execution")
	}
}

func TestRunExecutorFailureIsBackendError(t *testing.T) {
	fp := &fakeExecutor{err: errors.New("no capacity")}
	d := testDispatcher(fp)

	out := d.run(context.Background(), executeCodeInput{Code: "return 1;", Toolset: "ops-toolset"})
	if out.Error == nil || out.Error.Type != errTypeBackend {
		t.Fatalf("out = %+v; want BackendError", out)
	}
}

func TestRunEmptyEnvelopeIsBackendError(t *testing.T) {
	for _, raw := range []string{`{}`, `null`, `{"error":null}`, `{"error":{}}`} {
		t.Run(raw, func(t *testing.T) {
			d := testDispatcher(&fakeExecutor{result: []byte(raw)})
			out := d.run(context.Background(), executeCodeInput{Code: "return 1;", Toolset: "ops-toolset"})
			if out.Error == nil || out.Error.Type != errTypeBackend || out.Result != nil {
				t.Fatalf("out = %+v; want BackendError", out)
			}
		})
	}
}

func TestRunNullResultSucceeds(t *testing.T) {
	d := testDispatcher(&fakeExecutor{result: []byte(`{"result":null}`)})
	out := d.run(context.Background(), executeCodeInput{Code: "return null;", Toolset: "ops-toolset"})
	if raw, ok := out.Result.(json.RawMessage); out.Error != nil || !ok || string(raw) != "null" {
		t.Fatalf("out = %+v; want a successful null result", out)
	}
}

func TestRunScriptErrorPassesThrough(t *testing.T) {
	// A ScriptError originates in the sandbox; the dispatcher forwards it verbatim.
	fp := &fakeExecutor{result: []byte(`{"error":{"type":"ScriptError","message":"server \"x\" not allowed"}}`)}
	d := testDispatcher(fp)

	out := d.run(context.Background(), executeCodeInput{Code: "tools.call('x','y',{})", Toolset: "ops-toolset"})
	if out.Error == nil || out.Error.Type != "ScriptError" {
		t.Fatalf("out = %+v; want ScriptError", out)
	}
}

func TestRunTimeoutIsTimeoutError(t *testing.T) {
	// A sandbox that never finishes; a short parent context expires the execution.
	fp := &fakeExecutor{delay: time.Hour}
	d := testDispatcher(fp)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	out := d.run(ctx, executeCodeInput{Code: "return 1;", Toolset: "ops-toolset"})
	if out.Error == nil || out.Error.Type != errTypeTimeout {
		t.Fatalf("out = %+v; want TimeoutError", out)
	}
}

func TestRunDoesNotStartExecutionWhenCapacityWaitIsCanceled(t *testing.T) {
	fp := &fakeExecutor{}
	d := testDispatcher(fp)
	for range cap(d.sem) {
		d.sem <- struct{}{}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	out := d.run(ctx, executeCodeInput{Code: "return 1;", Toolset: "ops-toolset"})
	if out.Error == nil || out.Error.Type != errTypeTimeout {
		t.Fatalf("out = %+v, want a timeout waiting for the execution slot", out)
	}
	if len(fp.executed) != 0 || len(d.sem) != cap(d.sem) {
		t.Fatal("canceled request started an execution or freed an occupied slot")
	}
}

func TestRunKeepExecutionErrorWhenDeadlineExpiresDuringCleanup(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"backend failure", errors.New("runner exited with code 1"), errTypeBackend},
		{"input too large", fmt.Errorf("command too long: %w", codemode.ErrInputTooLarge), errTypeInvalid},
		{"execution deadline", fmt.Errorf("running code: %w", context.DeadlineExceeded), errTypeTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			d := testDispatcher(executorFunc(func(ctx context.Context, _ codemode.RunnerSpec) ([]byte, error) {
				<-ctx.Done()
				return nil, tc.err
			}))
			out := d.run(ctx, executeCodeInput{Code: "return 1;", Toolset: "ops-toolset"})
			if out.Error == nil || out.Error.Type != tc.want {
				t.Fatalf("out = %+v; want %s", out, tc.want)
			}
		})
	}
}

// TestRunRejectsOversizeCode checks that an oversize script fails as an
// InvalidRequest before the executor creates a sandbox.
func TestRunRejectsOversizeCode(t *testing.T) {
	fp := &fakeExecutor{result: []byte(`{"result":1}`)}
	d := testDispatcher(fp)

	out := d.run(context.Background(), executeCodeInput{Code: strings.Repeat("x", maxCodeBytes+1), Toolset: "ops-toolset"})
	if out.Error == nil || out.Error.Type != errTypeInvalid || !strings.Contains(out.Error.Message, "exceeds the limit") {
		t.Fatalf("out = %+v; want InvalidRequest for oversize code", out)
	}
	if len(fp.executed) != 0 {
		t.Fatal("oversize code must not start an execution")
	}

	out = d.run(context.Background(), executeCodeInput{Code: strings.Repeat("x", maxCodeBytes), Toolset: "ops-toolset"})
	if out.Error != nil || len(fp.executed) != 1 {
		t.Fatalf("out = %+v; code at the limit must run", out)
	}
}

// TestRunReportsUndeliverableInputAsInvalidRequest checks that an executor
// that cannot deliver the script makes the dispatcher report an
// InvalidRequest, because retrying the same request cannot succeed.
func TestRunReportsUndeliverableInputAsInvalidRequest(t *testing.T) {
	fp := &fakeExecutor{err: fmt.Errorf("command too long: %w", codemode.ErrInputTooLarge)}
	out := testDispatcher(fp).run(context.Background(), executeCodeInput{Code: "return 1;", Toolset: "ops-toolset"})
	if out.Error == nil || out.Error.Type != errTypeInvalid || !strings.Contains(out.Error.Message, "command too long") {
		t.Fatalf("out = %+v; want InvalidRequest", out)
	}
}

// TestRunExecutionTimeoutIsTimeoutError checks that the dispatcher reports an
// executor's execution timeout as a TimeoutError although its own deadline has
// not expired.
func TestRunExecutionTimeoutIsTimeoutError(t *testing.T) {
	fp := &fakeExecutor{err: fmt.Errorf("running code: %w", codemode.ErrExecutionTimeout)}
	d := testDispatcher(fp)

	out := d.run(context.Background(), executeCodeInput{Code: "return 1;", Toolset: "ops-toolset"})
	if out.Error == nil || out.Error.Type != errTypeTimeout {
		t.Fatalf("out = %+v; want TimeoutError", out)
	}
}

// TestRunDeadlineIncludesStartBudget checks that the sandbox start budget
// extends the overall deadline instead of consuming the execution timeout.
func TestRunDeadlineIncludesStartBudget(t *testing.T) {
	var deadline time.Time
	d := testDispatcher(executorFunc(func(ctx context.Context, _ codemode.RunnerSpec) ([]byte, error) {
		deadline, _ = ctx.Deadline()
		return []byte(`{"result":1}`), nil
	}))
	d.startBudget = 2 * time.Minute
	start := time.Now()
	d.run(context.Background(), executeCodeInput{Code: "return 1;", Toolset: "ops-toolset", Timeout: 10})
	if got, want := deadline.Sub(start), 2*time.Minute+10*time.Second+30*time.Second; got < want || got > want+5*time.Second {
		t.Fatalf("overall budget = %s; want %s", got, want)
	}
}

type executorFunc func(ctx context.Context, spec codemode.RunnerSpec) ([]byte, error)

func (f executorFunc) Execute(ctx context.Context, spec codemode.RunnerSpec) ([]byte, error) {
	return f(ctx, spec)
}

func TestListToolsets(t *testing.T) {
	d := testDispatcher(&fakeExecutor{})
	// Inject a catalog per server so discovery is exercised without a live backend.
	d.listBackend = func(_ context.Context, ep codemode.Endpoint) ([]backendTool, error) {
		return []backendTool{
			{Name: ep.Server + "_list", Description: "list " + ep.Server + " objects"},
		}, nil
	}

	out := d.listToolsets(context.Background())
	if len(out.Toolsets) != 1 || out.Toolsets[0].Name != "ops-toolset" {
		t.Fatalf("toolsets = %+v; want the single configured toolset", out.Toolsets)
	}

	servers := out.Toolsets[0].Servers
	if len(servers) != 2 {
		t.Fatalf("servers = %+v; want kubernetes and github", servers)
	}
	// Progressive disclosure: each server advertises its tool names.
	for _, s := range servers {
		if s.Error != "" {
			t.Errorf("server %q reported error: %s", s.Name, s.Error)
		}
		want := s.Name + "_list"
		if len(s.Tools) != 1 || s.Tools[0].Name != want {
			t.Errorf("server %q tools = %+v; want one tool %q", s.Name, s.Tools, want)
		}
	}

	// Each MCPToolset has its own dispatcher, so the dispatcher lists only its
	// own toolset and omits any other.
	for _, ts := range out.Toolsets {
		if ts.Name != d.toolset {
			t.Errorf("listed a toolset this dispatcher does not serve: %q", ts.Name)
		}
	}
}

func TestCredentialedDiscoveryUsesSandboxForBoundEndpoint(t *testing.T) {
	exec := &fakeExecutor{result: []byte(`{"result":[{"name":"search","description":"Search","inputSchema":{"type":"object"}}]}`)}
	d := testDispatcher(exec)
	protected := codemode.Endpoint{
		Server:     "github",
		URL:        "https://github.demo.svc/mcp",
		Credential: &codemode.BackendCredential{Provider: "github-tools", TokenEnv: "MCPLO_TOOL_GITHUB_TOKEN"},
	}
	d.endpoints[1] = protected
	d.listBackend = func(_ context.Context, ep codemode.Endpoint) ([]backendTool, error) {
		if ep.Credential != nil {
			t.Error("credentialed endpoint reached direct discovery")
		}
		return []backendTool{{Name: "pods_list"}}, nil
	}

	servers := d.listToolsets(t.Context()).Toolsets[0].Servers
	if tools := servers[0].Tools; len(tools) != 1 || tools[0].Name != "pods_list" {
		t.Fatalf("direct discovery = %+v, want pods_list", servers[0])
	}
	if tools := servers[1].Tools; len(tools) != 1 || tools[0].Name != "search" {
		t.Fatalf("credentialed discovery = %+v, want search", servers[1])
	}
	described := d.describeTool(t.Context(), describeToolInput{Server: "github", Tool: "search"})
	schema, ok := described.InputSchema.(map[string]any)
	if described.Error != nil || described.Description != "Search" || !ok || schema["type"] != "object" {
		t.Fatalf("describe_tool = %+v, want the bound backend schema", described)
	}
	if len(exec.executed) != 2 {
		t.Fatalf("executions = %d, want discovery and describe", len(exec.executed))
	}
	if exec.executed[0].DiscoverTool != "" || exec.executed[1].DiscoverTool != "search" {
		t.Fatal("only describe_tool should select a tool")
	}
	for _, spec := range exec.executed {
		if !spec.DiscoverTools || spec.Code != "" || spec.Timeout != backendListTimeout ||
			spec.Namespace != d.namespace || spec.Toolset != d.toolset || spec.RunnerImage != d.runnerImage ||
			len(spec.AllowedEndpoints) != 1 || spec.AllowedEndpoints[0] != protected {
			t.Fatalf("discovery spec = %+v, want fixed operation for selected endpoint only", spec)
		}
	}
}

func TestCredentialedDiscoverySharesSandboxSlots(t *testing.T) {
	exec := &fakeExecutor{}
	d := testDispatcher(exec)
	d.endpoints[1].Credential = &codemode.BackendCredential{Provider: "github-tools", TokenEnv: "MCPLO_TOOL_GITHUB_TOKEN"}
	d.sem = make(chan struct{}, 1)
	d.sem <- struct{}{}
	t.Cleanup(func() { <-d.sem })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	got := d.describeTool(ctx, describeToolInput{Server: "github", Tool: "search"})
	if got.Error == nil || got.Error.Type != errTypeTimeout || len(exec.executed) != 0 {
		t.Fatalf("describe_tool = %+v; executions = %d, want timeout before sandbox creation", got, len(exec.executed))
	}
}

func TestCredentialedCatalogQueuesPastSingleSlotAdmissionWindow(t *testing.T) {
	d := testDispatcher(executorFunc(func(context.Context, codemode.RunnerSpec) ([]byte, error) {
		return []byte(`{"result":[{"name":"search"}]}`), nil
	}))
	d.sem = make(chan struct{}, 1)
	for i := range d.endpoints {
		d.endpoints[i].Credential = &codemode.BackendCredential{Provider: "backend", TokenEnv: "MCPLO_TOOL_BACKEND"}
	}
	d.sem <- struct{}{}
	timer := time.AfterFunc(maxExecutionSlotWait+100*time.Millisecond, func() { <-d.sem })
	defer timer.Stop()
	ctx, cancel := context.WithTimeout(t.Context(), maxExecutionSlotWait+5*time.Second)
	defer cancel()
	for _, server := range d.listToolsets(ctx).Toolsets[0].Servers {
		if server.Error != "" || len(server.Tools) != 1 || server.Tools[0].Name != "search" {
			t.Errorf("server %q got %+v, want catalog after queued slot is released", server.Name, server)
		}
	}
}

func TestCredentialedDiscoveryRedactsFailureAndDoesNotFallback(t *testing.T) {
	for _, tc := range []struct {
		name, result, want string
		err                error
	}{
		{name: "executor error", err: errors.New("sensitive diagnostic"), want: errTypeBackend},
		{name: "output too large", err: fmt.Errorf("sensitive diagnostic: %w", codemode.ErrOutputTooLarge), want: errTypeOutputTooLarge},
		{name: "backend error", result: `{"error":{"type":"BackendError","message":"sensitive diagnostic"}}`, want: errTypeBackend},
		{name: "timeout", result: `{"error":{"type":"TimeoutError","message":"sensitive diagnostic"}}`, want: errTypeTimeout},
		{name: "unavailable", result: `{"error":{"type":"ToolUnavailable","message":"sensitive diagnostic"}}`, want: "ToolUnavailable"},
		{name: "malformed response", result: "sensitive diagnostic", want: errTypeBackend},
		{name: "missing result", result: `{}`, want: errTypeBackend},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDispatcher(&fakeExecutor{result: []byte(tc.result), err: tc.err})
			d.endpoints[1].Credential = &codemode.BackendCredential{Provider: "github-tools", TokenEnv: "MCPLO_TOOL_GITHUB_TOKEN"}
			d.listBackend = func(context.Context, codemode.Endpoint) ([]backendTool, error) {
				t.Fatal("credentialed discovery fell back to a direct backend connection")
				return nil, nil
			}
			out := d.describeTool(t.Context(), describeToolInput{Server: "github", Tool: "search"})
			if out.Error == nil || out.Error.Type != tc.want || strings.Contains(out.Error.Message, "sensitive diagnostic") {
				t.Fatalf("describe_tool = %+v, want redacted %s", out, tc.want)
			}
		})
	}
}

// TestListToolsetsDegradesOnBackendError proves a server whose catalog cannot be
// fetched is still listed (with its error) rather than dropped or failing the
// whole call.
func TestListToolsetsDegradesOnBackendError(t *testing.T) {
	d := testDispatcher(&fakeExecutor{})
	d.listBackend = func(_ context.Context, ep codemode.Endpoint) ([]backendTool, error) {
		if ep.Server == "github" {
			return nil, errors.New("connection refused")
		}
		return []backendTool{{Name: "pods_list"}}, nil
	}

	servers := d.listToolsets(context.Background()).Toolsets[0].Servers
	if len(servers) != 2 {
		t.Fatalf("servers = %+v; want both listed despite one failing", servers)
	}
	for _, s := range servers {
		switch s.Name {
		case "kubernetes":
			if s.Error != "" || len(s.Tools) != 1 {
				t.Errorf("kubernetes = %+v; want one tool, no error", s)
			}
		case "github":
			if s.Error == "" || len(s.Tools) != 0 {
				t.Errorf("github = %+v; want error and no tools", s)
			}
		}
	}
}

func TestListToolsetsReportsCredentialedCatalogOutputLimit(t *testing.T) {
	d := testDispatcher(&fakeExecutor{err: fmt.Errorf("private runner diagnostic: %w", codemode.ErrOutputTooLarge)})
	d.endpoints[1].Credential = &codemode.BackendCredential{Provider: "github-tools", TokenEnv: "MCPLO_TOOL_GITHUB_TOKEN"}
	d.listBackend = func(context.Context, codemode.Endpoint) ([]backendTool, error) {
		return []backendTool{{Name: "pods_list"}}, nil
	}
	servers := d.listToolsets(t.Context()).Toolsets[0].Servers
	if servers[0].Error != "" || len(servers[0].Tools) != 1 {
		t.Fatalf("unbound catalog = %+v, want successful discovery", servers[0])
	}
	if got := servers[1]; len(got.Tools) != 0 || got.Error != "credentialed discovery exceeds the sandbox output limit" {
		t.Fatalf("bound catalog = %+v, want safe output limit error", got)
	}
}

func TestDescribeTool(t *testing.T) {
	schema := map[string]any{"type": "object"}
	d := testDispatcher(&fakeExecutor{})
	d.listBackend = func(_ context.Context, ep codemode.Endpoint) ([]backendTool, error) {
		return []backendTool{
			{Name: "pods_list", Description: "list pods", InputSchema: schema},
		}, nil
	}

	// Found.
	out := d.describeTool(context.Background(), describeToolInput{Server: "kubernetes", Tool: "pods_list"})
	if out.Error != nil {
		t.Fatalf("unexpected error: %+v", out.Error)
	}
	if out.Description != "list pods" || out.InputSchema == nil {
		t.Errorf("describe = %+v; want description and schema", out)
	}

	// Unknown server -> InvalidRequest (caller error), no backend dial needed.
	out = d.describeTool(context.Background(), describeToolInput{Server: "nope", Tool: "x"})
	if out.Error == nil || out.Error.Type != errTypeInvalid {
		t.Errorf("unknown server: out = %+v; want InvalidRequest", out)
	}

	// Unknown tool on a known server -> InvalidRequest (caller error).
	out = d.describeTool(context.Background(), describeToolInput{Server: "kubernetes", Tool: "missing"})
	if out.Error == nil || out.Error.Type != errTypeInvalid {
		t.Errorf("unknown tool: out = %+v; want InvalidRequest", out)
	}
}

func TestListToolsetsBoundsDirectDiscovery(t *testing.T) {
	d := testDispatcher(&fakeExecutor{})
	d.discoverySem = make(chan struct{}, 2)
	d.endpoints = nil
	for i := range 6 {
		d.endpoints = append(d.endpoints, codemode.Endpoint{Server: fmt.Sprintf("server-%d", i), URL: fmt.Sprintf("http://server-%d.demo.svc/mcp", i)})
	}
	var mu sync.Mutex
	running, peak := 0, 0
	d.listBackend = func(context.Context, codemode.Endpoint) ([]backendTool, error) {
		mu.Lock()
		running++
		peak = max(peak, running)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		return []backendTool{{Name: "tool"}}, nil
	}
	servers := d.listToolsets(t.Context()).Toolsets[0].Servers
	for _, server := range servers {
		if server.Error != "" || len(server.Tools) != 1 {
			t.Fatalf("server %s = %+v, want its catalog", server.Name, server)
		}
	}
	if peak > 2 {
		t.Errorf("concurrent direct discoveries = %d, want at most 2", peak)
	}
}

func TestDirectDiscoveryReportsCancellationWhileQueued(t *testing.T) {
	d := testDispatcher(&fakeExecutor{})
	d.discoverySem = make(chan struct{}, 1)
	d.discoverySem <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := d.backendTools(ctx, d.endpoints[0], "", 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued discovery error = %v, want the caller's cancellation", err)
	}
}

func TestDescribeToolRejectsInvalidNamesBeforeDiscovery(t *testing.T) {
	exec := &fakeExecutor{}
	d := testDispatcher(exec)
	d.endpoints[1].Credential = &codemode.BackendCredential{Provider: "github-tools", TokenEnv: "MCPLO_TOOL_GITHUB_TOKEN"}
	d.listBackend = func(context.Context, codemode.Endpoint) ([]backendTool, error) {
		t.Error("an invalid tool name reached direct discovery")
		return nil, nil
	}
	for _, name := range []string{"", strings.Repeat("a", maxToolNameBytes+1), "pods list", "pods\nlist", "pods\u00e9"} {
		for _, server := range []string{"kubernetes", "github"} {
			out := d.describeTool(t.Context(), describeToolInput{Server: server, Tool: name})
			if out.Error == nil || out.Error.Type != errTypeInvalid || out.Tool != "" {
				t.Errorf("describe_tool(%q, %q) = %+v, want InvalidRequest without the name", server, name, out)
			}
		}
	}
	if len(exec.executed) != 0 {
		t.Errorf("sandbox executions = %d, want none", len(exec.executed))
	}
	if !validToolName(strings.Repeat("a", maxToolNameBytes)) || !validToolName("ns/pods.list_v2-x") {
		t.Error("valid tool names were rejected")
	}
}

// TestTimeoutForCapsBothPaths proves maxTimeout bounds both a caller-supplied
// timeout and the dispatcher default, and that smaller values pass through.
func TestTimeoutForCapsBothPaths(t *testing.T) {
	// Default path is capped when the toolset default exceeds the ceiling.
	d := testDispatcher(&fakeExecutor{})
	d.defaultTimeout = 2 * maxTimeout
	if got := d.timeoutFor(0); got != maxTimeout {
		t.Errorf("default path: timeoutFor(0) = %s; want %s", got, maxTimeout)
	}

	// Caller path is capped too.
	if got := d.timeoutFor(int(2 * maxTimeout / time.Second)); got != maxTimeout {
		t.Errorf("caller path: timeoutFor(over) = %s; want %s", got, maxTimeout)
	}

	// Values within the ceiling pass through unchanged.
	d.defaultTimeout = 60 * time.Second
	if got := d.timeoutFor(0); got != 60*time.Second {
		t.Errorf("default passthrough = %s; want 60s", got)
	}
	if got := d.timeoutFor(30); got != 30*time.Second {
		t.Errorf("caller passthrough = %s; want 30s", got)
	}
}

// TestListToolsetsLive exercises liveBackendTools against a real streamable-HTTP
// MCP backend, proving the discovery path reads tools/list over the wire (not
// just the injected fake).
func TestListToolsetsLive(t *testing.T) {
	backend := newTestMCPBackend(t, "pods_list", "namespaces_list")
	d := &dispatcher{
		toolset:        "ops-toolset",
		executor:       &fakeExecutor{},
		namespace:      "demo",
		defaultTimeout: 60 * time.Second,
		endpoints:      []codemode.Endpoint{{Server: "kubernetes", URL: backend}},
		// listBackend left nil: use the live liveBackendTools path.
	}

	servers := d.listToolsets(context.Background()).Toolsets[0].Servers
	if len(servers) != 1 {
		t.Fatalf("servers = %+v; want one", servers)
	}
	if servers[0].Error != "" {
		t.Fatalf("live discovery failed: %s", servers[0].Error)
	}
	names := map[string]bool{}
	for _, tl := range servers[0].Tools {
		names[tl.Name] = true
	}
	if !names["pods_list"] || !names["namespaces_list"] {
		t.Errorf("tools = %+v; want pods_list and namespaces_list", servers[0].Tools)
	}
}

// newTestMCPBackend starts an in-process streamable-HTTP MCP server exposing the
// named tools (each a no-op) and returns its /mcp endpoint URL.
func newTestMCPBackend(t *testing.T, toolNames ...string) string {
	t.Helper()
	srv := httptest.NewServer(testMCPBackend(toolNames...))
	t.Cleanup(srv.Close)
	return srv.URL
}

func testMCPBackend(toolNames ...string) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		s := mcp.NewServer(&mcp.Implementation{Name: "backend", Version: "v0"}, nil)
		for _, name := range toolNames {
			mcp.AddTool(s, &mcp.Tool{Name: name, Description: name + " tool"},
				func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
					return nil, nil, nil
				})
		}
		return s
	}, nil)
}

func TestLiveBackendToolsCancelsSessionDeleteWithLookup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deleteCanceled := make(chan bool, 1)
	handler := testMCPBackend("pods_list")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			cancel()
			select {
			case <-r.Context().Done():
				deleteCanceled <- true
			case <-time.After(time.Second):
				deleteCanceled <- false
			}
		}
		handler.ServeHTTP(w, r)
	}))
	defer backend.Close()

	tools, err := liveBackendTools(ctx, codemode.Endpoint{URL: backend.URL})
	if err != nil || len(tools) != 1 || tools[0].Name != "pods_list" {
		t.Fatalf("tools = %v, err = %v; want pods_list", tools, err)
	}
	select {
	case canceled := <-deleteCanceled:
		if !canceled {
			t.Fatal("session DELETE outlived the discovery context")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected the SDK to close its session")
	}
}

// TestExecuteCodeOverMCP exercises the full MCP round-trip: a client calls
// execute_code over an in-memory transport and receives the single structured
// result. No controller or API server is involved.
func TestExecuteCodeOverMCP(t *testing.T) {
	d := testDispatcher(executorFunc(func(_ context.Context, spec codemode.RunnerSpec) ([]byte, error) {
		if spec.Code == "return null;" {
			return []byte(`{"result":null}`), nil
		}
		return []byte(`{"result":9007199254740993}`), nil
	}))
	ctx := t.Context()
	clientSession := connectTestDispatcher(t, d)

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "execute_code",
		Arguments: map[string]any{"code": "return 3 + 4;", "toolset": "ops-toolset"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}

	var out executeCodeOutput
	if err := remarshal(res.StructuredContent, &out); err != nil {
		t.Fatalf("decode structured content: %v", err)
	}
	if out.Error != nil {
		t.Fatalf("unexpected error: %+v", out.Error)
	}
	if res.IsError || len(res.Content) != 1 {
		t.Fatalf("expected a successful MCP result, got %+v", res)
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok || text.Text != `{"result":9007199254740993}` {
		t.Fatalf("expected the exact result in the MCP response, got %+v", res.Content)
	}

	res, err = clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "execute_code",
		Arguments: map[string]any{"code": "return null;", "toolset": "ops-toolset"},
	})
	if err != nil {
		t.Fatalf("CallTool with a null result: %v", err)
	}
	var nullResult map[string]json.RawMessage
	if err := remarshal(res.StructuredContent, &nullResult); err != nil {
		t.Fatalf("decode structured null result: %v", err)
	}
	if res.IsError || string(nullResult["result"]) != "null" || len(nullResult) != 1 {
		t.Fatalf(`expected an MCP success with {"result":null}, got %+v`, res)
	}

	res, err = clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "execute_code",
		Arguments: map[string]any{"code": "return 7;", "toolset": "unknown"},
	})
	if err != nil {
		t.Fatalf("CallTool with unknown toolset: %v", err)
	}
	var failed executeCodeOutput
	if err := remarshal(res.StructuredContent, &failed); err != nil {
		t.Fatalf("decode structured error: %v", err)
	}
	if !res.IsError || failed.Error == nil || failed.Error.Type != errTypeInvalid {
		t.Fatalf("expected MCP error with structured InvalidRequest, got %+v and %+v", res, failed)
	}
}

func TestDiscoverToolsOverMCP(t *testing.T) {
	d := testDispatcher(&fakeExecutor{})
	d.listBackend = func(_ context.Context, endpoint codemode.Endpoint) ([]backendTool, error) {
		if endpoint.Server != "kubernetes" {
			return nil, errors.New("backend unavailable")
		}
		return []backendTool{{
			Name:        "pods_list",
			Description: "List pods",
			InputSchema: map[string]any{"type": "object"},
		}}, nil
	}
	ctx := t.Context()
	clientSession := connectTestDispatcher(t, d)

	res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: "list_toolsets"})
	if err != nil {
		t.Fatal(err)
	}
	var list listToolsetsOutput
	if err := remarshal(res.StructuredContent, &list); err != nil {
		t.Fatal(err)
	}
	if res.IsError || len(list.Toolsets) != 1 || list.Toolsets[0].Name != "ops-toolset" {
		t.Fatalf("list_toolsets returned %+v", list)
	}
	servers := list.Toolsets[0].Servers
	if len(servers) != 2 || servers[0].Name != "kubernetes" || len(servers[0].Tools) != 1 ||
		servers[0].Tools[0].Name != "pods_list" || servers[1].Name != "github" || servers[1].Error == "" {
		t.Fatalf("list_toolsets did not expose both catalog results: %+v", servers)
	}

	for _, tc := range []struct {
		server    string
		errorType string
	}{
		{server: "kubernetes"},
		{server: "github", errorType: errTypeBackend},
		{server: "unknown", errorType: errTypeInvalid},
	} {
		res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
			Name:      "describe_tool",
			Arguments: map[string]any{"server": tc.server, "tool": "pods_list"},
		})
		if err != nil {
			t.Fatal(err)
		}
		var description describeToolOutput
		if err := remarshal(res.StructuredContent, &description); err != nil {
			t.Fatal(err)
		}
		if tc.errorType == "" {
			if res.IsError || description.Error != nil || description.Description != "List pods" || description.InputSchema == nil {
				t.Fatalf("describe_tool returned %+v", description)
			}
		} else if !res.IsError || description.Error == nil || description.Error.Type != tc.errorType {
			t.Fatalf("describe_tool returned %+v, want %s", description, tc.errorType)
		}
	}
}

func connectTestDispatcher(t *testing.T, d *dispatcher) *mcp.ClientSession {
	t.Helper()
	ctx := t.Context()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	d.register(server)

	st, ct := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0"}, nil)
	clientSession, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })
	return clientSession
}

// remarshal round-trips an arbitrary value through JSON into target.
func remarshal(v any, target any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, target)
}

// TestListToolsetsQueuesDirectDiscoveryWaves proves a toolset larger than the
// direct discovery limit gets its catalogs from every reachable backend: a
// lookup queued behind the toolset's own earlier waves must not time out
// before it starts.
func TestListToolsetsQueuesDirectDiscoveryWaves(t *testing.T) {
	saved := directDiscoveryTimeout
	directDiscoveryTimeout = 500 * time.Millisecond
	t.Cleanup(func() { directDiscoveryTimeout = saved })
	for _, n := range []int{33, 64} {
		t.Run(fmt.Sprintf("%d servers", n), func(t *testing.T) {
			d := testDispatcher(&fakeExecutor{})
			d.discoverySem = make(chan struct{}, maxConcurrentDiscoveries)
			d.endpoints = nil
			for i := range n {
				d.endpoints = append(d.endpoints, codemode.Endpoint{Server: fmt.Sprintf("server-%d", i), URL: fmt.Sprintf("http://server-%d.demo.svc/mcp", i)})
			}
			d.listBackend = func(ctx context.Context, _ codemode.Endpoint) ([]backendTool, error) {
				// Each lookup takes most of its own budget, so a third wave
				// starts after one lookup timeout has passed.
				select {
				case <-time.After(directDiscoveryTimeout * 3 / 5):
					return []backendTool{{Name: "tool"}}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			servers := d.listToolsets(t.Context()).Toolsets[0].Servers
			if len(servers) != n {
				t.Fatalf("servers = %d, want %d", len(servers), n)
			}
			for _, server := range servers {
				if server.Error != "" || len(server.Tools) != 1 {
					t.Errorf("server %s = %+v, want its catalog", server.Name, server)
				}
			}
		})
	}
}

// TestDescribeToolKeepsShortDirectSlotWait proves describe_tool on an unbound
// server waits for one lookup timeout, not a large toolset's discovery waves,
// and reports a full queue as a timeout.
func TestDescribeToolKeepsShortDirectSlotWait(t *testing.T) {
	saved := directDiscoveryTimeout
	directDiscoveryTimeout = 100 * time.Millisecond
	t.Cleanup(func() { directDiscoveryTimeout = saved })
	d := testDispatcher(&fakeExecutor{})
	for i := range 62 {
		d.endpoints = append(d.endpoints, codemode.Endpoint{Server: fmt.Sprintf("server-%d", i), URL: fmt.Sprintf("http://server-%d.demo.svc/mcp", i)})
	}
	d.discoverySem = make(chan struct{}, 1)
	d.discoverySem <- struct{}{}
	start := time.Now()
	out := d.describeTool(t.Context(), describeToolInput{Server: "kubernetes", Tool: "pods_list"})
	if out.Error == nil || out.Error.Type != errTypeTimeout {
		t.Fatalf("describe_tool = %+v, want a TimeoutError", out)
	}
	if elapsed := time.Since(start); elapsed > 3*directDiscoveryTimeout {
		t.Errorf("describe_tool queued for %v, want about one lookup timeout", elapsed)
	}
}
