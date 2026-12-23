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
// JSON-serializable. Nested proxies of objects and arrays are sent with their
// enumerable properties. Other arguments, and NaN, Infinity, functions,
// Promises, Maps, Sets, typed arrays, ArrayBuffers, DataViews, proxies of
// other objects, cycles, nesting deeper than 9000 levels, or a JSON encoding
// above 8 MiB in the arguments, raise a catchable ScriptError. The same values in the final result, which is
// converted after the script returns, end the run with a ScriptError the
// script cannot catch. The result budget keeps the whole result envelope
// within the 1 MiB stdout limit of the OpenShell executor. The encoded size
// counts a shared object once per reference, as JSON writes it, and every
// element of an array up to its length, including holes.
// On tools.<server>, the names then, toJSON, constructor, valueOf, toString,
// and toLocaleString read as undefined; a tool with such a name is reachable
// through tools.call.
//
// The value seen by JavaScript is the tool's structured content when present,
// with JSON numbers converted to JavaScript numbers. Every key, including
// __proto__, becomes an own property. A number outside the
// float64 range stays its JSON text as a string. Otherwise, text blocks
// are concatenated in response order with no separator and decoded as one JSON
// value if possible. If the combined text is not JSON, it is returned as a
// string. Non-text blocks, such as images, are ignored. An empty text result
// becomes null. A tool response with isError aborts the script as ScriptError.
//
// The same image works in any sandbox that can run it for uncredentialed
// endpoints. Credentialed discovery and tool calls require OpenShell.
package main
