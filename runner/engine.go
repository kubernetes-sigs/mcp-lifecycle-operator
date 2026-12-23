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
	"maps"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/dop251/goja"
)

// bootstrap wraps every allow-listed server in a Proxy so that
// tools.<server>.<tool>(args) resolves to tools.call(server, tool, args). The
// Proxy resolves tool names at call time, so the runner needs no generated
// code per tool.
//
// Names that JavaScript built-ins probe on ordinary objects (then, toJSON,
// constructor, valueOf, toString, toLocaleString) resolve to undefined, so
// JSON.stringify(tools.<server>) or Promise.resolve(tools.<server>) does not
// call a tool. A backend tool with one of these names stays reachable through
// tools.call(server, name, args).
const bootstrap = `
(function (servers) {
  var reserved = Object.create(null);
  ['then', 'toJSON', 'constructor', 'valueOf', 'toString', 'toLocaleString'].forEach(function (name) {
    reserved[name] = true;
  });
  servers.forEach(function (s) {
    if (s === 'call') {
      // 'call' is the reserved low-level entrypoint (tools.call(server, tool,
      // args)). A server literally named "call" must not clobber it; it stays
      // reachable via tools.call('call', tool, args).
      return;
    }
    tools[s] = new Proxy({}, {
      get: function (_target, tool) {
        if (typeof tool !== 'string' || reserved[tool] === true) {
          return undefined;
        }
        return function (args) {
          return tools.call(s, tool, args);
        };
      }
    });
  });
})(__servers);
`

// Engine runs a submitted script in an embedded JavaScript runtime, exposing
// exactly one host capability - forwarding an MCP tool call - and enforcing the
// toolset allow-list. It has no filesystem, process, or network access beyond
// that single capability.
type Engine struct {
	vm      *goja.Runtime
	caller  ToolCaller
	allowed map[string]struct{}

	// ctx and hostErr carry per-run state. ctx bounds host tool calls; hostErr
	// records a typed failure raised from a host call so Run can surface it with
	// its original type after the script aborts.
	ctx        context.Context
	hostErr    *RunnerError
	toolErrors map[*goja.Object]*RunnerError
}

// newEngine builds an engine whose script may reach only the named servers. The
// caller performs the actual MCP forwarding; the engine performs containment.
func newEngine(caller ToolCaller, servers []string) (*Engine, error) {
	e := &Engine{
		vm:         goja.New(),
		caller:     caller,
		allowed:    make(map[string]struct{}, len(servers)),
		toolErrors: make(map[*goja.Object]*RunnerError),
	}
	for _, s := range servers {
		e.allowed[s] = struct{}{}
	}

	tools := e.vm.NewObject()
	if err := tools.Set("call", e.hostCall); err != nil {
		return nil, err
	}
	if err := e.vm.Set("tools", tools); err != nil {
		return nil, err
	}
	if err := e.vm.Set("__servers", servers); err != nil {
		return nil, err
	}
	if _, err := e.vm.RunString(bootstrap); err != nil {
		return nil, err
	}
	// The bootstrap plumbing is internal; hide it from the script.
	if err := e.vm.Set("__servers", goja.Undefined()); err != nil {
		return nil, err
	}
	return e, nil
}

