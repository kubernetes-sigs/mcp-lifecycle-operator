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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	envIsolatedCode = "RUNNER_TEST_ISOLATED_CODE"
	isolatedMarker  = "ISOLATED-RESULT:"
	// isolatedHeapLimit stops a child run whose export grows without bound.
	isolatedHeapLimit = 512 << 20
)

// TestIsolatedHelper runs the script in envIsolatedCode for runIsolated. It
// runs only in a child process, where a regression that hangs or exhausts
// memory is stopped by the parent's timeout or the heap watchdog instead of
// taking down the test binary.
func TestIsolatedHelper(t *testing.T) {
	code, ok := os.LookupEnv(envIsolatedCode)
	if !ok {
		t.Skip("runs only as a child of runIsolated")
	}
	go func() {
		var stats runtime.MemStats
		for range time.Tick(50 * time.Millisecond) {
			runtime.ReadMemStats(&stats)
			if stats.HeapAlloc > isolatedHeapLimit {
				data, _ := json.Marshal(errorEnvelope(errors.New("child heap limit exceeded")))
				fmt.Printf("%s%s\n", isolatedMarker, data)
				os.Exit(3)
			}
		}
	}()
	result, err := runEngine(t, &fakeCaller{}, []string{"ops"}, code, 10*time.Second)
	env := resultEnvelope(result)
	if err != nil {
		env = errorEnvelope(err)
	}
	data, err := json.Marshal(env)
	if err != nil {
		data, _ = json.Marshal(errorEnvelope(err))
	}
	fmt.Printf("%s%s\n", isolatedMarker, data)
}

// runIsolated runs code through the engine in a child test process and returns
// the envelope of the run.
func runIsolated(t *testing.T, code string) Envelope {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestIsolatedHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), envIsolatedCode+"="+code)
	output, err := cmd.Output()
	for line := range strings.SplitSeq(string(output), "\n") {
		if payload, ok := strings.CutPrefix(line, isolatedMarker); ok {
			var env Envelope
			if err := json.Unmarshal([]byte(payload), &env); err != nil {
				t.Fatalf("decoding child envelope %q: %v", payload, err)
			}
			return env
		}
	}
	t.Fatalf("child run produced no envelope (err %v, ctx %v): %s", err, ctx.Err(), output)
	return Envelope{}
}

// TestSharedReferenceExpansionIsBounded runs values that are small in memory
// but expand when encoded: a graph whose shared objects encoding/json writes
// in full for every reference, and a sparse array with a huge length. Arguments
// raise a catchable error; results end the run with a ScriptError.
func TestSharedReferenceExpansionIsBounded(t *testing.T) {
	const diamond = "var a = [1]; for (var i = 0; i < 40; i++) { a = [a, a]; }"
	const sparse = "var a = []; a[1e9] = 1;"
	const send = "try { tools.ops.echo({a: a}); } catch (e) { return e.message; } return 'sent';"
	argumentsErr := fmt.Sprintf("arguments for ops/echo: JSON encoding exceeds %d bytes", maxArgumentBytes)
	resultErr := fmt.Sprintf("result: JSON encoding exceeds %d bytes", maxResultBytes)
	for _, tc := range []struct {
		name       string
		code       string
		wantResult string
		wantError  string
	}{
		{name: "diamond argument", code: diamond + send, wantResult: argumentsErr},
		{name: "diamond result", code: diamond + "return a;", wantError: resultErr},
		{name: "sparse argument", code: sparse + send, wantResult: argumentsErr},
		{name: "sparse result", code: sparse + "return a;", wantError: resultErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := runIsolated(t, tc.code)
			if tc.wantResult != "" {
				if got.Error != nil || got.Result != tc.wantResult {
					t.Fatalf("child envelope = %+v (error %+v); want result %q", got, got.Error, tc.wantResult)
				}
				return
			}
			if got.Error == nil || got.Error.Type != ErrorTypeScript || got.Error.Message != tc.wantError {
				t.Fatalf("child envelope = %+v (error %+v); want ScriptError %q", got, got.Error, tc.wantError)
			}
		})
	}
}

