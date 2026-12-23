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
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

// Typed error strings mirror the runner's taxonomy. The dispatcher
// produces TimeoutError/BackendError on the execution path and InvalidRequest
// for a caller argument that can never succeed on retry. ScriptError originates
// inside the sandbox; OutputTooLarge is specific to credentialed discovery.
const (
	errTypeTimeout        = "TimeoutError"
	errTypeBackend        = "BackendError"
	errTypeInvalid        = "InvalidRequest"
	errTypeOutputTooLarge = "OutputTooLarge"
)

// maxTimeout caps any execution's time budget - caller-supplied or the toolset
// default - so one execution cannot hold a sandbox indefinitely. It matches the
// MCPToolset spec.timeoutSeconds maximum (3600s), so a validly configured default
// is never silently truncated.
const maxTimeout = codemode.MaxExecutionTimeout

// maxCodeBytes caps the size of a submitted script. The dispatcher rejects a
// larger script before it starts a sandbox, so oversize input never consumes
// sandbox capacity. The OpenShell executor sends the script base64-encoded as
// exec arguments. The gateway joins the exec call into one command string, and
// the sandbox passes that string to "sh -c" as a single argument, which Linux
// limits to 128 KiB. Base64 grows the script by a third, so a 64 KiB script
// leaves room for the decoding program and the endpoint list. The executor
// checks the exact length and rejects a longer command with
// codemode.ErrInputTooLarge. Delivery switches to stdin once the OpenShell Go
// SDK exposes ExecOptions.Stdin (sdk-go PR 105).
const maxCodeBytes = 64 * 1024

// maxConcurrentExecutions bounds how many sandboxes one dispatcher runs at
// once. Each execution provisions a sandbox, so an unbounded burst of
// execute_code calls could exhaust node capacity.
const (
	maxConcurrentExecutions = 10
	maxExecutionSlotWait    = 5 * time.Second
)

// Discovery (list_toolsets / describe_tool) reads each backend catalog.
// backendListTimeout bounds the session and listing work for one backend,
// with a separate startup budget when the lookup uses a sandbox.
const (
	dispatcherClientName    = "mcp-code-mode-dispatcher"
	dispatcherClientVersion = "v0.1.0"
	backendListTimeout      = 15 * time.Second
	// maxConcurrentDiscoveries bounds the direct catalog lookups of unbound
	// backends across all requests, so concurrent list_toolsets calls on a
	// toolset with many servers cannot open an unbounded number of
	// backend sessions.
	maxConcurrentDiscoveries = 16
)

// directDiscoveryTimeout bounds one direct catalog lookup of an unbound
// backend. Variable so tests can shorten it.
var directDiscoveryTimeout = backendListTimeout

// executor runs a script or discovers tools in a fresh sandbox and returns the
// runner's stdout envelope (JSON: {"result":...} or {"error":{...}}). The
// implementation owns the sandbox for the whole call and removes it before
// returning. When ctx expires, Execute returns promptly so the dispatcher can
// surface a timeout rather than hang.
type executor interface {
	Execute(ctx context.Context, spec codemode.RunnerSpec) ([]byte, error)
}

// dispatcher serves the execute_code data plane for exactly one MCPToolset. It
// calls the OpenShell gateway directly, so executions never go through the
// operator.
type dispatcher struct {
	toolset        string
	executor       executor
	namespace      string
	runnerImage    string
	endpoints      []codemode.Endpoint
	defaultTimeout time.Duration
	// startBudget is the time the executor may spend on starting a sandbox
	// before the execution timeout begins. It extends the dispatcher's
	// overall deadline so that a cold start does not consume the timeout.
	startBudget time.Duration

	// listBackend fetches a backend server's tool catalog for discovery. It
	// defaults to liveBackendTools (a real MCP tools/list) and is overridable in
	// tests so discovery can be exercised without a live backend.
	listBackend backendLister

	// sem bounds concurrent sandbox operations (one in-flight sandbox per slot). A nil
	// channel disables the bound (used by unit tests that drive run directly);
	// buildDispatcher installs a buffered channel of maxConcurrentExecutions.
	sem chan struct{}
	// discoverySem bounds the direct discovery of unbound backends. A nil
	// channel disables the bound.
	discoverySem chan struct{}

	// executions tracks running sandbox operations, including the sandbox
	// cleanup, so shutdown can wait for it.
	executions executionTracker
}

