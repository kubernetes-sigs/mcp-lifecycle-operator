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
// and returns only the final result or a typed error.
//
// The runner has no OpenShell dependency, so the same image works with any
// sandbox that can run it.
package main