// TestExportSizeBudget checks the budget boundary and that shared references
// count once per reference. The values stay small enough that a missing budget
// fails the test instead of hanging it.
func TestExportSizeBudget(t *testing.T) {
	resultErr := fmt.Sprintf("result: JSON encoding exceeds %d bytes", maxResultBytes)
	for _, tc := range []struct {
		name string
		code string
		ok   bool
	}{
		// A string encodes with its two quotes.
		{"string at the budget", fmt.Sprintf("return 'x'.repeat(%d);", maxResultBytes-2), true},
		{"string above the budget", fmt.Sprintf("return 'x'.repeat(%d);", maxResultBytes-1), false},
		// 2^19 references to [1] encode to more than 1 MiB.
		{"shared references", "var a = [1]; for (var i = 0; i < 19; i++) { a = [a, a]; } return a;", false},
		{"shared references below the budget", "var a = [1]; for (var i = 0; i < 10; i++) { a = [a, a]; } return a;", true},
		{"sparse array", "var a = []; a[1e6] = 1; return a;", false},
		// encoding/json escapes '<' as six bytes.
		{"escaped string above the budget", fmt.Sprintf("return '<'.repeat(%d);", maxResultBytes/6+1), false},
		{"shared key names", "var o = {}; o['k'.repeat(1000)] = 1; var r = []; for (var i = 0; i < 1100; i++) { r.push(o); } return r;", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := runEngine(t, &fakeCaller{}, nil, tc.code, 10*time.Second)
			if tc.ok {
				if err != nil {
					t.Fatalf("Run: %v", err)
				}
				// The whole envelope must fit the executor's stdout limit.
				var buf bytes.Buffer
				writeEnvelope(&buf, resultEnvelope(result))
				if buf.Len() > 1<<20 || strings.Contains(buf.String(), `"error"`) {
					t.Fatalf("envelope is %d bytes; want a result envelope of at most %d", buf.Len(), 1<<20)
				}
				return
			}
			re, ok := errors.AsType[*RunnerError](err)
			if !ok || re.Type != ErrorTypeScript || re.Message != resultErr {
				t.Fatalf("Run error = %v; want ScriptError %q", err, resultErr)
			}
		})
	}

	// Arguments use their own budget and stay catchable.
	caller := &fakeCaller{}
	result, err := runEngine(t, caller, []string{"ops"},
		"var a = [1]; for (var i = 0; i < 23; i++) { a = [a, a]; } "+
			"try { tools.ops.echo({a: a}); } catch (e) { return e.message; }", 10*time.Second)
	want := fmt.Sprintf("arguments for ops/echo: JSON encoding exceeds %d bytes", maxArgumentBytes)
	if err != nil || result != want {
		t.Fatalf("result = %v, error = %v; want %q", result, err, want)
	}
	if len(caller.calls) != 0 {
		t.Errorf("caller received %d calls, want 0", len(caller.calls))
	}
}

// TestExportSizeMatchesEncoding checks that the measured size of a value is
// the length that encoding/json produces for it.
func TestExportSizeMatchesEncoding(t *testing.T) {
	for _, value := range []string{
		`null`, `true`, `false`, `0`, `-12`, `1.5`, `-0.000001`, `0.0000001`, `1e21`, `123456789e30`, `2.5e-300`,
		`'plain'`, `'quote " and \\ backslash'`, `'\b\f\n\r\t\u0001\u001f'`, `'<a href="x">&amp;</a>'`,
		`'caf\u00e9 \u2028 \u2029 \ud83d\ude00'`, `'\ud800 lone surrogate'`, `new Date(0)`, `Symbol('s')`,
		`[]`, `{}`, `[1, [2, [3]], {a: null}]`, `{'k<': [1, 'v&'], 'k"\n': {x: undefined}}`,
		`(function () { var s = {v: 's\u0000'}; return {a: s, b: [s, s]}; })()`,
	} {
		t.Run(value, func(t *testing.T) {
			e, err := newEngine(&fakeCaller{}, nil)
			if err != nil {
				t.Fatalf("newEngine: %v", err)
			}
			e.ctx = t.Context()
			v, err := e.vm.RunString("(" + value + ")")
			if err != nil {
				t.Fatalf("evaluating %s: %v", value, err)
			}
			got, err := e.newExporter("value", scriptError("promise"), 1<<20).export(v, 0)
			if err != nil {
				t.Fatalf("export: %v", err)
			}
			data, err := json.Marshal(got.value)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if got.size != int64(len(data)) {
				t.Errorf("measured size %d; encoding/json wrote %d bytes: %s", got.size, len(data), data)
			}
		})
	}
}

