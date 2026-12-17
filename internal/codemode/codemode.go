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

// Package codemode holds the Code Mode contract that the MCPToolset
// controller, the execute_code dispatcher, the OpenShell executor, and the
// runner share: resolved endpoints, the per-execution RunnerSpec, and the
// runner's environment wire format.
//
// It is a leaf package (it imports neither the controller nor the OpenShell
// executor) so that every Code Mode component can depend on it without an
// import cycle.
package codemode

import (
	"errors"
	"fmt"
	"regexp"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
)

// Endpoint is a resolved MCP server reachable from a sandbox: the toolset-local
// server name and its in-cluster URL (scheme://host:port/path). The JSON tags
// are the wire format used to pass endpoints into the runner (see EnvEndpoints).
type Endpoint struct {
	// Server is the toolset-local name (matches an MCPServer resource name and
	// the name scripts use in tools.call(server, ...)).
	Server string `json:"server"`
	// URL is the in-cluster MCP endpoint URL for the server.
	URL string `json:"url"`
	// CABundle contains only PEM certificates. When present it replaces the
	// system roots for this HTTPS endpoint.
	CABundle string `json:"caBundle,omitempty"`
	// Credential names the OpenShell provider and its placeholder variable.
	Credential *BackendCredential `json:"credential,omitempty"`
}

// BackendCredential is an operator-approved reference to an OpenShell provider.
// The endpoint wire format carries the reference alone.
type BackendCredential struct {
	Provider string `json:"provider"`
	TokenEnv string `json:"tokenEnv"`
}

var backendTokenEnv = regexp.MustCompile(`^MCPLO_TOOL_[A-Z0-9_]+$`)

// Validate checks the provider name and reserves a namespace for its placeholder.
func (c BackendCredential) Validate() error {
	if len(validation.IsDNS1123Subdomain(c.Provider)) != 0 {
		return errors.New("credential provider must be a DNS subdomain")
	}
	if !backendTokenEnv.MatchString(c.TokenEnv) {
		return errors.New("credential token environment variable must use the MCPLO_TOOL_ prefix followed by uppercase letters, digits or underscores")
	}
	return nil
}

// BackendTool is the catalog entry returned by backend discovery.
type BackendTool struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	InputSchema any    `json:"inputSchema,omitempty"`
}

// RunnerSpec is the call-time input for running one script in a fresh sandbox.
type RunnerSpec struct {
	// Namespace is the toolset namespace, used for the sandbox labels.
	// OpenShell may create the execution sandbox in another namespace.
	Namespace string
	// Toolset is the toolset name the execution runs against (labelling/tracing).
	Toolset string
	// RunnerImage is the portable data-plane runner image to run.
	RunnerImage string
	// AllowedEndpoints is the exhaustive set of servers the sandbox may reach.
	// The sandbox network policy and the runner allow only these endpoints, so
	// a script cannot reach a server outside its toolset.
	AllowedEndpoints []Endpoint
	// Code is the submitted script.
	Code string
	// DiscoverTools requests a catalog from one credentialed endpoint.
	DiscoverTools bool
	// DiscoverTool optionally selects one tool and includes its input schema.
	DiscoverTool string
	// Timeout is the per-execution time budget, in whole seconds from 1 to 3600.
	Timeout time.Duration
}

// MaxExecutionTimeout is the largest timeout allowed for one execution.
const MaxExecutionTimeout = time.Hour

// Validate checks the per-execution timeout shared by Code Mode callers.
func (s RunnerSpec) Validate() error {
	if s.Timeout < time.Second || s.Timeout > MaxExecutionTimeout || s.Timeout%time.Second != 0 {
		return fmt.Errorf("execution timeout must be a whole number of seconds between 1 and %d, got %s",
			MaxExecutionTimeout/time.Second, s.Timeout)
	}
	return nil
}

// EnvOpenShellConfigDir tells the dispatcher where the controller mounted the
// operator-level OpenShell gateway Secret. The OpenShell executor reads its
// gateway connection settings from that directory.
const EnvOpenShellConfigDir = "MCPTOOLSET_OPENSHELL_CONFIG_DIR"

// ErrExecutionTimeout reports that the submitted code did not finish within
// its execution timeout. An executor wraps it so that the dispatcher reports a
// TimeoutError rather than a BackendError.
var ErrExecutionTimeout = errors.New("execution exceeded the time budget")

// ErrInputTooLarge reports that the executor cannot deliver the submitted code
// and the runner inputs to a sandbox in one call. An executor returns it before
// it creates a sandbox, and the dispatcher reports an InvalidRequest, because
// the same request can never succeed.
var ErrInputTooLarge = errors.New("code and runner inputs exceed the delivery limit")

// ErrOutputTooLarge reports that the runner's output exceeded the executor's limit.
var ErrOutputTooLarge = errors.New("runner output exceeds the output limit")
