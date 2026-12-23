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
	"math"
	"reflect"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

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

	// isView is the built-in ArrayBuffer.isView, read before any script
	// runs, so a script cannot replace it. It identifies typed arrays and
	// DataViews by their internal slots.
	isView goja.Callable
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
	isView, ok := goja.AssertFunction(e.vm.Get("ArrayBuffer").ToObject(e.vm).Get("isView"))
	if !ok {
		return nil, errors.New("ArrayBuffer.isView is not a function")
	}
	e.isView = isView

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
			var converted exported
			converted, resultErr = e.newExporter("result", scriptError("scripts must return a synchronous value"),
				maxResultBytes).export(val, 0)
			result = converted.value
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

// Export size budgets, in JSON-encoded bytes. The exporter keeps shared
// references, and encoding/json writes every reference in full, so a small
// object graph can encode to an exponential size that json.Marshal cannot be
// interrupted while writing. The exporter therefore adds up the encoded size
// of every reference, counting a shared object once per reference, and stops
// at the budget. The sizes follow encoding/json, including its escapes.
const (
	// maxArgumentBytes bounds the arguments of one tool call. It is several
	// times the size of the largest Kubernetes object that etcd stores.
	maxArgumentBytes = 8 << 20
	// maxResultBytes bounds the final result so that the result envelope
	// written by writeEnvelope, {"result":...} and a newline, stays within the
	// 1 MiB stdout limit of the OpenShell executor.
	maxResultBytes = int64(1<<20 - len(`{"result":}`+"\n"))
)

var (
	exportTypeProxy   = reflect.TypeFor[goja.Proxy]()
	exportTypePromise = reflect.TypeFor[*goja.Promise]()
	exportTypeBuffer  = reflect.TypeFor[goja.ArrayBuffer]()
	exportTypeMap     = reflect.TypeFor[[][2]any]()
	exportTypeObject  = reflect.TypeFor[map[string]any]()
	exportTypeArray   = reflect.TypeFor[[]any]()
)

// classArray is the class name of JavaScript arrays.
const classArray = "Array"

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
	// maxBytes is the budget for the estimated encoded size of the value.
	maxBytes int64
	// objects keeps one converted value per JavaScript object, so a shared
	// object is read once and becomes one shared Go value.
	objects map[*goja.Object]exported
	// active holds the objects being converted, so a cycle is reported
	// instead of being walked forever.
	active map[*goja.Object]struct{}
}

// exported is a converted value with the measurements of its subtree, so a
// shared object is checked against the depth and size budgets wherever it is
// referenced.
type exported struct {
	value any
	// height is the number of object levels in the value, counting the value
	// itself. A primitive has height 0.
	height int
	// size is the estimated encoded size of the value in bytes.
	size int64
}

func (e *Engine) newExporter(label string, promiseErr *RunnerError, maxBytes int64) *exporter {
	return &exporter{e: e, label: label, promiseErr: promiseErr, maxBytes: maxBytes,
		objects: make(map[*goja.Object]exported), active: make(map[*goja.Object]struct{})}
}

// export converts value and materializes proxies, at any depth, through their
// enumerable properties. Getters and proxy traps run as JavaScript and may
// throw; the exception propagates unchanged to the caller.
func (x *exporter) export(value goja.Value, depth int) (exported, error) {
	if err := x.e.ctx.Err(); err != nil {
		return exported{}, backendError("exporting %s: %v", x.label, err)
	}
	object, ok := value.(*goja.Object)
	if !ok {
		if value == nil {
			return exported{size: int64(len("null"))}, nil
		}
		return x.exportPrimitive(value.Export())
	}
	if previous, ok := x.objects[object]; ok {
		// A shared object was measured when it was first converted. Check its
		// subtree against the depth remaining at this reference.
		if depth+previous.height > maxExportDepth {
			return exported{}, x.depthError()
		}
		return previous, nil
	}
	if _, ok := x.active[object]; ok {
		return exported{}, scriptError("%s must not contain a cycle", x.label)
	}
	if depth >= maxExportDepth {
		return exported{}, x.depthError()
	}
	x.active[object] = struct{}{}
	result, err := x.exportObjectValue(object, depth)
	if err != nil {
		return exported{}, err
	}
	delete(x.active, object)
	x.objects[object] = result
	return result, nil
}