// TestSharedObjectDepthIsChecked reuses an exported object below more levels
// than the depth limit leaves for it.
func TestSharedObjectDepthIsChecked(t *testing.T) {
	const build = `var s = {};
		for (var i = 0; i < 6000; i++) { s = new Proxy({next: s}, {}); }
		var d = s;
		for (var i = 0; i < 6000; i++) { d = {next: d}; }`
	_, err := runEngine(t, &fakeCaller{}, nil, build+"return [s, d];", 10*time.Second)
	want := fmt.Sprintf("result is nested more than %d levels deep", maxExportDepth)
	if re, ok := errors.AsType[*RunnerError](err); !ok || re.Type != ErrorTypeScript || re.Message != want {
		t.Fatalf("Run error = %v; want ScriptError %q", err, want)
	}

	caller := &fakeCaller{}
	result, err := runEngine(t, caller, []string{"ops"},
		build+"try { tools.ops.echo({items: [s, d]}); } catch (e) { return e.message; }", 10*time.Second)
	want = fmt.Sprintf("arguments for ops/echo is nested more than %d levels deep", maxExportDepth)
	if err != nil || result != want {
		t.Fatalf("result = %v, error = %v; want %q", result, err, want)
	}

	// A shared object that fits below each of its references is accepted.
	if _, err := runEngine(t, &fakeCaller{}, nil,
		"var s = {}; for (var i = 0; i < 100; i++) { s = {next: s}; } return [s, {wrap: s}];", 10*time.Second); err != nil {
		t.Fatalf("Run with a shared object within the depth limit: %v", err)
	}
}

func TestToolResultProtoKeyIsOwnProperty(t *testing.T) {
	caller := &fakeCaller{results: map[string]any{
		"object":    map[string]any{"__proto__": map[string]any{"inherited": float64(7)}, "ok": float64(1)},
		"primitive": map[string]any{"__proto__": float64(1)},
	}}
	for _, tc := range []struct {
		code string
		want any
	}{
		{"var r = tools.ops.object({}); return Object.keys(r).join(',');", "__proto__,ok"},
		{"var r = tools.ops.object({}); return r.inherited === undefined && " +
			"Object.getPrototypeOf(r) === Object.prototype;", true},
		{"return JSON.stringify(tools.ops.object({}));", `{"__proto__":{"inherited":7},"ok":1}`},
		{"return JSON.stringify(tools.ops.primitive({}));", `{"__proto__":1}`},
		{"var r = tools.ops.primitive({}); r.__proto__ = 2; return r.__proto__;", int64(2)},
	} {
		t.Run(tc.code, func(t *testing.T) {
			result, err := runEngine(t, caller, []string{"ops"}, tc.code, time.Second)
			if err != nil || result != tc.want {
				t.Fatalf("result = %v, error = %v; want %v", result, err, tc.want)
			}
		})
	}

	// The key also survives as a result and as forwarded arguments.
	result, err := runEngine(t, caller, []string{"ops"}, "var r = tools.ops.primitive({}); tools.ops.put(r); return r;", time.Second)
	if values, _ := result.(map[string]any); err != nil || values["__proto__"] != int64(1) {
		t.Fatalf("result = %v, error = %v; want own __proto__ key", result, err)
	}
	if put := caller.calls[len(caller.calls)-1].args; put["__proto__"] != int64(1) {
		t.Errorf("put received %+v; want own __proto__ key", put)
	}
}

