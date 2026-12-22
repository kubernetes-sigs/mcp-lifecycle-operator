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
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

type pingOut struct {
	Pong bool `json:"pong"`
}

// newTestMCPServer starts an in-process MCP server over HTTP exposing a "ping"
// tool (structured success), a "boom" tool (tool-level error), and a "slow" tool
// that blocks until the test ends. It records the Authorization header of the
// most recent request so bearer-token propagation can be asserted.
func newTestMCPServer(t *testing.T) (url string, lastAuth func() string) {
	t.Helper()

	release := make(chan struct{})
	handler := newTestMCPHandler(release)

	var mu sync.Mutex
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = r.Header.Get("Authorization")
		mu.Unlock()
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	// Cleanups run last-in first-out, so blocked "slow" calls return before
	// srv.Close waits for active connections.
	t.Cleanup(func() { close(release) })

	return srv.URL, func() string {
		mu.Lock()
		defer mu.Unlock()
		return auth
	}
}

// newTestMCPHandler returns a fresh streamable HTTP handler with its own session
// table, so swapping it in simulates a backend restart. The "slow" tool blocks
// until release is closed.
func newTestMCPHandler(release <-chan struct{}) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		s := mcp.NewServer(&mcp.Implementation{Name: "test-backend", Version: "v0"}, nil)
		mcp.AddTool(s, &mcp.Tool{Name: "ping"},
			func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, pingOut, error) {
				return nil, pingOut{Pong: true}, nil
			})
		mcp.AddTool(s, &mcp.Tool{Name: "boom"},
			func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
				return &mcp.CallToolResult{
					IsError: true,
					Content: []mcp.Content{&mcp.TextContent{Text: "backend says no"}},
				}, nil, nil
			})
		mcp.AddTool(s, &mcp.Tool{Name: "slow"},
			func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
				<-release
				return nil, nil, nil
			})
		return s
	}, nil)
}

func TestMCPToolCallerCallSuccess(t *testing.T) {
	url, lastAuth := newTestMCPServer(t)

	caller := newMCPToolCaller([]codemode.Endpoint{{Server: "backend", URL: url}})
	defer caller.closeAll()

	res, err := caller.Call(context.Background(), "backend", "ping", map[string]any{})
	if err != nil {
		t.Fatalf("Call: %v", err)
	}
	out, ok := res.(map[string]any)
	if !ok {
		t.Fatalf("result type = %T; want structured object", res)
	}
	if out["pong"] != true {
		t.Errorf("result = %v; want pong=true", out)
	}
	if got := lastAuth(); got != "" {
		t.Errorf("Authorization = %q; want no header from the runner", got)
	}
}

