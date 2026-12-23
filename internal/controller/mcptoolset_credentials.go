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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode/openshell"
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

// legacyBindingScope names the toolsets that an invalid gateway Secret
// annotation entry may have been meant for. An empty field matches any value.
type legacyBindingScope struct {
	namespace, toolset string
	// err describes the entry without its position, which would count the
	// entries of other tenants.
	err error
}

func (s legacyBindingScope) matches(namespace, toolset string) bool {
	return (s.namespace == "" || s.namespace == namespace) && (s.toolset == "" || s.toolset == toolset)
}

// exact reports whether the scope names exactly one toolset.
func (s legacyBindingScope) exact() bool {
	return s.namespace != "" && s.toolset != ""
}

// backendCredentialBindings parses the gateway Secret annotation. It returns
// the valid entries, the scopes of the invalid ones, and an error that
// describes every invalid entry for the operator log. An annotation that is
// not a single JSON array may have been meant for any toolset.
func backendCredentialBindings(annotation string) ([]backendCredentialBinding, []legacyBindingScope, error) {
	if annotation == "" {
		return nil, nil, nil
	}
	anyToolset := []legacyBindingScope{{err: errors.New("the annotation is not a single JSON array")}}
	decoder := json.NewDecoder(strings.NewReader(annotation))
	var entries []json.RawMessage
	if err := decoder.Decode(&entries); err != nil || entries == nil {
		return nil, anyToolset, fmt.Errorf("%s must be a JSON array of credential bindings", backendCredentialsAnnotation)
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, anyToolset, fmt.Errorf("%s must contain a single JSON array", backendCredentialsAnnotation)
	}
	var bindings []backendCredentialBinding
	var invalid []legacyBindingScope
	var errs []error
	for i, entry := range entries {
		binding, err := decodeBackendCredentialBinding(entry)
		if err != nil {
			scope := legacyEntryScope(entry)
			scope.err = err
			invalid = append(invalid, scope)
			errs = append(errs, fmt.Errorf("%s entry %d: %w", backendCredentialsAnnotation, i+1, err))
			continue
		}
		bindings = append(bindings, binding)
	}
	return bindings, invalid, errors.Join(errs...)
}

// decodeBackendCredentialBinding decodes and validates one annotation entry.
// The URL is checked here so that a malformed one is reported once instead of
// failing every dispatcher rollout.
func decodeBackendCredentialBinding(entry json.RawMessage) (backendCredentialBinding, error) {
	decoder := json.NewDecoder(bytes.NewReader(entry))
	decoder.DisallowUnknownFields()
	var binding backendCredentialBinding
	if err := decoder.Decode(&binding); err != nil {
		return backendCredentialBinding{}, errors.New("must be an object with only the documented fields, each of the documented type")
	}
	if binding.Namespace == "" || binding.Toolset == "" || binding.Server == "" ||
		binding.ToolsetUID == "" || binding.ServerUID == "" || binding.URL == "" {
		return backendCredentialBinding{}, errors.New("must specify its namespace, toolset, server, UIDs and URL")
	}
	if err := binding.Validate(); err != nil {
		return backendCredentialBinding{}, err
	}
	endpoint := codemode.Endpoint{Server: binding.Server, URL: binding.URL, Credential: &binding.BackendCredential}
	if err := openshell.ValidateEndpoints([]codemode.Endpoint{endpoint}); err != nil {
		return backendCredentialBinding{}, err
	}
	return binding, nil
}

// legacyEntryScope reads the target of an invalid entry as far as possible.
// It matches field names case-insensitively, as a valid entry does, and a
// target field narrows the scope only if every copy of it is the same string.
// A field of the wrong type or with conflicting duplicates matches any value
// while the other field still applies, so the scope is never narrower than
// the target the entry could have had. An entry that is not an object matches
// every toolset.
func legacyEntryScope(entry json.RawMessage) legacyBindingScope {
	decoder := json.NewDecoder(bytes.NewReader(entry))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return legacyBindingScope{}
	}
	var namespace, toolset legacyTargetField
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return legacyBindingScope{}
		}
		key, _ := token.(string)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return legacyBindingScope{}
		}
		switch {
		case strings.EqualFold(key, "namespace"):
			namespace.add(value)
		case strings.EqualFold(key, "toolset"):
			toolset.add(value)
		}
	}
	return legacyBindingScope{namespace: namespace.target(), toolset: toolset.target()}
}

// legacyTargetField collects the copies of one target field of an invalid
// annotation entry.
type legacyTargetField struct {
	value         string
	seen, unknown bool
}

func (f *legacyTargetField) add(raw json.RawMessage) {
	var value string
	if json.Unmarshal(raw, &value) != nil || (f.seen && value != f.value) {
		f.unknown = true
	}
	f.value, f.seen = value, true
}

// target returns the field value, or "", which matches any value, if the
// field is absent, not a string, or has conflicting copies.
func (f legacyTargetField) target() string {
	if f.unknown {
		return ""
	}
	return f.value
}