// TestBinaryDataIsRejected checks that typed arrays, ArrayBuffers, and
// DataViews are rejected like Maps and Sets. They have no faithful JSON form,
// and a typed array exports as a slice that shares the script's buffer.
func TestBinaryDataIsRejected(t *testing.T) {
	for _, tc := range []struct {
		value string
		kind  string
	}{
		{"new Uint8Array([1, 2])", "a typed array"},
		{"new Uint8ClampedArray(2)", "a typed array"},
		{"new Float64Array(2)", "a typed array"},
		{"new BigInt64Array(2)", "a typed array"},
		{"new Int16Array(8).subarray(2, 4)", "a typed array"},
		{"new Proxy(new Uint8Array(2), {})", "a typed array"},
		{"new ArrayBuffer(4)", "an ArrayBuffer"},
		{"new DataView(new ArrayBuffer(4))", "a DataView"},
		// The runner keeps the built-in ArrayBuffer.isView.
		{"(function () { ArrayBuffer.isView = function () { return false; }; return new Uint8Array(1); })()", "a typed array"},
		{"(function () { var v = new DataView(new ArrayBuffer(1)); ArrayBuffer = undefined; return v; })()", "a DataView"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			_, err := runEngine(t, &fakeCaller{}, nil, "return {nested: ["+tc.value+"]};", 5*time.Second)
			want := "result must not contain " + tc.kind
			if re, ok := errors.AsType[*RunnerError](err); !ok || re.Type != ErrorTypeScript || re.Message != want {
				t.Fatalf("Run error = %v; want ScriptError %q", err, want)
			}

			caller := &fakeCaller{}
			result, err := runEngine(t, caller, []string{"ops"},
				"var v = "+tc.value+"; try { tools.ops.echo({nested: [v]}); } catch (e) { return e.message; } return 'sent';",
				5*time.Second)
			want = "arguments for ops/echo must not contain " + tc.kind
			if err != nil || result != want {
				t.Fatalf("result = %v, error = %v; want %q", result, err, want)
			}
			if len(caller.calls) != 0 {
				t.Errorf("caller received %d calls, want 0", len(caller.calls))
			}
		})
	}
}

// TestLargeAndMutatedTypedArraysAreRejected runs typed arrays that encoding
// them would make expensive, and a getter that grows a typed array's encoding
// after the array was read. They are rejected before they are exported.
func TestLargeAndMutatedTypedArraysAreRejected(t *testing.T) {
	const large = "var a = new Uint8Array(1e8);"
	const mutated = "var a = new Float64Array(12e5); var v = {a: a, get b() { a.fill(-1.0000000000000002e+100); return 0; }};"
	const send = "try { tools.ops.echo(v); } catch (e) { return e.message; } return 'sent';"
	for _, tc := range []struct {
		name       string
		code       string
		wantResult string
		wantError  string
	}{
		{name: "large argument", code: large + "var v = {a: a};" + send,
			wantResult: "arguments for ops/echo must not contain a typed array"},
		{name: "large result", code: large + "return a;", wantError: "result must not contain a typed array"},
		{name: "mutated argument", code: mutated + send,
			wantResult: "arguments for ops/echo must not contain a typed array"},
		{name: "mutated result", code: mutated + "return v;", wantError: "result must not contain a typed array"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := runIsolated(t, tc.code)
			if tc.wantResult != "" {
				if got.Error != nil || got.Result != tc.wantResult {
					t.Fatalf("child envelope = %+v (error %+v); want result %q", got, got.Error, tc.wantResult)
				}
				return
			}
			if got.Error == nil || got.Error.Type != ErrorTypeScript || got.Error.Message != tc.wantError {
				t.Fatalf("child envelope = %+v (error %+v); want ScriptError %q", got, got.Error, tc.wantError)
			}
		})
	}
}