// Run executes the code and returns its final value. Top-level return is allowed
// (the code runs as an IIFE body). ctx bounds the run: on deadline the result is
// a TimeoutError; a containment or backend failure keeps its type; any other
// script failure is a ScriptError.
func (e *Engine) Run(ctx context.Context, code string) (any, error) {
	e.ctx = ctx
	e.hostErr = nil
	defer clear(e.toolErrors)

	if deadline, ok := ctx.Deadline(); ok {
		timer := time.AfterFunc(time.Until(deadline), func() {
			e.vm.Interrupt("execution timed out")
		})
		defer timer.Stop()
	}

	val, err := e.vm.RunString("(function () {\n" + code + "\n})()")
	var result any
	var resultErr error
	if err == nil && e.hostErr == nil && ctx.Err() != context.DeadlineExceeded &&
		val != nil && !goja.IsUndefined(val) && !goja.IsNull(val) {
		// Export can execute JavaScript getters. Use Goja's callable boundary
		// so it returns both JavaScript exceptions and runtime interrupts as errors.
		err = e.withRuntime(func() {
			result, resultErr = e.newExporter("result", scriptError("scripts must return a synchronous value")).
				export(val, 0)
		})
	}
	if fatal := e.runFailure(err); fatal != nil {
		return nil, fatal
	}
	if err == nil {
		return result, resultErr
	}

	if exception, ok := err.(*goja.Exception); ok {
		if object, ok := exception.Value().(*goja.Object); ok {
			if toolErr := e.toolErrors[object]; toolErr != nil {
				return nil, toolErr
			}
		}
		// Exception.Error may call JavaScript to convert the thrown value.
		message := "uncaught JavaScript exception"
		formatErr := e.withRuntime(func() { message = exception.Error() })
		if fatal := e.runFailure(formatErr); fatal != nil {
			return nil, fatal
		}
		return nil, scriptError("%s", message)
	}
	return nil, scriptError("%v", err)
}

// maxExportDepth bounds how deeply an exported value may nest. Getters and
// proxy traps can return a fresh object on every read, so this depth must be
// bounded separately from cycle detection. It stays below the nesting limit of
// 10000 in the encoding/json decoder, leaving room for the JSON-RPC request
// and the result envelope that wrap the value.
const maxExportDepth = 9000

var (
	exportTypeProxy   = reflect.TypeFor[goja.Proxy]()
	exportTypePromise = reflect.TypeFor[*goja.Promise]()
	exportTypeMap     = reflect.TypeFor[[][2]any]()
	exportTypeObject  = reflect.TypeFor[map[string]any]()
	exportTypeArray   = reflect.TypeFor[[]any]()
)

// exporter converts a JavaScript value into plain Go data that encoding/json
// can serialize. It walks the value itself instead of calling Goja's
// Value.Export, which recurses without cycle detection through Maps and Sets.
// It builds new maps and slices, so the script's own objects are never
// modified.
type exporter struct {
	e     *Engine
	label string
	// promiseErr is returned for a Promise anywhere in the value.
	promiseErr *RunnerError
	// objects keeps one converted value per JavaScript object, so a shared
	// object is read once and becomes one shared Go value.
	objects map[*goja.Object]any
	// active holds the objects being converted, so a cycle is reported
	// instead of being walked forever.
	active map[*goja.Object]struct{}
}

func (e *Engine) newExporter(label string, promiseErr *RunnerError) *exporter {
	return &exporter{e: e, label: label, promiseErr: promiseErr,
		objects: make(map[*goja.Object]any), active: make(map[*goja.Object]struct{})}
}

// export converts value and materializes proxies, at any depth, through their
// enumerable properties. Getters and proxy traps run as JavaScript and may
// throw; the exception propagates unchanged to the caller.
func (x *exporter) export(value goja.Value, depth int) (any, error) {
	if err := x.e.ctx.Err(); err != nil {
		return nil, backendError("exporting %s: %v", x.label, err)
	}
	object, ok := value.(*goja.Object)
	if !ok {
		if value == nil {
			return nil, nil
		}
		return value.Export(), nil
	}
	if previous, ok := x.objects[object]; ok {
		return previous, nil
	}
	if _, ok := x.active[object]; ok {
		return nil, scriptError("%s must not contain a cycle", x.label)
	}
	if depth >= maxExportDepth {
		return nil, scriptError("%s is nested more than %d levels deep", x.label, maxExportDepth)
	}
	x.active[object] = struct{}{}
	result, err := x.exportObjectValue(object, depth)
	if err != nil {
		return nil, err
	}
	delete(x.active, object)
	x.objects[object] = result
	return result, nil
}