func (x *exporter) depthError() *RunnerError {
	return scriptError("%s is nested more than %d levels deep", x.label, maxExportDepth)
}

func (x *exporter) sizeError() *RunnerError {
	return scriptError("%s: JSON encoding exceeds %d bytes", x.label, x.maxBytes)
}

// exportPrimitive measures an exported primitive and rejects the numbers that
// JSON cannot encode.
func (x *exporter) exportPrimitive(value any) (exported, error) {
	var size int
	switch v := value.(type) {
	case nil:
		size = len("null")
	case bool:
		size = len(strconv.FormatBool(v))
	case int64:
		size = len(strconv.FormatInt(v, 10))
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return exported{}, scriptError("%s must not contain NaN or Infinity", x.label)
		}
		size = floatSize(v)
	case string:
		size = stringSize(v)
	default:
		return x.exportOpaque(value)
	}
	result := exported{value: value, size: int64(size)}
	if result.size > x.maxBytes {
		return exported{}, x.sizeError()
	}
	return result, nil
}

// exportOpaque measures a value that Goja exports without nested objects, such
// as a date, by encoding it once. Goja exports these values as copies, so the
// script cannot change them after they were measured. Typed arrays, which
// export as slices that share the script's buffer, are rejected before.
func (x *exporter) exportOpaque(value any) (exported, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return exported{}, scriptError("%s contains a value that is not JSON-serializable: %v", x.label, err)
	}
	if int64(len(data)) > x.maxBytes {
		return exported{}, x.sizeError()
	}
	return exported{value: value, size: int64(len(data))}, nil
}

// floatSize returns the length of f as encoding/json writes it: in exponent
// form for very small or large magnitudes, without a leading zero in the
// exponent.
func floatSize(f float64) int {
	format := byte('f')
	if abs := math.Abs(f); abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}
	b := strconv.AppendFloat(make([]byte, 0, 32), f, format, -1, 64)
	if n := len(b); format == 'e' && n >= 4 && b[n-4] == 'e' && b[n-3] == '-' && b[n-2] == '0' {
		return n - 1
	}
	return len(b)
}

// stringSize returns the length of s as encoding/json writes it, with quotes
// and escapes. HTML characters, control characters other than the short
// escapes, U+2028, U+2029, and invalid UTF-8 bytes become six-byte escapes.
func stringSize(s string) int {
	size := len(`""`)
	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			switch {
			case c == '"' || c == '\\' || c == '\b' || c == '\f' || c == '\n' || c == '\r' || c == '\t':
				size += 2
			case c < 0x20 || c == '<' || c == '>' || c == '&':
				size += len(`\u0000`)
			default:
				size++
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && width == 1:
			size += len(`\ufffd`)
		case r == '\u2028' || r == '\u2029':
			size += len(`\u2028`)
		default:
			size += width
		}
		i += width
	}
	return size
}

func (x *exporter) exportObjectValue(object *goja.Object, depth int) (exported, error) {
	if object.ExportType() == exportTypeProxy {
		target := proxyTarget(object.Export().(goja.Proxy))
		if target == nil {
			return exported{}, scriptError("%s must not contain a revoked Proxy", x.label)
		}
		if err := x.checkSupported(target); err != nil {
			return exported{}, err
		}
		switch {
		case target.ClassName() == classArray:
			return x.exportArray(object, depth)
		case plainObject(target):
			return x.exportObject(object, depth)
		}
		// Reading the proxy's properties would not match how the target
		// itself is exported.
		return exported{}, scriptError("%s must not contain a Proxy of a %s", x.label, target.ClassName())
	}
	if err := x.checkSupported(object); err != nil {
		return exported{}, err
	}
	switch {
	case object.ClassName() == classArray:
		return x.exportArray(object, depth)
	case plainObject(object):
		return x.exportObject(object, depth)
	}
	// Other objects, such as dates, export to values without nested objects.
	return x.exportOpaque(object.Export())
}