// executionTracker counts running sandbox operations. Unlike a WaitGroup, it
// allows an operation to start while shutdown waits.
type executionTracker struct {
	mu      sync.Mutex
	running int
	idle    chan struct{}
}

func (t *executionTracker) start() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running == 0 {
		t.idle = make(chan struct{})
	}
	t.running++
}

func (t *executionTracker) done() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.running--
	if t.running == 0 {
		close(t.idle)
	}
}

// waitForExecutions waits up to timeout for every running sandbox operation
// to return and reports whether they all did.
func (d *dispatcher) waitForExecutions(timeout time.Duration) bool {
	d.executions.mu.Lock()
	idle := d.executions.idle
	running := d.executions.running
	d.executions.mu.Unlock()
	if running == 0 {
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-idle:
		return true
	case <-timer.C:
		return false
	}
}

// backendLister fetches one backend server's tool catalog over MCP.
type backendLister func(ctx context.Context, ep codemode.Endpoint) ([]backendTool, error)

// backendTool carries the full backend input schema for describe_tool.
type backendTool = codemode.BackendTool

// executeCodeInput is the execute_code tool argument shape.
type executeCodeInput struct {
	Code    string `json:"code" jsonschema:"the script to run against the toolset"`
	Toolset string `json:"toolset" jsonschema:"the toolset to run against"`
	Timeout int    `json:"timeout,omitempty" jsonschema:"per-execution time budget in seconds"`
}

// toolError is the typed error body that lets the caller tell failure kinds
// apart.
type toolError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// executeCodeOutput is the single result-or-error envelope returned to the
// caller. It is wire-compatible with the runner's stdout envelope, so a
// sandbox result unmarshals into it directly.
type executeCodeOutput struct {
	Result any        `json:"result,omitempty"`
	Error  *toolError `json:"error,omitempty"`
}

// listToolsetsOutput is the list_toolsets result.
type listToolsetsOutput struct {
	Toolsets []toolsetInfo `json:"toolsets"`
}

type toolsetInfo struct {
	Name    string       `json:"name"`
	Servers []serverInfo `json:"servers"`
}

// serverInfo describes one backend MCP server and the tools it exposes. Tools is
// populated live from the backend's own tools/list so an agent can discover what
// to call without the tool list being hand-fed into its prompt (progressive
// disclosure). Error is set, and Tools left empty, when the catalog could not be
// fetched; the server is still listed so the agent knows it exists.
type serverInfo struct {
	Name  string     `json:"name"`
	Tools []toolInfo `json:"tools,omitempty"`
	Error string     `json:"error,omitempty"`
}

// toolInfo is the discovery-level view of a backend tool: enough to choose it,
// not its full schema. Call describe_tool for the input schema.
type toolInfo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// describeToolInput is the describe_tool tool argument shape.
type describeToolInput struct {
	Server string `json:"server" jsonschema:"the backend server that owns the tool"`
	Tool   string `json:"tool" jsonschema:"the tool to describe"`
}

// describeToolOutput returns a single backend tool's full definition, including
// its input schema, so the agent can construct a correct tools.call(...).
type describeToolOutput struct {
	Server      string     `json:"server"`
	Tool        string     `json:"tool"`
	Description string     `json:"description,omitempty"`
	InputSchema any        `json:"inputSchema,omitempty"`
	Error       *toolError `json:"error,omitempty"`
}

