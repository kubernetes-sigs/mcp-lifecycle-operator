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

// Command runner is the portable Code Mode data-plane runner. It runs inside
// an OpenShell sandbox and reads the allow-listed MCP endpoints, the submitted
// script, and the timeout. It exposes tools.call(server, tool, args) and the
// tools.<server>.<tool>(args) shorthand to the script and forwards each call as
// an MCP tools/call request to an allow-listed endpoint. It runs the script
// and returns only the final synchronous result or a typed error.
//
// Tool arguments must be an object, or a Proxy of one, and must be
// JSON-serializable. Nested proxies are sent with their enumerable properties.
// Other arguments, and NaN, Infinity, functions, Promises, Maps, cycles, or
// nesting deeper than 9000 levels in the arguments, raise a catchable
// ScriptError. A Promise, Map, cycle, or such nesting in the final result,
// which is converted after the script returns, ends the run with a ScriptError
// the script cannot catch.
// On tools.<server>, the names then, toJSON, constructor, valueOf, toString,
// and toLocaleString read as undefined; a tool with such a name is reachable
// through tools.call.
//
// The value seen by JavaScript is the tool's structured content when present,
// with JSON numbers converted to JavaScript numbers. A number outside the
// float64 range stays its JSON text as a string. Otherwise, text blocks
// are concatenated in response order with no separator and decoded as one JSON
// value if possible. If the combined text is not JSON, it is returned as a
// string. Non-text blocks, such as images, are ignored. An empty text result
// becomes null. A tool response with isError aborts the script as ScriptError.
//
// The same image works in any sandbox that can run it for uncredentialed
// endpoints. Credentialed discovery and tool calls require OpenShell.
package main
