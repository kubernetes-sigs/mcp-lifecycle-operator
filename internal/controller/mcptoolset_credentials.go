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

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

// Only administrators of the gateway namespace can authorize a credential.
const backendCredentialsAnnotation = "mcp.x-k8s.io/code-mode-backend-credentials"

// providerNamespacesAnnotation on the gateway Secret delegates OpenShell
// providers to the namespaces whose MCPBackendCredentialBinding resources may
// reference them. It holds a JSON object that maps a provider name to a list
// of namespaces. A provider without an entry is not delegated anywhere.
const providerNamespacesAnnotation = "mcp.x-k8s.io/code-mode-provider-namespaces"

type backendCredentialBinding struct {
	Namespace  string    `json:"namespace"`
	Toolset    string    `json:"toolset"`
	ToolsetUID types.UID `json:"toolsetUID"`
	Server     string    `json:"server"`
	ServerUID  types.UID `json:"serverUID"`
	URL        string    `json:"url"`
	codemode.BackendCredential
}

func backendCredentialBindings(annotation string) ([]backendCredentialBinding, error) {
	if annotation == "" {
		return nil, nil
	}
	decoder := json.NewDecoder(strings.NewReader(annotation))
	decoder.DisallowUnknownFields()
	var bindings []backendCredentialBinding
	if err := decoder.Decode(&bindings); err != nil || bindings == nil {
		return nil, fmt.Errorf("%s must be a JSON array of credential bindings", backendCredentialsAnnotation)
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s must contain a single JSON array", backendCredentialsAnnotation)
	}
	for i, binding := range bindings {
		if binding.Namespace == "" || binding.Toolset == "" {
			return nil, fmt.Errorf("backend credential binding %d must specify its namespace and toolset", i+1)
		}
	}
	return bindings, nil
}

// providerNamespaces parses the provider delegation annotation.
func providerNamespaces(annotation string) (map[string][]string, error) {
	if annotation == "" {
		return nil, nil
	}
	invalid := fmt.Errorf("%s must be a single JSON object that maps provider names to lists of namespaces", providerNamespacesAnnotation)
	decoder := json.NewDecoder(strings.NewReader(annotation))
	var delegations map[string][]string
	if err := decoder.Decode(&delegations); err != nil || delegations == nil {
		return nil, invalid
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, invalid
	}
	// Sorted so that the error, which is logged by the operator, is stable.
	for _, provider := range slices.Sorted(maps.Keys(delegations)) {
		if provider == "" {
			return nil, invalid
		}
		for _, namespace := range delegations[provider] {
			if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
				// The precision bounds the diagnostic in the operator log
				// while keeping enough to identify the entry.
				return nil, fmt.Errorf("%s: invalid namespace %.64q for provider %.253q", providerNamespacesAnnotation, namespace, provider)
			}
		}
	}
	return delegations, nil
}

var (
	errRetryBackendCredentialLookup     = errors.New("retry backend credential lookup")
	errBackendCredentialRevisionChanged = errors.New("backend credential revision changed")
)

// keepDeployedCredential reports whether a server keeps the credential that
// its dispatcher deployed while the credential lookup is retried. declarative
// reports whether the dispatcher recorded that credential as coming from an
// MCPBackendCredentialBinding.
type keepDeployedCredential func(server string, deployed *codemode.BackendCredential, declarative bool) bool

// backendCredentials is the credential configuration of a toolset.
type backendCredentials struct {
	// keep selects deployed credentials that are retained during a retry.
	keep keepDeployedCredential
	// declarative names the servers whose credential comes from an
	// MCPBackendCredentialBinding. The dispatcher records them.
	declarative []string
	// pending names the servers whose binding waits for a verified endpoint.
	pending []string
	// statusErr reports failed binding status writes, which are retried
	// without affecting the credentials.
	statusErr error
}