// invalidLegacyBindingDenial denies a toolset that an invalid annotation entry
// may apply to. The details can name other tenants' backends, so the toolset
// sees them only for an entry that names exactly this toolset. An entry that
// may apply to the toolset without naming it adds the generic notice and
// keeps the details of the entries that do name it.
func invalidLegacyBindingDenial(invalid []legacyBindingScope, toolset *mcpv1alpha1.MCPToolset) error {
	var own []error
	generic := false
	for _, scope := range invalid {
		if !scope.matches(toolset.Namespace, toolset.Name) {
			continue
		}
		if !scope.exact() {
			generic = true
			continue
		}
		own = append(own, scope.err)
	}
	if len(own) == 0 {
		if generic {
			return errors.New(invalidLegacyBindingsMessage)
		}
		return nil
	}
	details := fmt.Errorf("invalid backend credential binding for this toolset in the operator's gateway configuration: %w",
		boundedJoinErrors(own, "more invalid entries"))
	if generic {
		// The notice comes first so that a truncated message keeps it.
		return fmt.Errorf("%s; %w", invalidLegacyBindingsMessage, details)
	}
	return details
}

// invalidLegacyBindingsMessage is the tenant-visible denial for an invalid
// annotation entry that may belong to another toolset.
const invalidLegacyBindingsMessage = "the operator's backend credential configuration has an invalid entry that may apply to this toolset; contact the cluster administrator"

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

// backendCredentialState is the reconciler state of credential handling.
type backendCredentialState struct {
	// bindingWatchMissing is set when the MCPBackendCredentialBinding CRD was
	// not installed at startup, so binding changes raise no events.
	bindingWatchMissing bool

	mu sync.Mutex
	// loggedInvalid holds the digest of the last invalid value logged for
	// each annotation, so that a broken annotation is logged once per change
	// instead of on every reconcile.
	loggedInvalid map[string][sha256.Size]byte
}