func (x *exporter) exportObjectValue(object *goja.Object, depth int) (any, error) {
	switch object.ExportType() {
	case exportTypeProxy:
		return x.exportProxy(object, depth)
	case exportTypePromise:
		return nil, x.promiseErr
	case exportTypeMap:
		// Goja exports a Map as key/value pairs, which JSON.stringify would
		// drop and encoding/json would turn into nested arrays.
		return nil, scriptError("%s must not contain a Map", x.label)
	}
	if _, callable := goja.AssertFunction(object); callable {
		// A function exports as a Go func, which json.Marshal rejects.
		return object.Export(), nil
	}
	switch {
	case object.ClassName() == "Array":
		return x.exportArray(object, depth)
	case object.ExportType() == exportTypeArray:
		// Apart from arrays, only a Set exports as []any: an array of its
		// values. Read the values without exporting them, so they are walked
		// here.
		var items []goja.Value
		if err := x.e.vm.ExportTo(object, &items); err != nil {
			return nil, scriptError("exporting Set in %s: %v", x.label, err)
		}
		values := make([]any, len(items))
		for i, item := range items {
			child, err := x.export(item, depth+1)
			if err != nil {
				return nil, err
			}
			values[i] = child
		}
		return values, nil
	case object.ExportType() == exportTypeObject:
		return x.exportObject(object, depth)
	}
	// Other objects, such as dates, export to values without nested objects.
	return object.Export(), nil
}

func (x *exporter) exportProxy(object *goja.Object, depth int) (any, error) {
	if target := proxyTarget(object.Export().(goja.Proxy)); target != nil {
		if target.ExportType() == exportTypePromise {
			return nil, x.promiseErr
		}
		if target.ExportType() == exportTypeMap {
			return nil, scriptError("%s must not contain a Map", x.label)
		}
		if _, callable := goja.AssertFunction(target); callable {
			return nil, scriptError("%s must not contain a function", x.label)
		}
		if target.ClassName() == "Array" {
			return x.exportArray(object, depth)
		}
	}
	return x.exportObject(object, depth)
}

// exportObject reads the enumerable own properties of a plain object or a
// proxy. Each property is read once.
func (x *exporter) exportObject(object *goja.Object, depth int) (any, error) {
	values := make(map[string]any)
	for _, name := range object.Keys() {
		child, err := x.export(object.Get(name), depth+1)
		if err != nil {
			return nil, err
		}
		values[name] = child
	}
	return values, nil
}

// exportArray reads the elements of an array or array proxy by index. Holes
// become nil, as in Goja's own export.
func (x *exporter) exportArray(object *goja.Object, depth int) (any, error) {
	length := object.Get("length").ToInteger()
	// Grow the slice while reading instead of allocating a length that a
	// proxy trap may have made up.
	values := make([]any, 0, max(0, min(length, 1024)))
	for i := range max(0, length) {
		child, err := x.export(object.Get(strconv.FormatInt(i, 10)), depth+1)
		if err != nil {
			return nil, err
		}
		values = append(values, child)
	}
	return values, nil
}

func proxyTarget(proxy goja.Proxy) *goja.Object {
	target := proxy.Target()
	for target != nil && target.ExportType() == exportTypeProxy {
		target = target.Export().(goja.Proxy).Target()
	}
	return target
}

func (e *Engine) withRuntime(fn func()) error {
	call, _ := goja.AssertFunction(e.vm.ToValue(func(goja.FunctionCall) goja.Value {
		fn()
		return goja.Undefined()
	}))
	_, err := call(goja.Undefined())
	return err
}

func (e *Engine) runFailure(err error) *RunnerError {
	// Goja returns interruptions directly. Unwrapping an Exception may
	// execute JavaScript while inspecting the thrown object.
	_, interrupted := err.(*goja.InterruptedError)
	if e.ctx.Err() == context.DeadlineExceeded || interrupted {
		return timeoutError("execution exceeded the time budget")
	}
	return e.hostErr
}