func TestMCPToolCallerTrustsEndpointCA(t *testing.T) {
	server := httptest.NewTLSServer(newTestMCPHandler(nil))
	t.Cleanup(server.Close)
	bundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	caller := newMCPToolCaller([]codemode.Endpoint{{
		Server: "backend", URL: server.URL, CABundle: string(bundle),
	}})
	t.Cleanup(caller.closeAll)

	result, err := caller.Call(t.Context(), "backend", "ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	out, ok := result.(map[string]any)
	if !ok || out["pong"] != true {
		t.Fatalf("got %v, want pong=true", result)
	}
}

func TestMCPToolCallerToolErrorIsScriptError(t *testing.T) {
	url, _ := newTestMCPServer(t)

	caller := newMCPToolCaller([]codemode.Endpoint{{Server: "backend", URL: url}})
	defer caller.closeAll()

	_, err := caller.Call(context.Background(), "backend", "boom", map[string]any{})
	var re *RunnerError
	if !errors.As(err, &re) || re.Type != ErrorTypeScript {
		t.Fatalf("err = %v; want ScriptError", err)
	}
}

func TestMCPToolCallerUnknownServerIsBackendError(t *testing.T) {
	caller := newMCPToolCaller([]codemode.Endpoint{{Server: "backend", URL: "http://unused"}})
	defer caller.closeAll()

	_, err := caller.Call(context.Background(), "not-in-allow-list", "ping", map[string]any{})
	var re *RunnerError
	if !errors.As(err, &re) || re.Type != ErrorTypeBackend {
		t.Fatalf("err = %v; want BackendError", err)
	}
}

func TestMCPToolCallerCloseAllIdempotent(t *testing.T) {
	url, _ := newTestMCPServer(t)
	caller := newMCPToolCaller([]codemode.Endpoint{{Server: "backend", URL: url}})

	if _, err := caller.Call(context.Background(), "backend", "ping", map[string]any{}); err != nil {
		t.Fatalf("Call: %v", err)
	}
	caller.closeAll()
	caller.closeAll() // second call must not panic on an already-closed session set
}

func TestMCPToolCallerClosesSessionsTogether(t *testing.T) {
	deletes := make(chan struct{}, 2)
	release := make(chan struct{})
	handler := newTestMCPHandler(nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes <- struct{}{}
			<-release
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)

	caller := newMCPToolCaller([]codemode.Endpoint{
		{Server: "first", URL: srv.URL},
		{Server: "second", URL: srv.URL},
	})
	for _, name := range []string{"first", "second"} {
		if _, err := caller.Call(t.Context(), name, "ping", nil); err != nil {
			t.Fatalf("Call %s: %v", name, err)
		}
	}

	closed := make(chan struct{})
	go func() {
		caller.closeAll()
		close(closed)
	}()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for range 2 {
		select {
		case <-deletes:
		case <-timeout.C:
			t.Fatal("expected both session deletions to start before either completes")
		}
	}
	unblock()
	select {
	case <-closed:
	case <-timeout.C:
		t.Fatal("session cleanup did not finish")
	}
}

// newSlowToolCaller returns a caller for a test server whose "slow" tool blocks
// until the test ends. The server keeps a session busy while a "slow" call is
// blocked, so the caller closes its sessions only after the server has shut down.
func newSlowToolCaller(t *testing.T) *mcpToolCaller {
	t.Helper()
	var caller *mcpToolCaller
	// Registered first, so it runs after the server cleanups.
	t.Cleanup(func() { caller.closeAll() })
	url, _ := newTestMCPServer(t)
	caller = newMCPToolCaller([]codemode.Endpoint{{Server: "backend", URL: url}})
	return caller
}

// A deadline that expires during a tool call must surface as TimeoutError. A
// ToolUnavailable would let the script catch it and return a result that races
// the timeout.
func TestMCPToolCallerDeadlineIsTimeoutError(t *testing.T) {
	caller := newSlowToolCaller(t)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := caller.Call(ctx, "backend", "slow", map[string]any{})
	var re *RunnerError
	if !errors.As(err, &re) || re.Type != ErrorTypeTimeout {
		t.Fatalf("err = %v; want TimeoutError", err)
	}
}

func TestMCPToolCallerCancelIsBackendError(t *testing.T) {
	caller := newSlowToolCaller(t)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	_, err := caller.Call(ctx, "backend", "slow", map[string]any{})
	var re *RunnerError
	if !errors.As(err, &re) || re.Type != ErrorTypeBackend {
		t.Fatalf("err = %v; want BackendError", err)
	}
}

// A script that catches a cancellation during a tool call must not turn it into
// a successful result.
func TestEngineCancelDuringToolCallIsFatal(t *testing.T) {
	caller := newSlowToolCaller(t)

	e, err := newEngine(caller, []string{"backend"})
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	res, err := e.Run(ctx, `try { tools.backend.slow(); } catch (e) { return 'caught'; }`)
	var re *RunnerError
	if !errors.As(err, &re) || re.Type != ErrorTypeBackend {
		t.Fatalf("Run = (%v, %v); want BackendError", res, err)
	}
}

func TestEngineDeadlineDuringToolCallIsTimeoutError(t *testing.T) {
	caller := newSlowToolCaller(t)

	res, err := runEngine(t, caller, []string{"backend"},
		`try { tools.backend.slow(); } catch (e) { return e.name; }`, 200*time.Millisecond)
	var re *RunnerError
	if !errors.As(err, &re) || re.Type != ErrorTypeTimeout {
		t.Fatalf("Run = (%v, %v); want TimeoutError", res, err)
	}
}

// After a backend restart the cached session is gone on the server. The failed
// call must drop the cached session so that a retry reconnects and succeeds.
func TestMCPToolCallerRetryAfterSessionLossReconnects(t *testing.T) {
	var handler atomic.Pointer[http.Handler]
	h := newTestMCPHandler(nil)
	handler.Store(&h)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(*handler.Load()).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	caller := newMCPToolCaller([]codemode.Endpoint{{Server: "backend", URL: srv.URL}})
	defer caller.closeAll()

	if _, err := caller.Call(context.Background(), "backend", "ping", map[string]any{}); err != nil {
		t.Fatalf("first Call: %v", err)
	}

	restarted := newTestMCPHandler(nil)
	handler.Store(&restarted)

	_, err := caller.Call(context.Background(), "backend", "ping", map[string]any{})
	var re *RunnerError
	if !errors.As(err, &re) || re.Type != ErrorTypeToolUnavailable {
		t.Fatalf("Call after restart: err = %v; want ToolUnavailable", err)
	}

	res, err := caller.Call(context.Background(), "backend", "ping", map[string]any{})
	if err != nil {
		t.Fatalf("retry Call: %v", err)
	}
	if out, ok := res.(map[string]any); !ok || out["pong"] != true {
		t.Errorf("retry result = %v; want pong=true", res)
	}
}

func TestEngineCanCatchBackendServiceUnavailable(t *testing.T) {
	handler := newTestMCPHandler(nil)
	var unavailable atomic.Bool
	var rejectedCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if unavailable.Load() && r.Method == http.MethodPost {
			rejectedCalls.Add(1)
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	caller := newMCPToolCaller([]codemode.Endpoint{{Server: "backend", URL: srv.URL}})
	t.Cleanup(caller.closeAll)
	warmCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := caller.Call(warmCtx, "backend", "ping", nil); err != nil {
		t.Fatalf("initial call: %v", err)
	}
	unavailable.Store(true)

	result, err := runEngine(t, caller, []string{"backend"},
		`try { tools.backend.ping(); } catch (e) { return e.name; }`, time.Second)
	if err != nil || result != "ToolUnavailable" {
		t.Fatalf("Run = (%v, %v); want a catchable ToolUnavailable", result, err)
	}
	if got := rejectedCalls.Load(); got != 1 {
		t.Errorf("backend received %d calls while unavailable; want one attempt", got)
	}
}

// Dropping a session after a transport failure must not make the failed call
// wait for the SDK's session DELETE, which has its own timeout of several
// seconds.
func TestMCPToolCallerDropSessionDoesNotBlock(t *testing.T) {
	handler := newTestMCPHandler(nil)
	var failPost atomic.Bool
	release := make(chan struct{})
	deleteStarted := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case failPost.Load() && r.Method == http.MethodPost:
			// Drop the connection so the call fails with a transport error.
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		case failPost.Load() && r.Method == http.MethodDelete:
			close(deleteStarted)
			<-release
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	// Cleanups run last-in first-out, so the blocked DELETE returns before
	// srv.Close waits for active connections.
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)

	caller := newMCPToolCaller([]codemode.Endpoint{{Server: "backend", URL: srv.URL}})
	defer func() {
		unblock()
		caller.closeAll()
	}()

	if _, err := caller.Call(context.Background(), "backend", "ping", map[string]any{}); err != nil {
		t.Fatalf("first Call: %v", err)
	}

	failPost.Store(true)
	start := time.Now()
	_, err := caller.Call(context.Background(), "backend", "ping", map[string]any{})
	elapsed := time.Since(start)
	var re *RunnerError
	if !errors.As(err, &re) || re.Type != ErrorTypeToolUnavailable {
		t.Fatalf("err = %v; want ToolUnavailable", err)
	}
	if elapsed > time.Second {
		t.Errorf("failed Call took %v; want it to return without waiting for the session DELETE", elapsed)
	}

	select {
	case <-deleteStarted:
	case <-time.After(time.Second):
		t.Fatal("expected evicted session DELETE")
	}
	closed := make(chan struct{})
	go func() {
		caller.closeAll()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("shutdown returned before evicted session DELETE finished")
	case <-time.After(50 * time.Millisecond):
	}
	unblock()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not finish after releasing DELETE")
	}
}

