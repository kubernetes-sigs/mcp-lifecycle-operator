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

// Command codemode-dispatcher is the Code Mode dispatcher. It is a small MCP server
// for one MCPToolset and offers three tools. execute_code runs a script in a
// fresh OpenShell sandbox through the OpenShell gateway API and returns only
// its final value. list_toolsets lists the toolset's servers and their tools,
// and describe_tool returns the description and input schema of one tool.
//
// The dispatcher is a separate binary from the operator, so executions never
// run through the reconcile loop and keep working while the operator is down.
package main
