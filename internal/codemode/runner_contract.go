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

package codemode

import (
	"encoding/json"
	"fmt"
)

const (
	// DispatcherAudience is the audience callers use when requesting a short-lived token.
	DispatcherAudience = "mcp.x-k8s.io/codemode-dispatcher"
	// EnvDispatcherTLSDir locates the dispatcher's HTTPS certificate and key.
	EnvDispatcherTLSDir = "MCPTOOLSET_TLS_DIR"
)

// Runner wire-contract environment variable names. The OpenShell executor
// injects these into the sandbox and the runner reads them. Keeping the names
// here gives the producer and the consumer a single source of truth.
const (
	// EnvEndpoints is a JSON array of Endpoint objects: the exhaustive allow-list
	// of servers the sandbox may reach. Any server not in this list is
	// unreachable.
	EnvEndpoints = "CODEMODE_ENDPOINTS"
	// EnvCode is the submitted script.
	EnvCode = "CODEMODE_CODE"
	// EnvDiscoverTools selects the fixed discovery operation when set to "1".
	EnvDiscoverTools = "CODEMODE_DISCOVER_TOOLS"
	// EnvDiscoverTool optionally selects one tool for the discovery operation.
	EnvDiscoverTool = "CODEMODE_DISCOVER_TOOL"
	// EnvTimeoutSeconds is the per-execution time budget, in seconds.
	EnvTimeoutSeconds = "CODEMODE_TIMEOUT_SECONDS"
)

// MarshalEndpoints encodes an allow-list of endpoints into the JSON wire format
// carried by EnvEndpoints.
func MarshalEndpoints(endpoints []Endpoint) (string, error) {
	b, err := json.Marshal(endpoints)
	if err != nil {
		return "", fmt.Errorf("marshaling endpoints: %w", err)
	}
	return string(b), nil
}

// UnmarshalEndpoints decodes the EnvEndpoints wire format back into endpoints.
func UnmarshalEndpoints(s string) ([]Endpoint, error) {
	if s == "" {
		return nil, nil
	}
	var endpoints []Endpoint
	if err := json.Unmarshal([]byte(s), &endpoints); err != nil {
		return nil, fmt.Errorf("unmarshaling endpoints: %w", err)
	}
	return endpoints, nil
}