// run executes a script against the dispatcher's toolset and returns the single
// result-or-error envelope.
func (d *dispatcher) run(ctx context.Context, in executeCodeInput) executeCodeOutput {
	if in.Toolset != d.toolset {
		// A wrong toolset name is a caller error, not a backend failure: retrying
		// the same request can never succeed.
		return invalidOutput("unknown toolset %q (this endpoint serves %q)", in.Toolset, d.toolset)
	}

	if len(in.Code) > maxCodeBytes {
		return invalidOutput("code is %d bytes, which exceeds the limit of %d bytes", len(in.Code), maxCodeBytes)
	}

	spec := codemode.RunnerSpec{
		Namespace:        d.namespace,
		Toolset:          d.toolset,
		RunnerImage:      d.runnerImage,
		AllowedEndpoints: d.endpoints,
		Code:             in.Code,
		Timeout:          d.timeoutFor(in.Timeout),
	}
	raw, err := d.executeInSandbox(ctx, spec, min(spec.Timeout, maxExecutionSlotWait))
	if err != nil {
		if errors.Is(err, errExecutionSlotTimeout) {
			return timeoutOutput(errExecutionSlotTimeout.Error())
		}
		if errors.Is(err, codemode.ErrExecutionTimeout) {
			return timeoutOutput("execution exceeded the time budget")
		}
		if errors.Is(err, codemode.ErrInputTooLarge) {
			return invalidOutput("%v", err)
		}
		return backendOutput("executing code: %v", err)
	}

	// Retain the runner's JSON value, including exact numbers and explicit null.
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *toolError      `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return backendOutput("decoding sandbox result: %v", err)
	}
	// A "result" key decodes to a non-nil RawMessage even when its value is
	// null, so a script that returns null still succeeds. An envelope without
	// either key, such as {} or null, or an error without a type is a runner
	// failure.
	if envelope.Result == nil && envelope.Error == nil {
		return backendOutput("sandbox returned neither a result nor an error")
	}
	if envelope.Error != nil && envelope.Error.Type == "" {
		return backendOutput("sandbox returned an error without a type")
	}
	out := executeCodeOutput{Error: envelope.Error}
	if envelope.Result != nil {
		out.Result = envelope.Result
	}
	return out
}

var errExecutionSlotTimeout = errors.New("timed out waiting for an execution slot")

// executeInSandbox applies the same sandbox capacity and time budgets to
// scripts and credentialed discovery.
func (d *dispatcher) executeInSandbox(ctx context.Context, spec codemode.RunnerSpec, slotWait time.Duration) ([]byte, error) {
	// Track the operation before it waits for a slot. A request still queued
	// when shutdown interrupts the drain can otherwise take a slot after
	// waitForExecutions saw no running operation, and run while the executor
	// closes.
	d.executions.start()
	defer d.executions.done()
	if d.sem != nil {
		waitCtx, cancel := context.WithTimeout(ctx, slotWait)
		select {
		case d.sem <- struct{}{}:
		case <-waitCtx.Done():
			cancel()
			return nil, errExecutionSlotTimeout
		}
		cancel()
		defer func() { <-d.sem }()
	}

	// Start and cleanup are budgeted separately from execution inside the guest.
	ctx, cancel := context.WithTimeout(ctx, d.sandboxBudget(spec.Timeout))
	defer cancel()
	raw, err := d.executor.Execute(ctx, spec)
	if errors.Is(err, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, codemode.ErrExecutionTimeout
	}
	return raw, err
}

func (d *dispatcher) sandboxBudget(execution time.Duration) time.Duration {
	return d.startBudget + execution + 30*time.Second
}

// timeoutFor resolves the effective timeout: a positive caller value else the
// dispatcher default, in both cases clamped to maxTimeout so no execution can
// hold a sandbox beyond the hard ceiling.
func (d *dispatcher) timeoutFor(seconds int) time.Duration {
	t := d.defaultTimeout
	if seconds > 0 {
		if seconds > int(maxTimeout/time.Second) {
			return maxTimeout
		}
		t = time.Duration(seconds) * time.Second
	}
	if t > maxTimeout {
		return maxTimeout
	}
	return t
}

// listToolsets reports the single toolset this dispatcher serves together
// with each backend server's tool names and descriptions, discovered live from
// the backends' own tools/list. This gives the agent progressive disclosure: it
// can see what it can call without the tool list being hand-fed into its prompt.
// Authorization is coarse. Any caller that can reach this dispatcher may use
// its toolset.
func (d *dispatcher) listToolsets(ctx context.Context) listToolsetsOutput {
	// Budget credentialed backends in waves so requests larger than the
	// sandbox limit can queue behind their own running lookups.
	budget := maxExecutionSlotWait
	if capacity := cap(d.sem); capacity > 0 {
		bound := 0
		for _, ep := range d.endpoints {
			if ep.Credential != nil {
				bound++
			}
		}
		waves := (bound + capacity - 1) / capacity
		if waves > 1 {
			// Include the executor's detached sandbox deletion budget.
			budget = min(maxTimeout, budget+time.Duration(waves)*(d.sandboxBudget(backendListTimeout)+30*time.Second))
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, budget)
			defer cancel()
		}
	}
	// Dial the backends concurrently: the lookups are independent and each is
	// bounded, and credentialed requests share the sandbox concurrency limit.
	// Each goroutine writes its own slice index, preserving endpoint order.
	directWait := d.directDiscoverySlotWait()
	servers := make([]serverInfo, len(d.endpoints))
	var wg sync.WaitGroup
	for i, ep := range d.endpoints {
		wg.Add(1)
		go func(i int, ep codemode.Endpoint) {
			defer wg.Done()
			si := serverInfo{Name: ep.Server}
			slotWait := directWait
			if ep.Credential != nil {
				slotWait = budget
			}
			tools, err := d.backendTools(ctx, ep, "", slotWait)
			if err != nil {
				// Degrade gracefully: list the server so the agent knows it exists,
				// but surface why its catalog is unavailable.
				si.Error = err.Error()
			} else {
				si.Tools = make([]toolInfo, 0, len(tools))
				for _, t := range tools {
					si.Tools = append(si.Tools, toolInfo{Name: t.Name, Description: t.Description})
				}
			}
			servers[i] = si
		}(i, ep)
	}
	wg.Wait()
	return listToolsetsOutput{Toolsets: []toolsetInfo{{Name: d.toolset, Servers: servers}}}
}

// describeTool returns a single backend tool's full definition (description plus
// input schema) so the agent can build a correct tools.call(...). The server
// must belong to this dispatcher's toolset.
func (d *dispatcher) describeTool(ctx context.Context, in describeToolInput) describeToolOutput {
	out := describeToolOutput{Server: in.Server, Tool: in.Tool}
	if !validToolName(in.Tool) {
		// Reject the name before discovery spends a backend call or a
		// sandbox slot, and do not echo an unbounded value back.
		out.Tool = ""
		out.Error = &toolError{Type: errTypeInvalid, Message: fmt.Sprintf(
			"tool name must be 1 to %d printable ASCII characters without spaces", maxToolNameBytes)}
		return out
	}

	ep, found := d.endpointFor(in.Server)
	if !found {
		// Caller named a server outside this toolset: a request error, not a
		// backend failure.
		out.Error = &toolError{Type: errTypeInvalid, Message: fmt.Sprintf("unknown server %q in toolset %q", in.Server, d.toolset)}
		return out
	}

	slotWait := directDiscoveryTimeout
	if ep.Credential != nil {
		slotWait = maxExecutionSlotWait
	}
	tools, err := d.backendTools(ctx, ep, in.Tool, slotWait)
	if err != nil {
		kind := errTypeBackend
		if failure, ok := errors.AsType[*discoveryFailure](err); ok {
			kind = failure.kind
		}
		out.Error = &toolError{Type: kind, Message: fmt.Sprintf("listing tools on %q: %v", in.Server, err)}
		return out
	}
	for _, t := range tools {
		if t.Name == in.Tool {
			out.Description = t.Description
			out.InputSchema = t.InputSchema
			return out
		}
	}
	// The server was reachable but has no such tool: a caller request error.
	out.Error = &toolError{Type: errTypeInvalid, Message: fmt.Sprintf("tool %q not found on server %q", in.Tool, in.Server)}
	return out
}

// maxToolNameBytes is the tool name length limit of the MCP specification.
const maxToolNameBytes = 128

// validToolName bounds a describe_tool name. The MCP specification limits
// tool names to letters, digits, '_', '-', and '.', but backends are not
// required to follow it, so any printable ASCII character except a space is
// accepted.
func validToolName(name string) bool {
	if name == "" || len(name) > maxToolNameBytes {
		return false
	}
	for i := range len(name) {
		if name[i] <= ' ' || name[i] > '~' {
			return false
		}
	}
	return true
}

// endpointFor returns the allow-listed endpoint for a server name.
func (d *dispatcher) endpointFor(server string) (codemode.Endpoint, bool) {
	for _, ep := range d.endpoints {
		if ep.Server == server {
			return ep, true
		}
	}
	return codemode.Endpoint{}, false
}

// backendTools fetches one backend server's tool catalog, applying the per-lookup
// timeout and falling back to the live MCP lister when none is injected.
// slotWait bounds the wait for a sandbox slot or, for an unbound backend, a
// discovery slot.
func (d *dispatcher) backendTools(ctx context.Context, ep codemode.Endpoint, tool string, slotWait time.Duration) ([]backendTool, error) {
	if ep.Credential != nil {
		return d.discoverInSandbox(ctx, ep, tool, slotWait)
	}
	lister := d.listBackend
	if lister == nil {
		lister = liveBackendTools
	}
	if d.discoverySem != nil {
		// Queueing for a slot has its own bound, so it does not consume
		// the listing budget of the backend.
		waitCtx, cancelWait := context.WithTimeout(ctx, slotWait)
		select {
		case d.discoverySem <- struct{}{}:
			cancelWait()
			defer func() { <-d.discoverySem }()
		case <-waitCtx.Done():
			cancelWait()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, &discoveryFailure{errTypeTimeout, "timed out waiting for a discovery slot"}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, directDiscoveryTimeout)
	defer cancel()
	return lister(ctx, ep)
}

// directDiscoverySlotWait bounds how long a list_toolsets lookup of an
// unbound backend queues for a discovery slot. A toolset with more unbound
// backends than slots discovers them in waves, so the wait covers one lookup
// timeout per wave and the request's last wave can still start: at most four
// waves for the 64-server toolset limit, plus the lookup's own timeout once
// it holds a slot. The slots are shared by all requests, so concurrent
// requests that fill the slots beyond one toolset's waves can still time
// out queued lookups.
func (d *dispatcher) directDiscoverySlotWait() time.Duration {
	direct := 0
	for _, ep := range d.endpoints {
		if ep.Credential == nil {
			direct++
		}
	}
	slots := max(1, cap(d.discoverySem))
	waves := max(1, (direct+slots-1)/slots)
	return time.Duration(waves) * directDiscoveryTimeout
}

// discoveryFailure carries only a stable error category and a dispatcher-owned
// message. A protected backend or the sandbox can return sensitive error text.
type discoveryFailure struct {
	kind    string
	message string
}

func (e *discoveryFailure) Error() string { return e.message }

func (d *dispatcher) discoverInSandbox(ctx context.Context, ep codemode.Endpoint, tool string, slotWait time.Duration) ([]backendTool, error) {
	raw, err := d.executeInSandbox(ctx, codemode.RunnerSpec{
		Namespace:        d.namespace,
		Toolset:          d.toolset,
		RunnerImage:      d.runnerImage,
		AllowedEndpoints: []codemode.Endpoint{ep},
		DiscoverTools:    true,
		DiscoverTool:     tool,
		Timeout:          backendListTimeout,
	}, slotWait)
	switch {
	case errors.Is(err, errExecutionSlotTimeout):
		return nil, &discoveryFailure{errTypeTimeout, errExecutionSlotTimeout.Error()}
	case errors.Is(err, codemode.ErrExecutionTimeout) || errors.Is(err, context.DeadlineExceeded):
		return nil, &discoveryFailure{errTypeTimeout, "credentialed discovery timed out"}
	case errors.Is(err, codemode.ErrInputTooLarge):
		return nil, &discoveryFailure{errTypeInvalid, "credentialed discovery exceeds the sandbox input limit"}
	case errors.Is(err, codemode.ErrOutputTooLarge):
		return nil, &discoveryFailure{errTypeOutputTooLarge, "credentialed discovery exceeds the sandbox output limit"}
	case err != nil:
		return nil, &discoveryFailure{errTypeBackend, "credentialed discovery could not run in OpenShell"}
	}

	var out struct {
		Result []backendTool `json:"result"`
		Error  *toolError    `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &discoveryFailure{errTypeBackend, "invalid response from credentialed discovery"}
	}
	if out.Error != nil {
		switch out.Error.Type {
		case errTypeTimeout:
			return nil, &discoveryFailure{errTypeTimeout, "credentialed discovery timed out"}
		case "ToolUnavailable":
			return nil, &discoveryFailure{"ToolUnavailable", "credentialed backend unavailable"}
		default:
			return nil, &discoveryFailure{errTypeBackend, "credentialed backend discovery failed"}
		}
	}
	if out.Result == nil {
		return nil, &discoveryFailure{errTypeBackend, "credentialed discovery omitted the tool catalog"}
	}
	return out.Result, nil
}