// logInvalidAnnotation logs err for an invalid operator annotation once per
// annotation value. A valid value resets the record.
func (s *backendCredentialState) logInvalidAnnotation(ctx context.Context, annotation, value string, err error, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.loggedInvalid, annotation)
		return
	}
	digest := sha256.Sum256([]byte(value))
	if logged, ok := s.loggedInvalid[annotation]; ok && logged == digest {
		return
	}
	if s.loggedInvalid == nil {
		s.loggedInvalid = make(map[string][sha256.Size]byte)
	}
	s.loggedInvalid[annotation] = digest
	log.FromContext(ctx).Error(err, msg, "annotation", annotation)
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
	// statusErr reports binding status work that failed, a failed write or a
	// failed read for the report. It is retried without affecting the
	// credentials.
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
	bindings, invalid, parseErr := backendCredentialBindings(gateway.bindings)
	r.credentialState.logInvalidAnnotation(ctx, backendCredentialsAnnotation, gateway.bindings, parseErr,
		"denying toolsets that invalid backend credential entries on the OpenShell gateway Secret may apply to")
	// An invalid entry denies only the toolsets it may have been meant for.
	if denial := invalidLegacyBindingDenial(invalid, toolset); denial != nil {
		return backendCredentials{}, denial
	}
	declarative, retryErr := r.declarativeBackendCredentials(ctx, toolset, endpoints, identities, bindings, gateway.providerNamespaces)
	result := backendCredentials{pending: declarative.pending, statusErr: declarative.statusErr}
	if retryErr != nil && !errors.Is(retryErr, errRetryBackendCredentialLookup) {
		return result, retryErr
	}
	legacyCount := len(bindings)
	bindings = append(bindings, declarative.bindings...)
	unverified := declarative.unverified
	shared := sharedCredentialChecker()
	for i, binding := range bindings {
		if binding.Namespace != toolset.Namespace || binding.Toolset != toolset.Name {
			continue
		}
		// An approved binding replaces the unknown declarative state.
		delete(unverified, binding.Server)
		if !slices.Contains(toolset.Spec.Servers, binding.Server) {
			continue
		}
		if err := shared(binding.BackendCredential); err != nil {
			// OpenShell cannot serve it, and it does not clear without a
			// change, so it is not retried.
			return result, err
		}
		if binding.ToolsetUID != toolset.UID {
			return result, errors.New("backend credential binding does not match the current MCPToolset UID")
		}

		identity := identities[binding.Server]
		if identity.UID == "" {
			// The server is missing, being deleted, or not verified for its
			// current spec, so it is unresolved and receives no credential.
			// Its binding is checked again once it resolves.
			result.pending = append(result.pending, binding.Server)
			continue
		}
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
		if err := checkResolvedEndpoint(endpoints, binding); err != nil {
			// For example a CA bundle that provider authentication cannot
			// use. It does not clear without a change, so it is not retried.
			return result, fmt.Errorf("backend credential binding for MCPServer %q cannot be used with its verified endpoint: %w", binding.Server, err)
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
	if err := checkCredentialedEndpoints(endpoints); err != nil {
		// It does not clear without a change, so it is not retried.
		return result, err
	}
	slices.Sort(result.declarative)
	slices.Sort(result.pending)
	result.pending = slices.Compact(result.pending)
	result.keep = keepUnverifiedCredentials(toolset.Namespace, unverified, declarative.retainable, gateway.providerNamespaces)
	return result, retryErr
}

// checkCredentialedEndpoints checks the verified endpoints together with their
// credentials. Each credential was checked with its own endpoint, but OpenShell
// also rejects, for example, a credentialed endpoint that shares its host and
// port with another endpoint. Endpoints that are invalid without any
// credential are left to the endpoint validation of the toolset.
func checkCredentialedEndpoints(endpoints []codemode.Endpoint) error {
	err := openshell.ValidateEndpoints(endpoints)
	if err == nil {
		return nil
	}
	plain := slices.Clone(endpoints)
	for i := range plain {
		plain[i].Credential = nil
	}
	if openshell.ValidateEndpoints(plain) != nil {
		return nil
	}
	return fmt.Errorf("backend credential bindings cannot be used together with the verified endpoints: %w", err)
}

// sharedCredentialChecker returns a check that fails for a credential whose
// OpenShell provider or token environment variable an earlier credential of
// the same toolset already uses.
func sharedCredentialChecker() func(codemode.BackendCredential) error {
	providers, tokenEnvs := map[string]bool{}, map[string]bool{}
	return func(credential codemode.BackendCredential) error {
		if providers[credential.Provider] {
			return fmt.Errorf("more than one credential binding uses OpenShell provider %q", credential.Provider)
		}
		if tokenEnvs[credential.TokenEnv] {
			return fmt.Errorf("more than one credential binding uses token environment variable %q", credential.TokenEnv)
		}
		providers[credential.Provider], tokenEnvs[credential.TokenEnv] = true, true
		return nil
	}
}

// keepUnverifiedCredentials keeps the deployed credential of a server whose
// declarative binding could not be read. The delegation was read with the
// gateway Secret, so a revocation applies even while bindings cannot be read.
// A server listed in retainable keeps only one of the listed credentials.
func keepUnverifiedCredentials(
	namespace string, unverified map[string]bool, retainable map[string][]codemode.BackendCredential, delegationAnnotation string,
) keepDeployedCredential {
	delegations, delegationErr := providerNamespaces(delegationAnnotation)
	return func(server string, deployed *codemode.BackendCredential, declarative bool) bool {
		if !unverified[server] {
			return false
		}
		if deployed == nil {
			return true
		}
		if allowed, restricted := retainable[server]; restricted && !slices.Contains(allowed, *deployed) {
			return false
		}
		// A credential from the gateway Secret annotation has no unknown
		// state: the annotation was read and no longer lists it.
		return declarative && delegationErr == nil && slices.Contains(delegations[deployed.Provider], namespace)
	}
}

// verifyBackendCredentialRevision confirms live that the server of a binding
// is the one whose endpoint was resolved. outage reports that the resolved
// copy had no verified endpoint. The live status can be ahead of that copy at
// the same generation: a lost verification is retried rather than reported as
// a mismatch, and during an outage a server that is still not verified keeps
// matching as long as it verifies no other URL.
func (r *MCPToolsetReconciler) verifyBackendCredentialRevision(
	ctx context.Context, namespace string, binding backendCredentialBinding, identity backendIdentity, outage bool,
) error {
	var server mcpv1.MCPServer
	key := client.ObjectKey{Namespace: namespace, Name: binding.Server}
	err := r.APIReader.Get(ctx, key, &server)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: verifying MCPServer %q: %w", errRetryBackendCredentialLookup, binding.Server, err)
	}
	changed := fmt.Errorf("MCPServer %q changed since endpoint resolution: %w", binding.Server, errBackendCredentialRevisionChanged)
	if apierrors.IsNotFound(err) || !server.DeletionTimestamp.IsZero() {
		// The resolved copy still showed the server. Once it catches up, the
		// server is unresolved and the binding waits for it.
		return changed
	}
	mismatch := fmt.Errorf("backend credential binding does not match the current MCPServer %q", binding.Server)
	if server.UID != binding.ServerUID {
		return mismatch
	}
	if server.Generation != identity.Generation {
		return changed
	}
	verified := meta.FindStatusCondition(server.Status.Conditions, ConditionTypeVerified)
	liveURL := server.Status.VerifiedEndpointURL
	current := verified != nil && verified.ObservedGeneration == server.Generation &&
		verified.Status == metav1.ConditionTrue && liveURL != ""
	switch {
	case liveURL != "" && liveURL != binding.URL:
		return mismatch
	case current, outage:
		return nil
	default:
		return fmt.Errorf("%w: MCPServer %q is no longer verified", errRetryBackendCredentialLookup, binding.Server)
	}
}

func equalBackendCredential(a, b *codemode.BackendCredential) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