// hostCall implements tools.call(server, tool, args). It enforces containment,
// forwards to the ToolCaller, and converts the result back to a script value. A
// containment or backend failure aborts the script via a JS throw while
// recording the typed error in hostErr for Run to return.
func (e *Engine) hostCall(call goja.FunctionCall) goja.Value {
	if e.hostErr != nil {
		e.fail(e.hostErr)
	}
	server := call.Argument(0).String()
	tool := call.Argument(1).String()

	a := call.Argument(2)
	hasArgs := a != nil && !goja.IsUndefined(a) && !goja.IsNull(a)

	// Converting strings can run JavaScript that enters another host call and
	// records a fatal error.
	if e.hostErr != nil {
		e.fail(e.hostErr)
	}
	if _, ok := e.allowed[server]; !ok {
		e.fail(scriptError("server %q is not in this toolset's allow-list", server))
	}

	var args map[string]any
	if hasArgs {
		object, _ := a.(*goja.Object)
		if object != nil && object.ExportType() == exportTypeProxy && proxyTarget(object.Export().(goja.Proxy)) == nil {
			e.throwScriptError(scriptError("arguments proxy for %s/%s has been revoked", server, tool))
		}
		if !toolArgumentsObject(object) {
			e.throwScriptError(scriptError("arguments for %s/%s must be an object", server, tool))
		}
		// Materialize proxies at any depth. A throwing getter or trap
		// propagates to the script as its own exception and stays catchable.
		label := fmt.Sprintf("arguments for %s/%s", server, tool)
		converted, err := e.newExporter(label, scriptError("%s must not contain a Promise", label)).export(object, 0)
		if e.hostErr != nil {
			e.fail(e.hostErr)
		}
		if err != nil {
			re, ok := errors.AsType[*RunnerError](err)
			if !ok {
				e.fail(backendError("%v", err))
			}
			if re.Type != ErrorTypeScript {
				e.fail(re)
			}
			e.throwScriptError(re)
		}
		var ok bool
		if args, ok = converted.(map[string]any); !ok {
			e.throwScriptError(scriptError("arguments for %s/%s must be an object", server, tool))
		}
		// Reject values JSON cannot encode (NaN, Infinity, functions) here,
		// so the script can catch it instead of the MCP client failing the
		// run while marshaling the request.
		if _, err := json.Marshal(args); err != nil {
			e.throwScriptError(scriptError("%s are not JSON-serializable: %v", label, err))
		}
	}

	result, err := e.caller.Call(e.ctx, server, tool, args)
	if err != nil {
		if re, ok := errors.AsType[*RunnerError](err); ok {
			if re.Type == ErrorTypeToolUnavailable {
				exception := e.vm.NewTypeError("%s", re.Message)
				_ = exception.DefineDataProperty("name", e.vm.ToValue(string(re.Type)),
					goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_FALSE)
				_ = exception.DefineDataProperty("server", e.vm.ToValue(server), goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
				e.toolErrors[exception] = re
				panic(exception)
			}
			e.fail(re)
		}
		e.fail(backendError("%v", err))
	}
	return e.scriptValue(result)
}

// scriptValue copies a decoded tool result into plain JavaScript objects and
// arrays. Goja would otherwise wrap the Go maps and slices, and assigning a
// value to a wrapped property runs Goja's Value.Export on it, which overflows
// the stack on a Map or Set that contains itself.
func (e *Engine) scriptValue(value any) goja.Value {
	switch v := value.(type) {
	case map[string]any:
		object := e.vm.NewObject()
		for _, name := range slices.Sorted(maps.Keys(v)) {
			_ = object.Set(name, e.scriptValue(v[name]))
		}
		return object
	case []any:
		items := make([]any, len(v))
		for i, child := range v {
			items[i] = e.scriptValue(child)
		}
		return e.vm.NewArray(items...)
	}
	return e.vm.ToValue(value)
}

// toolArgumentsObject reports whether object is an acceptable tool argument: a
// plain object, or a proxy whose innermost target is a plain object.
func toolArgumentsObject(object *goja.Object) bool {
	if object == nil {
		return false
	}
	switch object.ExportType() {
	case exportTypeObject:
		return true
	case exportTypeProxy:
		target := proxyTarget(object.Export().(goja.Proxy))
		return target != nil && target.ExportType() == exportTypeObject
	}
	return false
}

// throwScriptError throws a catchable JavaScript TypeError. If the script does
// not catch it, Run returns re with its type and message unchanged.
func (e *Engine) throwScriptError(re *RunnerError) {
	exception := e.vm.NewTypeError("%s", re.Message)
	e.toolErrors[exception] = re
	panic(exception)
}

// fail records the typed error and throws a JS exception to abort the script.
func (e *Engine) fail(re *RunnerError) {
	e.hostErr = re
	panic(e.vm.ToValue(re.Message))
}
