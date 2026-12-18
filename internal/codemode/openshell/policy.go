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
	"strconv"

	openv1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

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
	for _, endpoint := range endpoints {
		destination, err := mcpDestination(endpoint.URL)
		if err != nil {
			return nil, fmt.Errorf("invalid endpoint for MCP server %q: %w", endpoint.Server, err)
		}
		key := net.JoinHostPort(destination.Host, strconv.FormatUint(uint64(destination.Port), 10))
		if index, ok := seen[key]; ok {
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
