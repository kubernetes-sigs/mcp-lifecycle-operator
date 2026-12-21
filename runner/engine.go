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
	"errors"
	"reflect"
	"time"

	"github.com/dop251/goja"
)

// bootstrap wraps every allow-listed server in a Proxy so that
// tools.<server>.<tool>(args) resolves to tools.call(server, tool, args). The
// Proxy resolves tool names at call time, so the runner needs no generated
// code per tool.
const bootstrap = `
(function (servers) {
  servers.forEach(function (s) {
    if (s === 'call') {
      // 'call' is the reserved low-level entrypoint (tools.call(server, tool,
      // args)). A server literally named "call" must not clobber it; it stays
      // reachable via tools.call('call', tool, args).
      return;
    }
    tools[s] = new Proxy({}, {
      get: function (_target, tool) {
        if (typeof tool !== 'string') {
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
			result, resultErr = e.exportResult(val.Export(), make(map[any]any))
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

type resultContainer struct {
	kind reflect.Kind
	data uintptr
	size int
}

// exportResult walks Goja's exported containers and materializes proxies
// through their enumerable properties. Keep shared references and cycles so
// serialization still treats them the same way as other exported data.
func (e *Engine) exportResult(value any, seen map[any]any) (any, error) {
	if err := e.ctx.Err(); err != nil {
		return nil, backendError("exporting result: %v", err)
	}

	var key any
	switch v := value.(type) {
	case *goja.Promise:
		return nil, scriptError("scripts must return a synchronous value")
	case goja.Proxy:
		key = v
	case map[string]any, []any:
		container := reflect.ValueOf(v)
		key = resultContainer{kind: container.Kind(), data: container.Pointer(), size: container.Len()}
	default:
		return value, nil
	}
	if previous, ok := seen[key]; ok {
		return previous, nil
	}
	seen[key] = value

	switch v := value.(type) {
	case goja.Proxy:
		object := e.vm.ToValue(v).(*goja.Object)
		if proxyTargetsArray(v) {
			var items []any
			if err := e.vm.ExportTo(object, &items); err != nil {
				return nil, scriptError("exporting array result: %v", err)
			}
			seen[key] = items
			return e.exportResult(items, seen)
		}
		values := make(map[string]any)
		seen[key] = values
		for _, name := range object.Keys() {
			child, err := e.exportResult(exportProperty(object.Get(name)), seen)
			if err != nil {
				return nil, err
			}
			values[name] = child
		}
		return values, nil
	case map[string]any:
		for name, child := range v {
			result, err := e.exportResult(child, seen)
			if err != nil {
				return nil, err
			}
			v[name] = result
		}
	case []any:
		for i, child := range v {
			result, err := e.exportResult(child, seen)
			if err != nil {
				return nil, err
			}
			v[i] = result
		}
	}
	return value, nil
}

func proxyTargetsArray(proxy goja.Proxy) bool {
	target := proxyTarget(proxy)
	return target != nil && target.ClassName() == "Array"
}

func proxyTarget(proxy goja.Proxy) *goja.Object {
	target := proxy.Target()
	for target != nil && target.ExportType() == reflect.TypeFor[goja.Proxy]() {
		target = target.Export().(goja.Proxy).Target()
	}
	return target
}

func exportProperty(value goja.Value) any {
	if value == nil {
		return nil
	}
	return value.Export()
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

	var args map[string]any
	var exportErr error
	validArgs := true
	if a := call.Argument(2); a != nil && !goja.IsUndefined(a) && !goja.IsNull(a) {
		exported := a.Export()
		args, validArgs = exported.(map[string]any)
		if proxy, ok := exported.(goja.Proxy); ok {
			target := proxyTarget(proxy)
			validArgs = target != nil && target.ExportType() == reflect.TypeFor[map[string]any]()
			if validArgs {
				// Export the proxy's view of the record, including its traps.
				exportErr = e.vm.ExportTo(a, &args)
			}
		}
	}

	// Converting strings and exporting arguments can run JavaScript that
	// enters another host call and records a fatal error.
	if e.hostErr != nil {
		e.fail(e.hostErr)
	}
	if _, ok := e.allowed[server]; !ok {
		e.fail(scriptError("server %q is not in this toolset's allow-list", server))
	}
	if !validArgs {
		e.fail(scriptError("arguments for %s/%s must be an object", server, tool))
	}
	if exportErr != nil {
		e.fail(scriptError("exporting arguments for %s/%s: %v", server, tool, exportErr))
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
	return e.vm.ToValue(result)
}

// fail records the typed error and throws a JS exception to abort the script.
func (e *Engine) fail(re *RunnerError) {
	e.hostErr = re
	panic(e.vm.ToValue(re.Message))
}