// checkSupported rejects the objects that have no faithful JSON form. JSON.stringify
// drops functions, turns Maps, Sets, ArrayBuffers, and DataViews into empty
// objects, turns typed arrays into objects keyed by index, and cannot wait for
// a Promise. A typed array also exports as a slice that shares the script's
// buffer, so a getter that runs later could change it after it was measured.
func (x *exporter) checkSupported(object *goja.Object) error {
	switch {
	case object.ExportType() == exportTypePromise:
		return x.promiseErr
	case object.ExportType() == exportTypeMap:
		return scriptError("%s must not contain a Map", x.label)
	case object.ExportType() == exportTypeArray && object.ClassName() != classArray:
		// Apart from arrays, only a Set exports as []any.
		return scriptError("%s must not contain a Set", x.label)
	case object.ExportType() == exportTypeBuffer:
		return scriptError("%s must not contain an ArrayBuffer", x.label)
	}
	if _, callable := goja.AssertFunction(object); callable {
		return scriptError("%s must not contain a function", x.label)
	}
	view, err := x.e.isView(goja.Undefined(), object)
	if err != nil {
		return err
	}
	if view.ToBoolean() {
		// Typed arrays export as typed slices, a DataView as a map.
		if object.ExportType().Kind() == reflect.Slice {
			return scriptError("%s must not contain a typed array", x.label)
		}
		return scriptError("%s must not contain a DataView", x.label)
	}
	return nil
}

// exportObject reads the enumerable own properties of a plain object or a
// proxy. Each property is read once.
func (x *exporter) exportObject(object *goja.Object, depth int) (exported, error) {
	values := make(map[string]any)
	result := exported{value: values, height: 1, size: int64(len("{}"))}
	for i, name := range object.Keys() {
		child, err := x.export(object.Get(name), depth+1)
		if err != nil {
			return exported{}, err
		}
		values[name] = child.value
		result.height = max(result.height, child.height+1)
		// The quoted key, the colon, and a separating comma.
		result.size += int64(stringSize(name)+len(":")+min(i, 1)) + child.size
		if result.size > x.maxBytes {
			return exported{}, x.sizeError()
		}
	}
	return result, nil
}

// exportArray reads the elements of an array or array proxy by index. Holes
// become nil, as in Goja's own export.
func (x *exporter) exportArray(object *goja.Object, depth int) (exported, error) {
	length := max(0, object.Get("length").ToInteger())
	// Every element encodes to at least one byte plus a separator, so a
	// longer array, such as a sparse one, cannot fit the budget.
	if length > x.maxBytes/2 {
		return exported{}, x.sizeError()
	}
	// Grow the slice while reading instead of allocating a length that a
	// proxy trap may have made up.
	values := make([]any, 0, min(length, 1024))
	result := exported{height: 1, size: int64(len("[]"))}
	for i := range length {
		child, err := x.export(object.Get(strconv.FormatInt(i, 10)), depth+1)
		if err != nil {
			return exported{}, err
		}
		values = append(values, child.value)
		result.height = max(result.height, child.height+1)
		result.size += min(i, 1) + child.size
		if result.size > x.maxBytes {
			return exported{}, x.sizeError()
		}
	}
	result.value = values
	return result, nil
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
		converted, err := e.newExporter(label, scriptError("%s must not contain a Promise", label), maxArgumentBytes).
			export(object, 0)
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
		if args, ok = converted.value.(map[string]any); !ok {
			e.throwScriptError(scriptError("arguments for %s/%s must be an object", server, tool))
		}
		// The exporter rejects values JSON cannot encode and bounds the
		// encoded size. Marshal once more so that any value it missed, or a
		// size it measured wrong, raises a catchable error instead of failing
		// the run in the MCP client or sending more than the budget.
		data, err := json.Marshal(args)
		if err != nil {
			e.throwScriptError(scriptError("%s are not JSON-serializable: %v", label, err))
		}
		if int64(len(data)) > maxArgumentBytes {
			e.throwScriptError(scriptError("%s: JSON encoding exceeds %d bytes", label, int64(maxArgumentBytes)))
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
			// Define each key as an own property. Set would pass a
			// "__proto__" key to the inherited accessor, which replaces the
			// prototype or drops the value.
			_ = object.DefineDataProperty(name, e.scriptValue(v[name]),
				goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE)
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
	if object.ExportType() == exportTypeProxy {
		object = proxyTarget(object.Export().(goja.Proxy))
	}
	return plainObject(object)
}

// plainObject reports whether object exports as a JavaScript object with
// properties, as opposed to an array, function, Map, Set, Promise, proxy, or a
// value such as a date.
func plainObject(object *goja.Object) bool {
	return object != nil && object.ExportType() == exportTypeObject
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
