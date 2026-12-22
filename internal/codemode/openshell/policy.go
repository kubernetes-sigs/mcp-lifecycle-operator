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

package openshell

import (
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	openv1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

var literalMCPPath = regexp.MustCompile(`^/[a-zA-Z0-9._~/-]*$`)

func sandboxPolicy(endpoints []codemode.Endpoint) (*openv1.SandboxPolicy, error) {
	policy := &openv1.SandboxPolicy{
		Version: 1,
		Filesystem: &openv1.FilesystemPolicy{
			IncludeWorkdir: true,
			ReadOnly:       []string{"/bin", "/usr", "/lib", "/proc", "/dev/urandom", "/etc", "/var/log"},
			ReadWrite:      []string{"/tmp", "/dev/null"},
		},
		Landlock:        &openv1.LandlockPolicy{Compatibility: "hard_requirement"},
		NetworkPolicies: map[string]openv1.NetworkPolicyRule{},
	}
	if len(endpoints) == 0 {
		return policy, nil
	}
	const ruleName = "mcp_allowed"
	rule := openv1.NetworkPolicyRule{
		Name: ruleName, Binaries: []openv1.PolicyNetworkBinary{{Path: runnerPath}},
	}
	seen := make(map[string]int, len(endpoints))
	providers := map[string]struct{}{}
	tokenEnvs := map[string]struct{}{}
	for _, endpoint := range endpoints {
		destination, err := mcpDestination(endpoint.URL)
		if err != nil {
			return nil, fmt.Errorf("invalid endpoint for MCP server %q: %w", endpoint.Server, err)
		}
		if endpoint.Credential != nil {
			if err := configureCredentialedDestination(endpoint, &destination); err != nil {
				return nil, fmt.Errorf("invalid credential binding for MCP server %q: %w", endpoint.Server, err)
			}
			if _, exists := providers[endpoint.Credential.Provider]; exists {
				return nil, fmt.Errorf("OpenShell provider for MCP server %q is already bound to another endpoint", endpoint.Server)
			}
			if _, exists := tokenEnvs[endpoint.Credential.TokenEnv]; exists {
				return nil, fmt.Errorf("credential environment for MCP server %q conflicts with another endpoint", endpoint.Server)
			}
			providers[endpoint.Credential.Provider] = struct{}{}
			tokenEnvs[endpoint.Credential.TokenEnv] = struct{}{}
		}
		key := net.JoinHostPort(destination.Host, strconv.FormatUint(uint64(destination.Port), 10))
		if index, ok := seen[key]; ok {
			if endpoint.Credential != nil || rule.Endpoints[index].CredentialBinding != nil {
				return nil, fmt.Errorf("credential binding for MCP server %q conflicts with another endpoint at the same host and port", endpoint.Server)
			}
			// OpenShell matches by host and port. Preserve passthrough when
			// any URL for this destination uses HTTPS.
			if destination.TLS == openv1.NetworkTLSModeSkip {
				rule.Endpoints[index].TLS = destination.TLS
			}
			continue
		}
		seen[key] = len(rule.Endpoints)
		rule.Endpoints = append(rule.Endpoints, destination)
	}
	policy.NetworkPolicies[ruleName] = rule
	return policy, nil
}

func mcpDestination(rawURL string) (openv1.PolicyNetworkEndpoint, error) {
	endpoint, err := url.Parse(rawURL)
	if err != nil {
		return openv1.PolicyNetworkEndpoint{}, fmt.Errorf("invalid URL")
	}
	host := endpoint.Hostname()
	if len(validation.IsDNS1123Subdomain(host)) > 0 || net.ParseIP(host) != nil || endpoint.User != nil {
		return openv1.PolicyNetworkEndpoint{}, fmt.Errorf("expected a Service DNS name without credentials")
	}
	destination := openv1.PolicyNetworkEndpoint{Host: host}
	var port uint64
	switch endpoint.Scheme {
	case "http":
		port = 80
	case "https":
		port = 443
		// Let the runner verify the backend's certificate end to end.
		// The gateway still enforces the destination and runner binary.
		destination.TLS = openv1.NetworkTLSModeSkip
	default:
		return openv1.PolicyNetworkEndpoint{}, fmt.Errorf("expected an HTTP(S) endpoint")
	}
	if endpoint.Port() != "" {
		port, err = strconv.ParseUint(endpoint.Port(), 10, 16)
		if err != nil || port == 0 {
			return openv1.PolicyNetworkEndpoint{}, fmt.Errorf("invalid endpoint port")
		}
	}
	destination.Port = uint32(port)
	return destination, nil
}

// configureCredentialedDestination scopes the provider and network rule to the
// same literal path. MCP streamable HTTP uses POST for messages and optional
// GET/DELETE for streaming and closing sessions.
func configureCredentialedDestination(endpoint codemode.Endpoint, destination *openv1.PolicyNetworkEndpoint) error {
	if endpoint.CABundle != "" {
		return fmt.Errorf("backend CA bundles require end-to-end TLS and cannot be used with inspected provider authentication")
	}
	parsed, err := url.Parse(endpoint.URL)
	if err != nil || parsed.Scheme != "https" {
		return fmt.Errorf("provider authentication requires HTTPS")
	}
	if parsed.RawPath != "" || parsed.ForceQuery || parsed.RawQuery != "" ||
		strings.Contains(endpoint.URL, "#") || !literalMCPPath.MatchString(parsed.Path) ||
		path.Clean(parsed.Path) != parsed.Path {
		return fmt.Errorf("provider authentication requires an exact canonical MCP path without query, fragment, or non-root trailing slash")
	}
	if err := endpoint.Credential.Validate(); err != nil {
		return err
	}
	destination.Path = parsed.Path
	destination.Protocol = "rest"
	destination.TLS = openv1.NetworkTLSModeUnspecified
	destination.Enforcement = openv1.NetworkEnforcementModeEnforce
	destination.CredentialBinding = &openv1.NetworkCredentialBinding{Provider: endpoint.Credential.Provider}
	for _, method := range []string{"GET", "POST", "DELETE"} {
		destination.Rules = append(destination.Rules, openv1.L7Rule{Allow: &openv1.L7Allow{Method: method, Path: parsed.Path}})
	}
	return nil
}