// liveBackendTools connects directly to an unauthenticated backend and returns
// its tools/list.
func liveBackendTools(ctx context.Context, ep codemode.Endpoint) ([]backendTool, error) {
	httpClient, err := codemode.EndpointHTTPClient(ep, directDiscoveryTimeout)
	if err != nil {
		return nil, err
	}
	defer httpClient.CloseIdleConnections()
	discoveryClient := *httpClient
	discoveryClient.Transport = discoveryTransport{lookup: ctx, base: httpClient.Transport}
	client := mcp.NewClient(&mcp.Implementation{Name: dispatcherClientName, Version: dispatcherClientVersion}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             ep.URL,
		HTTPClient:           &discoveryClient,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = session.Close() }()

	// Use the SDK's Tools iterator, which follows the tools/list cursor across
	// pages. A plain ListTools returns only the first page, so a backend that
	// paginates its catalog would hide its later tools from discovery.
	var tools []backendTool
	for t, err := range session.Tools(ctx, nil) {
		if err != nil {
			return nil, err
		}
		tools = append(tools, backendTool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	return tools, nil
}

// The SDK sends session DELETEs on its own context. Keep that cleanup within
// both its request budget and the lifetime of the lookup.
type discoveryTransport struct {
	lookup context.Context
	base   http.RoundTripper
}

func (t discoveryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodDelete {
		return t.base.RoundTrip(req)
	}
	ctx, cancel := context.WithCancel(req.Context())
	stop := context.AfterFunc(t.lookup, cancel)
	finish := func() {
		stop()
		cancel()
	}
	if t.lookup.Err() != nil {
		cancel()
	}
	res, err := t.base.RoundTrip(req.WithContext(ctx))
	if err != nil {
		finish()
		return nil, err
	}
	res.Body = &discoveryCloseBody{ReadCloser: res.Body, finish: finish}
	return res, nil
}

type discoveryCloseBody struct {
	io.ReadCloser
	finish func()
}

func (b *discoveryCloseBody) Close() error {
	defer b.finish()
	return b.ReadCloser.Close()
}

// register wires the dispatcher's tools onto an MCP server.
func (d *dispatcher) register(s *mcp.Server) {
	mcp.AddTool(s, &mcp.Tool{
		Name: "execute_code",
		Description: "Run a script inside an isolated sandbox against a toolset and return only " +
			"its final value. Composing several tool calls in one script keeps the " +
			"intermediate data in the sandbox, so only the result you return comes back. " +
			"The runtime is ES5.1 (goja): write synchronous code with var and a top-level " +
			"return. There is no async/await, no require, and no npm. Call another MCP tool " +
			"with tools.call(server, tool, args); it returns the result synchronously, so " +
			"assign it to a variable and use it directly. Discover the servers and tools you " +
			"can call with list_toolsets, and a tool's input schema with describe_tool.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in executeCodeInput) (*mcp.CallToolResult, executeCodeOutput, error) {
		out := d.run(ctx, in)
		if out.Error != nil {
			return errorToolResult(out), out, nil
		}
		return nil, out, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "list_toolsets",
		Description: "List the toolsets this endpoint can run code against, including each " +
			"server's available tools (name and description) for use in execute_code. " +
			"Call describe_tool for a specific tool's input schema.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, listToolsetsOutput, error) {
		return nil, d.listToolsets(ctx), nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "describe_tool",
		Description: "Return a backend tool's full definition - description and JSON input " +
			"schema - so you can build a correct tools.call(server, tool, args) in " +
			"execute_code. Use list_toolsets first to find server and tool names.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in describeToolInput) (*mcp.CallToolResult, describeToolOutput, error) {
		out := d.describeTool(ctx, in)
		if out.Error != nil {
			return errorToolResult(out), out, nil
		}
		return nil, out, nil
	})
}

// errorToolResult marks a tool result as an error and still returns the typed
// error body to the caller. The MCP SDK drops the typed output of an error
// result, so the dispatcher sets the structured and text content itself.
func errorToolResult(out any) *mcp.CallToolResult {
	body, err := json.Marshal(out)
	if err != nil {
		return &mcp.CallToolResult{IsError: true}
	}
	return &mcp.CallToolResult{
		IsError:           true,
		StructuredContent: json.RawMessage(body),
		Content:           []mcp.Content{&mcp.TextContent{Text: string(body)}},
	}
}

func backendOutput(format string, a ...any) executeCodeOutput {
	return executeCodeOutput{Error: &toolError{Type: errTypeBackend, Message: fmt.Sprintf(format, a...)}}
}

func invalidOutput(format string, a ...any) executeCodeOutput {
	return executeCodeOutput{Error: &toolError{Type: errTypeInvalid, Message: fmt.Sprintf(format, a...)}}
}

func timeoutOutput(msg string) executeCodeOutput {
	return executeCodeOutput{Error: &toolError{Type: errTypeTimeout, Message: msg}}
}
