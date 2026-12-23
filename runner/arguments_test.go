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
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

// newEchoBackend starts an MCP server with an "echo" tool that accepts any
// object and records the raw arguments of every call as received on the wire.
func newEchoBackend(t *testing.T) (*mcpToolCaller, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var received []string
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		s := mcp.NewServer(&mcp.Implementation{Name: "echo-backend", Version: "v0"}, nil)
		s.AddTool(&mcp.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}},
			func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				mu.Lock()
				received = append(received, string(req.Params.Arguments))
				mu.Unlock()
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "true"}}}, nil
			})
		return s
	}, nil)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	caller := newMCPToolCaller([]codemode.Endpoint{{Server: "ops", URL: srv.URL}})
	t.Cleanup(caller.closeAll)
	return caller, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), received...)
	}
}

func TestNestedProxyToolArgumentsOnTheWire(t *testing.T) {
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{
			name: "proxy in field",
			args: "{spec: new Proxy({replicas: 3}, {})}",
			want: `{"spec":{"replicas":3}}`,
		},
		{
			name: "proxy in array",
			args: "{items: [new Proxy({name: 'a'}, {}), 1]}",
			want: `{"items":[{"name":"a"},1]}`,
		},
		{
			name: "array proxy in field",
			args: "{items: new Proxy([new Proxy({name: 'a'}, {})], {})}",
			want: `{"items":[{"name":"a"}]}`,
		},
		{
			name: "nested proxy chain with trap",
			args: `{spec: new Proxy(new Proxy({replicas: 1}, {
				get: function (target, key) { return key === 'replicas' ? 3 : target[key]; }
			}), {})}`,
			want: `{"spec":{"replicas":3}}`,
		},
		{
			name: "top-level proxy with nested proxy",
			args: "new Proxy({spec: new Proxy({replicas: 3}, {})}, {})",
			want: `{"spec":{"replicas":3}}`,
		},
		{
			name: "shared reference",
			args: "(function () { var s = new Proxy({a: 1}, {}); return {x: s, y: [s]}; })()",
			want: `{"x":{"a":1},"y":[{"a":1}]}`,
		},
		{
			name: "object shared by proxy properties",
			args: `(function () {
				var n = 0, s = {};
				Object.defineProperty(s, 'v', {get: function () { return ++n; }, enumerable: true});
				return new Proxy({a: s, b: s}, {});
			})()`,
			want: `{"a":{"v":1},"b":{"v":1}}`,
		},
		{
			name: "object shared below proxy properties",
			args: `(function () {
				var n = 0, s = {};
				Object.defineProperty(s, 'v', {get: function () { return ++n; }, enumerable: true});
				return new Proxy({a: {inner: s}, b: [s]}, {});
			})()`,
			want: `{"a":{"inner":{"v":1}},"b":[{"v":1}]}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller, received := newEchoBackend(t)
			for _, call := range []string{"tools.call('ops', 'echo', %s)", "tools.ops.echo(%s)"} {
				code := "return " + strings.Replace(call, "%s", tc.args, 1) + ";"
				result, err := runEngine(t, caller, []string{"ops"}, code, 5*time.Second)
				if err != nil || result != true {
					t.Fatalf("Run(%s) = %v, %v; want true", code, result, err)
				}
			}
			got := received()
			if len(got) != 2 {
				t.Fatalf("backend received %d calls, want 2", len(got))
			}
			for _, raw := range got {
				if raw != tc.want {
					t.Errorf("wire arguments = %s; want %s", raw, tc.want)
				}
			}
		})
	}
}

func TestInvalidNestedToolArgumentsAreCatchableScriptErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   string
		args    string
		message string
	}{
		{
			name:    "cycle",
			setup:   "var a = {}; a.self = a;",
			args:    "a",
			message: "arguments for ops/scale must not contain a cycle",
		},
		{
			name:    "cycle through proxy",
			setup:   "var a = {}; a.self = new Proxy(a, {});",
			args:    "a",
			message: "arguments for ops/scale must not contain a cycle",
		},
		{
			name:    "cycle through array",
			setup:   "var items = []; items.push(items);",
			args:    "{items: items}",
			message: "arguments for ops/scale must not contain a cycle",
		},
		{
			name:    "self-referencing Set",
			setup:   "var s = new Set(); s.add(s);",
			args:    "{s: s}",
			message: "arguments for ops/scale must not contain a Set",
		},
		{
			name:    "self-referencing Set in proxy",
			setup:   "var s = new Set(); s.add(s);",
			args:    "{spec: new Proxy({s: s}, {})}",
			message: "arguments for ops/scale must not contain a Set",
		},
		{
			name:    "self-referencing Map",
			setup:   "var m = new Map(); m.set('self', m);",
			args:    "{m: m}",
			message: "arguments for ops/scale must not contain a Map",
		},
		{
			name:    "self-referencing Map in proxy",
			setup:   "var m = new Map(); m.set('self', m);",
			args:    "{spec: new Proxy({m: m}, {})}",
			message: "arguments for ops/scale must not contain a Map",
		},
		{
			name:    "self-referencing Map in array in proxy",
			setup:   "var m = new Map(); m.set('self', m);",
			args:    "{spec: new Proxy({items: [m]}, {})}",
			message: "arguments for ops/scale must not contain a Map",
		},
		{
			name:    "unbounded getter depth",
			setup:   "function deeper() { return {get next() { return deeper(); }}; }",
			args:    "{root: deeper()}",
			message: "arguments for ops/scale is nested more than 9000 levels deep",
		},
		{
			name:    "NaN",
			args:    "{replicas: NaN}",
			message: "arguments for ops/scale must not contain NaN or Infinity",
		},
		{
			name:    "Infinity",
			args:    "{replicas: [Infinity]}",
			message: "arguments for ops/scale must not contain NaN or Infinity",
		},
		{
			name:    "nested function",
			args:    "{fn: function () {}}",
			message: "arguments for ops/scale must not contain a function",
		},
		{
			name:    "Set",
			args:    "{s: new Set([1, new Proxy({x: 1}, {})])}",
			message: "arguments for ops/scale must not contain a Set",
		},
		{
			name:    "Set proxy",
			args:    "{s: new Proxy(new Set([1]), {})}",
			message: "arguments for ops/scale must not contain a Set",
		},
		{
			name:    "Date proxy",
			args:    "{d: new Proxy(new Date(0), {})}",
			message: "arguments for ops/scale must not contain a Proxy of a Date",
		},
		{
			name:    "revoked nested proxy",
			setup:   "var r = Proxy.revocable({}, {}); r.revoke();",
			args:    "{spec: r.proxy}",
			message: "arguments for ops/scale must not contain a revoked Proxy",
		},
		{
			name:    "nested Promise",
			args:    "{pending: new Proxy({p: Promise.resolve(1)}, {})}",
			message: "arguments for ops/scale must not contain a Promise",
		},
		{
			name:    "nested function proxy",
			args:    "{fn: new Proxy(function () {}, {})}",
			message: "arguments for ops/scale must not contain a function",
		},
		{
			name:    "nested Promise proxy",
			args:    "{p: new Proxy(Promise.resolve(1), {})}",
			message: "arguments for ops/scale must not contain a Promise",
		},
		{
			name:    "nested Map",
			args:    "{m: new Map([['a', new Proxy({x: 1}, {})]])}",
			message: "arguments for ops/scale must not contain a Map",
		},
		{
			name:    "Map in proxy",
			args:    "{spec: new Proxy({m: new Map([['p', Promise.resolve(1)]])}, {})}",
			message: "arguments for ops/scale must not contain a Map",
		},
		{
			name:    "Map proxy",
			args:    "{m: new Proxy(new Map([['a', 1]]), {})}",
			message: "arguments for ops/scale must not contain a Map",
		},
		{
			name:    "non-object arguments",
			args:    "[1, 2]",
			message: "arguments for ops/scale must be an object",
		},
		{
			name:    "revoked arguments proxy",
			setup:   "var r = Proxy.revocable({}, {}); r.revoke();",
			args:    "r.proxy",
			message: "arguments proxy for ops/scale has been revoked",
		},
		{
			name: "unbounded proxy depth",
			setup: `var handler = {
				ownKeys: function () { return ['next']; },
				getOwnPropertyDescriptor: function () {
					return {value: undefined, enumerable: true, configurable: true};
				},
				get: function () { return new Proxy({}, handler); }
			};`,
			args:    "{root: new Proxy({}, handler)}",
			message: "arguments for ops/scale is nested more than 9000 levels deep",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Caught: the script sees the error and continues.
			caller := &fakeCaller{}
			code := tc.setup + "try { tools.ops.scale(" + tc.args + "); } catch (e) { return e.message; }"
			result, err := runEngine(t, caller, []string{"ops"}, code, 5*time.Second)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if message, _ := result.(string); !strings.HasPrefix(message, tc.message) {
				t.Errorf("caught message = %v; want prefix %q", result, tc.message)
			}
			if len(caller.calls) != 0 {
				t.Errorf("caller received %d calls, want 0", len(caller.calls))
			}

			// Uncaught: the run ends with a ScriptError carrying the same message.
			_, err = runEngine(t, caller, []string{"ops"}, tc.setup+"tools.call('ops', 'scale', "+tc.args+");", 5*time.Second)
			var re *RunnerError
			if !errors.As(err, &re) || re.Type != ErrorTypeScript || !strings.HasPrefix(re.Message, tc.message) {
				t.Fatalf("Run error = %v; want ScriptError with prefix %q", err, tc.message)
			}
		})
	}
}

func TestThrowingArgumentTrapIsCatchable(t *testing.T) {
	for _, setup := range []string{
		"var args = {spec: new Proxy({}, {ownKeys: function () { throw new Error('trap failed'); }})};",
		"var args = {items: new Proxy([1], {get: function () { throw new Error('trap failed'); }})};",
	} {
		t.Run(setup, func(t *testing.T) {
			caller := &fakeCaller{}
			result, err := runEngine(t, caller, []string{"ops"},
				setup+"try { tools.ops.scale(args); } catch (e) { return e.message; }", time.Second)
			if err != nil || result != "trap failed" {
				t.Fatalf("result = %v, error = %v; want caught trap error", result, err)
			}

			_, err = runEngine(t, caller, []string{"ops"}, setup+"tools.ops.scale(args);", time.Second)
			var re *RunnerError
			if !errors.As(err, &re) || re.Type != ErrorTypeScript || !strings.Contains(re.Message, "trap failed") {
				t.Fatalf("Run error = %v; want ScriptError naming the trap failure", err)
			}
			if len(caller.calls) != 0 {
				t.Errorf("caller received %d calls, want 0", len(caller.calls))
			}
		})
	}
}

func TestExportingArgumentsLeavesScriptObjectsUnchanged(t *testing.T) {
	caller := &fakeCaller{results: map[string]any{"get": map[string]any{"name": "web"}}}
	result, err := runEngine(t, caller, []string{"ops"}, `
		var r = tools.ops.get({});
		var reads = 0;
		r.spec = new Proxy({replicas: 1}, {
			get: function (target, key) { reads++; return key === 'replicas' ? 3 : target[key]; }
		});
		tools.ops.put(r);
		var before = reads;
		return r.spec.replicas === 3 && reads === before + 1;`, time.Second)
	if err != nil || result != true {
		t.Fatalf("result = %v, error = %v; want the proxy to stay in place", result, err)
	}
	put := caller.calls[1].args
	if spec, _ := put["spec"].(map[string]any); put["name"] != "web" || spec["replicas"] != int64(3) {
		t.Errorf("put received %+v; want name web and replicas 3", put)
	}
}

func TestDeeplyNestedPlainResult(t *testing.T) {
	result, err := runEngine(t, &fakeCaller{}, nil,
		"var n = null; for (var i = 0; i < 1200; i++) { n = {next: n}; } return n;", 5*time.Second)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := json.Marshal(result); err != nil {
		t.Fatalf("marshal result: %v", err)
	}
}

func TestServerProxyReservedNames(t *testing.T) {
	for _, tc := range []struct {
		code string
		want any
	}{
		{"return JSON.stringify(tools.ops);", "{}"},
		{"return tools.ops.then === undefined && tools.ops.toJSON === undefined;", true},
		{"return [tools.ops.constructor, tools.ops.valueOf, tools.ops.toString, tools.ops.toLocaleString]" +
			".every(function (v) { return v === undefined; });", true},
		{"return JSON.stringify({ops: tools.ops});", `{"ops":{}}`},
		{"var p = Promise.resolve(tools.ops); return typeof p.then;", "function"},
		{"return typeof tools.ops.scale;", "function"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			caller := &fakeCaller{}
			result, err := runEngine(t, caller, []string{"ops"}, tc.code, time.Second)
			if err != nil || result != tc.want {
				t.Fatalf("result = %v, error = %v; want %v", result, err, tc.want)
			}
			if len(caller.calls) != 0 {
				t.Errorf("caller received %d calls, want 0", len(caller.calls))
			}
		})
	}

	// A backend tool named like a reserved property stays reachable.
	caller := &fakeCaller{results: map[string]any{"then": "called"}}
	result, err := runEngine(t, caller, []string{"ops"}, "return tools.call('ops', 'then', {});", time.Second)
	if err != nil || result != "called" {
		t.Fatalf("result = %v, error = %v; want called", result, err)
	}
}

func TestOutOfRangeStructuredNumberKeepsJSONText(t *testing.T) {
	caller := &fakeCaller{results: map[string]any{
		"big": decodeResult(&mcp.CallToolResult{StructuredContent: map[string]any{
			"v": json.Number("1e400"), "n": json.Number("-1e400"), "ok": json.Number("2"),
		}}),
	}}
	result, err := runEngine(t, caller, []string{"backend"}, "return tools.call('backend', 'big');", time.Second)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	if got, want := string(encoded), `{"n":"-1e400","ok":2,"v":"1e400"}`; got != want {
		t.Errorf("result = %s; want %s", got, want)
	}
}

// TestInvalidResultIsScriptError covers results that are exported after the
// script returns, so the script cannot catch the ScriptError.
func TestInvalidResultIsScriptError(t *testing.T) {
	for _, tc := range []struct {
		code    string
		message string
	}{
		{"return {m: new Map([['a', 1]])};", "result must not contain a Map"},
		{"var m = new Map(); m.set('self', m); return {m: m};", "result must not contain a Map"},
		{"var m = new Map(); m.set('self', m); return new Proxy({m: m}, {});", "result must not contain a Map"},
		{"var s = new Set(); s.add(s); return [s];", "result must not contain a Set"},
		{"function deeper() { return {get next() { return deeper(); }}; } return deeper();",
			"result is nested more than 9000 levels deep"},
		{"return function () {};", "result must not contain a function"},
		{"return [1, function () {}];", "result must not contain a function"},
		{"return {f: new Proxy(function () {}, {})};", "result must not contain a function"},
		{"return {n: NaN};", "result must not contain NaN or Infinity"},
		{"return [-Infinity];", "result must not contain NaN or Infinity"},
		{"return new Set([1]);", "result must not contain a Set"},
		{"return {s: new Proxy(new Set([1]), {})};", "result must not contain a Set"},
		{"return new Proxy(new Date(0), {});", "result must not contain a Proxy of a Date"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			_, err := runEngine(t, &fakeCaller{}, nil, tc.code, 5*time.Second)
			var re *RunnerError
			if !errors.As(err, &re) || re.Type != ErrorTypeScript || re.Message != tc.message {
				t.Fatalf("Run error = %v; want ScriptError %q", err, tc.message)
			}
		})
	}
}

func TestToolResultsAreScriptObjects(t *testing.T) {
	caller := &fakeCaller{results: map[string]any{"get": map[string]any{"spec": map[string]any{"replicas": float64(1)}}}}
	for _, tc := range []struct {
		code string
		want any
	}{
		// Assigning to a tool result does not export the assigned value.
		{"var r = tools.ops.get({}); var s = new Set(); s.add(s); r.x = s; " +
			"try { tools.ops.put(r); } catch (e) { return e.message; }", "arguments for ops/put must not contain a Set"},
		{"var r = tools.ops.get({}); return r.spec === r.spec;", true},
	} {
		t.Run(tc.code, func(t *testing.T) {
			result, err := runEngine(t, caller, []string{"ops"}, tc.code, time.Second)
			if err != nil || result != tc.want {
				t.Fatalf("result = %v, error = %v; want %v", result, err, tc.want)
			}
		})
	}

	_, err := runEngine(t, caller, []string{"ops"}, "var r = tools.ops.get({}); r.spec.owner = r; return r;", time.Second)
	var re *RunnerError
	if !errors.As(err, &re) || re.Type != ErrorTypeScript || re.Message != "result must not contain a cycle" {
		t.Fatalf("Run error = %v; want ScriptError for the cycle", err)
	}
}

// TestDepthLimitLeavesRoomForWrapping checks that a value at the depth limit
// still decodes after the JSON-RPC request or the result envelope wraps it.
func TestDepthLimitLeavesRoomForWrapping(t *testing.T) {
	build := "var n = {}; for (var i = 1; i < %d; i++) { n = {next: n}; } return n;"
	result, err := runEngine(t, &fakeCaller{}, nil, fmt.Sprintf(build, maxExportDepth), 5*time.Second)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	encoded, err := json.Marshal(map[string]any{"params": map[string]any{"arguments": result}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decoding a wrapped value at the depth limit: %v", err)
	}

	_, err = runEngine(t, &fakeCaller{}, nil, fmt.Sprintf(build, maxExportDepth+1), 5*time.Second)
	var re *RunnerError
	if !errors.As(err, &re) || re.Type != ErrorTypeScript {
		t.Fatalf("Run error = %v; want ScriptError above the depth limit", err)
	}
}

// TestProxyPropertyContainersAreNotConfused collects garbage between proxy
// property reads. Each read returns a fresh object of the same shape, so an
// exporter that tracked objects by an address freed after their export could
// mistake the next one for a shared reference. Address reuse depends on the
// allocator, so the test detects a regression often but not on every run.
func TestProxyPropertyContainersAreNotConfused(t *testing.T) {
	e, err := newEngine(&fakeCaller{}, nil)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	if err := e.vm.Set("collect", func() { runtime.GC() }); err != nil {
		t.Fatalf("set collect: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := e.Run(ctx, `
		var keys = [];
		for (var i = 0; i < 200; i++) { keys.push('k' + i); }
		return new Proxy({}, {
			ownKeys: function () { return keys; },
			getOwnPropertyDescriptor: function () {
				return {value: undefined, enumerable: true, configurable: true};
			},
			get: function (target, key) { collect(); return {v: key}; }
		});`)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	values, _ := result.(map[string]any)
	if len(values) != 200 {
		t.Fatalf("result has %d keys, want 200", len(values))
	}
	for key, value := range values {
		if v, _ := value.(map[string]any); v["v"] != key {
			t.Errorf("result[%s] = %v; want {v: %s}", key, value, key)
		}
	}
}