// bindBackendCredentials attaches the approved credentials to the endpoints of
// a toolset. During a retry-class error it also returns which servers keep
// their deployed credential: those whose declarative binding could not be
// read, as long as the dispatcher recorded the credential as declarative and
// its provider is still delegated to the toolset namespace. Credentials from
// the gateway Secret annotation, which is always readable here, follow the
// current annotation exactly.
func (r *MCPToolsetReconciler) bindBackendCredentials(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, endpoints []codemode.Endpoint,
	unresolved []UnresolvedServer, identities map[string]backendIdentity, gateway openShellGatewayConfig,
) (backendCredentials, error) {
	bindings, err := backendCredentialBindings(gateway.bindings)
	if err != nil {
		return backendCredentials{}, err
	}
	declarative, retryErr := r.declarativeBackendCredentials(ctx, toolset, endpoints, identities, bindings, gateway.providerNamespaces)
	result := backendCredentials{pending: declarative.pending, statusErr: declarative.statusErr}
	if retryErr != nil && !errors.Is(retryErr, errRetryBackendCredentialLookup) {
		return result, retryErr
	}
	legacyCount := len(bindings)
	bindings = append(bindings, declarative.bindings...)
	unverified := declarative.unverified
	for i, binding := range bindings {
		if binding.Namespace != toolset.Namespace || binding.Toolset != toolset.Name {
			continue
		}
		// An approved binding replaces the unknown declarative state.
		delete(unverified, binding.Server)
		if binding.Server == "" || binding.ToolsetUID == "" || binding.ServerUID == "" || binding.URL == "" {
			return result, fmt.Errorf("backend credential binding %d must specify its server, UIDs and URL", i+1)
		}
		if !slices.Contains(toolset.Spec.Servers, binding.Server) {
			continue
		}
		if err := binding.Validate(); err != nil {
			// Named by server: an index into the merged list would count the
			// annotation entries of other tenants.
			return result, fmt.Errorf("invalid backend credential binding for MCPServer %q: %w", binding.Server, err)
		}
		if binding.ToolsetUID != toolset.UID {
			return result, errors.New("backend credential binding does not match the current MCPToolset UID")
		}

		identity := identities[binding.Server]
		if identity.UID != binding.ServerUID {
			return result, fmt.Errorf("backend credential binding does not match the current MCPServer %q", binding.Server)
		}
		index := slices.IndexFunc(endpoints, func(ep codemode.Endpoint) bool { return ep.Server == binding.Server })
		outage := slices.IndexFunc(unresolved, func(server UnresolvedServer) bool {
			return server.Server == binding.Server && server.Reason == ResolveReasonNotReady
		})
		if (index < 0 && outage < 0) || (index >= 0 && endpoints[index].URL != binding.URL) {
			return result, fmt.Errorf("backend credential binding for MCPServer %q does not match its verified endpoint", binding.Server)
		}
		if (index >= 0 && endpoints[index].Credential != nil) || (outage >= 0 && unresolved[outage].credential != nil) {
			return result, fmt.Errorf("more than one credential binding for MCPServer %q", binding.Server)
		}
		if err := r.verifyBackendCredentialRevision(ctx, toolset.Namespace, binding, identity, outage >= 0); err != nil {
			if !errors.Is(err, errRetryBackendCredentialLookup) {
				return result, err
			}
			// Finish building the expected configuration for the retention
			// check. A lookup failure prevents provisioning a new dispatcher.
			retryErr = errors.Join(retryErr, err)
		}

		if i >= legacyCount {
			result.declarative = append(result.declarative, binding.Server)
		}
		if index >= 0 {
			endpoints[index].Credential = &binding.BackendCredential
		} else {
			// This reference is used only to compare an existing dispatcher's
			// configuration. Unverified endpoints never provision a dispatcher.
			unresolved[outage].credential = &binding.BackendCredential
			unresolved[outage].credentialURL = binding.URL
		}
	}
	slices.Sort(result.declarative)
	result.keep = keepUnverifiedCredentials(toolset.Namespace, unverified, gateway.providerNamespaces)
	return result, retryErr
}

// keepUnverifiedCredentials keeps the deployed credential of a server whose
// declarative binding could not be read. The delegation was read with the
// gateway Secret, so a revocation applies even while bindings cannot be read.
func keepUnverifiedCredentials(namespace string, unverified map[string]bool, delegationAnnotation string) keepDeployedCredential {
	delegations, delegationErr := providerNamespaces(delegationAnnotation)
	return func(server string, deployed *codemode.BackendCredential, declarative bool) bool {
		if !unverified[server] {
			return false
		}
		if deployed == nil {
			return true
		}
		// A credential from the gateway Secret annotation has no unknown
		// state: the annotation was read and no longer lists it.
		return declarative && delegationErr == nil && slices.Contains(delegations[deployed.Provider], namespace)
	}
}

func (r *MCPToolsetReconciler) verifyBackendCredentialRevision(
	ctx context.Context, namespace string, binding backendCredentialBinding, identity backendIdentity, outage bool,
) error {
	var server mcpv1.MCPServer
	key := client.ObjectKey{Namespace: namespace, Name: binding.Server}
	err := r.APIReader.Get(ctx, key, &server)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: verifying MCPServer %q: %w", errRetryBackendCredentialLookup, binding.Server, err)
	}
	mismatch := fmt.Errorf("backend credential binding does not match the current MCPServer %q", binding.Server)
	if apierrors.IsNotFound(err) || !server.DeletionTimestamp.IsZero() || server.UID != binding.ServerUID {
		return mismatch
	}
	if server.Generation != identity.Generation {
		return fmt.Errorf("MCPServer %q changed since endpoint resolution: %w", binding.Server, errBackendCredentialRevisionChanged)
	}
	verified := meta.FindStatusCondition(server.Status.Conditions, ConditionTypeVerified)
	if verified == nil || verified.ObservedGeneration != server.Generation {
		return mismatch
	}
	switch server.Status.VerifiedEndpointURL {
	case binding.URL:
		if verified.Status == metav1.ConditionTrue || outage {
			return nil
		}
	case "":
		if outage && verified.Status != metav1.ConditionTrue {
			return nil
		}
	}
	return mismatch
}

func equalBackendCredential(a, b *codemode.BackendCredential) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