func TestDecodeResult(t *testing.T) {
	cases := []struct {
		name string
		res  *mcp.CallToolResult
		want any
	}{
		{
			name: "structured content preferred",
			res:  &mcp.CallToolResult{StructuredContent: map[string]any{"a": float64(1)}},
			want: map[string]any{"a": float64(1)},
		},
		{
			name: "structured null takes precedence",
			res: &mcp.CallToolResult{
				StructuredContent: json.RawMessage("null"),
				Content:           []mcp.Content{&mcp.TextContent{Text: "fallback"}},
			},
			want: nil,
		},
		{
			name: "json text is parsed",
			res:  &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"b":2}`}}},
			want: map[string]any{"b": float64(2)},
		},
		{
			name: "non-json text returned raw",
			res:  &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "hello"}}},
			want: "hello",
		},
		{
			name: "empty content is nil",
			res:  &mcp.CallToolResult{},
			want: nil,
		},
		{
			name: "text blocks are joined before parsing",
			res: &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.TextContent{Text: "1"}, &mcp.TextContent{Text: "2"},
			}},
			want: float64(12),
		},
		{
			name: "image-only content is nil",
			res:  &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: []byte("example")}}},
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := decodeResult(tc.res)
			if m, ok := tc.want.(map[string]any); ok {
				gm, ok := got.(map[string]any)
				if !ok {
					t.Fatalf("got %T; want map", got)
				}
				for k, v := range m {
					if gm[k] != v {
						t.Errorf("key %q = %v; want %v", k, gm[k], v)
					}
				}
				return
			}
			if got != tc.want {
				t.Errorf("decodeResult = %v; want %v", got, tc.want)
			}
		})
	}
}

func TestContentText(t *testing.T) {
	content := []mcp.Content{
		&mcp.TextContent{Text: "foo"},
		&mcp.ImageContent{Data: []byte("ignored")},
		&mcp.TextContent{Text: "bar"},
	}
	if got := contentText(content); got != "foobar" {
		t.Errorf("contentText = %q; want %q", got, "foobar")
	}
	if got := contentText(nil); got != "" {
		t.Errorf("contentText(nil) = %q; want empty", got)
	}
}

func TestStructuredAndTextResultNumbersInJavaScript(t *testing.T) {
	toolResults := map[string]any{
		"structured": decodeResult(&mcp.CallToolResult{StructuredContent: map[string]any{
			"count": json.Number("3"), "items": []any{json.Number("2.5")},
		}}),
		"text": decodeResult(&mcp.CallToolResult{Content: []mcp.Content{
			&mcp.TextContent{Text: `{"count":3,"items":[2.5]}`},
		}}),
	}
	caller := &fakeCaller{results: toolResults}
	result, err := runEngine(t, caller, []string{"backend"}, `
		var structured = tools.call("backend", "structured");
		var text = tools.call("backend", "text");
		return structured.count === 3 && structured.count === text.count &&
			structured.items[0] === 2.5 && structured.items[0] === text.items[0];`, time.Second)
	if err != nil || result != true {
		t.Fatalf("result = %v, error = %v; want true", result, err)
	}
}

func TestOmittedToolArgumentsAreAnEmptyObjectOnTheWire(t *testing.T) {
	handler := newTestMCPHandler(nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "read request", http.StatusBadRequest)
				return
			}
			var request struct {
				Method string
				Params struct{ Arguments json.RawMessage }
			}
			if err := json.Unmarshal(body, &request); err != nil {
				http.Error(w, "decode request", http.StatusBadRequest)
				return
			}
			if request.Method == "tools/call" && string(request.Params.Arguments) != "{}" {
				t.Errorf("wire arguments = %q; want empty object", request.Params.Arguments)
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	caller := newMCPToolCaller([]codemode.Endpoint{{Server: "backend", URL: srv.URL}})
	defer caller.closeAll()
	_, err := runEngine(t, caller, []string{"backend"},
		`tools.call("backend", "ping"); return tools.backend.ping();`, time.Second)
	if err != nil {
		t.Fatal(err)
	}
}

func TestProviderPlaceholderMatchesConfiguredKey(t *testing.T) {
	const (
		key    = "MCPLO_TOOL_BACKEND"
		prefix = "openshell:resolve:env:"
		stable = "s0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef_"
	)
	for _, test := range []struct {
		name, value string
		want        bool
	}{
		{"bare", prefix + key, true},
		{"revisioned", prefix + "v42_" + key, true},
		{"stable", prefix + stable + key, true},
		{"missing", "", false},
		{"raw credential", "synthetic-bearer", false},
		{"another key", prefix + "MCPLO_TOOL_OTHER", false},
		{"whitespace", prefix + key + "\n", false},
		{"malformed handle", prefix + "s000_" + key, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := isProviderPlaceholder(test.value, key); got != test.want {
				t.Fatalf("isProviderPlaceholder() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestCredentialedRunnerDiscoveryAndInvocation(t *testing.T) {
	const key = "MCPLO_TOOL_BACKEND"
	const placeholder = "openshell:resolve:env:v2_" + key
	t.Setenv(key, placeholder)
	mcpServer := mcp.NewServer(&mcp.Implementation{Name: "credential-fixture", Version: "v0"},
		&mcp.ServerOptions{PageSize: 1})
	for _, name := range []string{"ping", "status"} {
		mcp.AddTool(mcpServer, &mcp.Tool{Name: name, Description: "test tool"},
			func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, pingOut, error) {
				return nil, pingOut{Pong: true}, nil
			})
	}
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer }, nil)
	var authorized, unauthorized, closed, outside atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			outside.Add(1)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+placeholder {
			unauthorized.Add(1)
			http.Error(w, "authorization failed", http.StatusUnauthorized)
			return
		}
		authorized.Add(1)
		if r.Method == http.MethodDelete {
			closed.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	// The production client trusts the sandbox system roots. Give the fixture's
	// transport the local server root for this test without adding a backend CA.
	previousTransport := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	endpoint := codemode.Endpoint{Server: "backend", URL: server.URL + "/mcp",
		Credential: &codemode.BackendCredential{Provider: "backend", TokenEnv: key}}
	endpoints, err := codemode.MarshalEndpoints([]codemode.Endpoint{endpoint})
	if err != nil {
		t.Fatal(err)
	}
	assertCredentialedDiscovery(t, endpoints)
	got, err := execute(t.Context(), runnerEnv{endpoints: endpoints, code: `return tools.call("backend", "ping");`})
	if err != nil {
		t.Fatal(err)
	}
	if data, ok := got.(map[string]any); !ok || data["pong"] != true {
		t.Fatalf("tool result = %#v", got)
	}
	if authorized.Load() == 0 || unauthorized.Load() != 0 || closed.Load() != 3 {
		t.Fatalf("requests: %d authorized, %d unauthorized, %d authenticated session deletes", authorized.Load(), unauthorized.Load(), closed.Load())
	}

	client, err := backendHTTPClient(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/other", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if response != nil {
		_ = response.Body.Close()
	}
	if !errors.Is(err, codemode.ErrEndpointOutsideAllowList) || outside.Load() != 0 || request.Header.Get("Authorization") != "" {
		t.Fatalf("request outside guard = %v; backend requests = %d", err, outside.Load())
	}

	t.Setenv(key, "raw-synthetic-token")
	if _, err := backendHTTPClient(endpoint); err == nil || strings.Contains(err.Error(), "raw-synthetic-token") {
		t.Fatalf("invalid placeholder error = %v", err)
	}
	t.Setenv(key, placeholder)
	if _, err := execute(t.Context(), runnerEnv{endpoints: endpoints, discoverTools: "1", code: "return 1"}); err == nil {
		t.Fatal("discovery accepted submitted code")
	}
}

func assertCredentialedDiscovery(t *testing.T, endpoints string) {
	t.Helper()
	found, err := execute(t.Context(), runnerEnv{endpoints: endpoints, discoverTools: "1"})
	if err != nil {
		t.Fatal(err)
	}
	tools, ok := found.([]codemode.BackendTool)
	if !ok || len(tools) != 2 || tools[0].Name != "ping" || tools[1].Name != "status" || tools[0].InputSchema != nil || tools[1].InputSchema != nil {
		t.Fatalf("discovered tools = %#v", found)
	}
	requested, err := execute(t.Context(), runnerEnv{endpoints: endpoints, discoverTools: "1", discoverTool: "status"})
	if err != nil {
		t.Fatal(err)
	}
	described, ok := requested.([]codemode.BackendTool)
	if !ok || len(described) != 1 || described[0].Name != "status" || described[0].InputSchema == nil {
		t.Fatalf("described tools = %#v", requested)
	}
}
