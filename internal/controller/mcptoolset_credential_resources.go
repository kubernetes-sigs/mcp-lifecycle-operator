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
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode/openshell"
)

// ConditionTypeApproved is True on an MCPBackendCredentialBinding when its
// provider is delegated to the binding namespace and the binding is pinned to
// the current toolset and server.
const ConditionTypeApproved = "Approved"

// Reasons for the MCPBackendCredentialBinding Approved condition.
const (
	ReasonBackendCredentialApproved = "Approved"
	ReasonBackendCredentialPending  = "Pending"
	ReasonBackendCredentialStale    = "ApprovalStale"
	ReasonProviderNotDelegated      = "ProviderNotDelegated"
	ReasonInvalidProviderDelegation = "InvalidProviderDelegation"
	ReasonBackendCredentialInvalid  = "InvalidBinding"
	ReasonBackendCredentialConflict = "Conflict"
)

// errBackendCredentialNotPinned marks a binding whose approval could not be
// recorded yet because of a race or a failed write. It is retried.
var errBackendCredentialNotPinned = errors.New("backend credential binding approval was not recorded")

// errBackendCredentialInvalid marks a binding that does not match the verified
// endpoint of its server or cannot be used with it.
var errBackendCredentialInvalid = errors.New("invalid backend credential binding")

func toolsetForBackendCredentialBinding(_ context.Context, obj client.Object) []reconcile.Request {
	binding := obj.(*mcpv1alpha1.MCPBackendCredentialBinding)
	return []reconcile.Request{{Namespace: binding.Namespace, Name: binding.Spec.Toolset}}
}

// errBackendCredentialLookupUnavailable marks a binding lookup that fails
// because access or the CRD is missing. No watch event reports their return,
// so the toolset is re-checked periodically.
var errBackendCredentialLookupUnavailable = errors.New("backend credential bindings cannot be read")

// errBackendCredentialPending marks a binding whose target server has no
// verified endpoint yet. It grants no credential, and the server stays
// unresolved, so it is never served by a newly provisioned dispatcher.
var errBackendCredentialPending = errors.New("backend credential binding is pending")

// declarativeCredentials is the outcome of reading the declarative bindings of
// a toolset.
type declarativeCredentials struct {
	bindings []backendCredentialBinding
	// unverified names the servers whose binding could not be read because of
	// a retry-class error.
	unverified map[string]bool
	// pending names the servers whose binding waits for a verified endpoint.
	pending []string
	// statusErr reports failed binding status writes. It never relaxes a
	// denial and is retried separately from the credential lookup.
	statusErr error
}

// declarativeBackendCredentials reads bindings live so revocation and recorded
// approvals do not depend on the informer cache catching up. A binding is
// honored only if the gateway Secret delegates its provider to the binding
// namespace. A retry-class error is returned together with the servers whose
// binding could not be read.
func (r *MCPToolsetReconciler) declarativeBackendCredentials(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, endpoints []codemode.Endpoint,
	identities map[string]backendIdentity, legacy []backendCredentialBinding, delegationAnnotation string,
) (out declarativeCredentials, err error) {
	var list mcpv1alpha1.MCPBackendCredentialBindingList
	if err := r.APIReader.List(ctx, &list, client.InNamespace(toolset.Namespace)); err != nil {
		if apierrors.IsForbidden(err) || apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			// Missing access or a missing CRD does not clear on its own. A CRD
			// removed after its REST mapping was cached lists as NotFound.
			return declarativeCredentials{}, fmt.Errorf("%w: listing backend credential bindings: %w", errBackendCredentialLookupUnavailable, err)
		}
		unverified := make(map[string]bool, len(toolset.Spec.Servers))
		for _, server := range toolset.Spec.Servers {
			unverified[server] = true
		}
		return declarativeCredentials{unverified: unverified},
			fmt.Errorf("%w: listing backend credential bindings: %w", errRetryBackendCredentialLookup, err)
	}

	count := make(map[string]int)
	for _, binding := range legacy {
		if binding.Namespace == toolset.Namespace && binding.Toolset == toolset.Name {
			count[binding.Server]++
		}
	}
	var selected []*mcpv1alpha1.MCPBackendCredentialBinding
	var unreferencedErr error
	for i := range list.Items {
		binding := &list.Items[i]
		if binding.Spec.Toolset != toolset.Name {
			continue
		}
		if !slices.Contains(toolset.Spec.Servers, binding.Spec.Server) {
			// A server the toolset no longer references receives no
			// credential, so an earlier approval is not reported as current.
			// The pin is kept for the case that the server is added back.
			unreferencedErr = errors.Join(unreferencedErr, r.setBackendCredentialCondition(ctx, binding, metav1.ConditionFalse,
				ReasonBackendCredentialPending, fmt.Sprintf("MCPServer %q is not referenced by MCPToolset %q", binding.Spec.Server, toolset.Name)))
			continue
		}
		count[binding.Spec.Server]++
		selected = append(selected, binding)
	}
	if unreferencedErr != nil {
		defer func() { out.statusErr = errors.Join(out.statusErr, unreferencedErr) }()
	}
	if conflict, statusErr := r.denyConflictingBackendCredentials(ctx, selected, count); conflict != nil {
		return declarativeCredentials{statusErr: statusErr}, conflict
	}
	if len(selected) == 0 {
		return declarativeCredentials{}, nil
	}

	// A malformed delegation denies declarative bindings only. Toolsets
	// without one never parse it.
	delegations, delegationErr := providerNamespaces(delegationAnnotation)
	if delegationErr != nil {
		log.FromContext(ctx).Error(delegationErr, "denying backend credential bindings: invalid provider delegation on the OpenShell gateway Secret")
	}
	// The cached toolset can lag behind a replacement. Recorded approvals are
	// compared against the live UID.
	var liveToolset mcpv1alpha1.MCPToolset
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(toolset), &liveToolset); err != nil {
		unverified := make(map[string]bool, len(selected))
		for _, resource := range selected {
			unverified[resource.Spec.Server] = true
		}
		return declarativeCredentials{unverified: unverified},
			fmt.Errorf("%w: verifying MCPToolset for its credential bindings: %w", errRetryBackendCredentialLookup, err)
	}
	if liveToolset.UID != toolset.UID || !liveToolset.DeletionTimestamp.IsZero() {
		return declarativeCredentials{}, fmt.Errorf("MCPToolset changed since it was read: %w", errBackendCredentialRevisionChanged)
	}

	result := declarativeCredentials{unverified: make(map[string]bool)}
	// Every binding is checked so that each one reports its own denial. Any
	// denial still withdraws the whole toolset. A pending binding affects only
	// its own server.
	var retryErr error
	var denials []error
	for _, resource := range selected {
		if !resource.DeletionTimestamp.IsZero() {
			denials = append(denials, fmt.Errorf("backend credential binding %q is being deleted", resource.Name))
			continue
		}
		var binding backendCredentialBinding
		var err error
		if delegationErr != nil {
			err = r.denyBackendCredential(ctx, resource, ReasonInvalidProviderDelegation, invalidProviderDelegationMessage, &result)
		} else if !slices.Contains(delegations[resource.Spec.Provider], resource.Namespace) {
			err = r.denyBackendCredential(ctx, resource, ReasonProviderNotDelegated,
				fmt.Sprintf("OpenShell provider %q is not delegated to namespace %q", resource.Spec.Provider, resource.Namespace), &result)
		} else {
			binding, err = r.approvedBackendCredential(ctx, toolset, &liveToolset, resource, endpoints, identities[resource.Spec.Server], &result)
		}
		switch {
		case errors.Is(err, errBackendCredentialNotPinned):
			// No approval was recorded, so no deployed credential is kept
			// for this server, but no new dispatcher is provisioned either.
			retryErr = errors.Join(retryErr, err)
		case errors.Is(err, errRetryBackendCredentialLookup):
			result.unverified[resource.Spec.Server] = true
			retryErr = errors.Join(retryErr, err)
		case errors.Is(err, errBackendCredentialPending):
			result.pending = append(result.pending, resource.Spec.Server)
		case err != nil:
			denials = append(denials, err)
		default:
			result.bindings = append(result.bindings, binding)
		}
	}
	if len(denials) > 0 {
		// A denial is not retry-class, so it is returned without retryErr.
		return declarativeCredentials{statusErr: result.statusErr}, boundedJoinErrors(denials, "more denied credential binding(s)")
	}
	return result, retryErr
}

// denyConflictingBackendCredentials denies every binding of a server that has
// more than one credential binding, so each of them explains the outage. It
// returns the denial and any failed status write.
func (r *MCPToolsetReconciler) denyConflictingBackendCredentials(
	ctx context.Context, selected []*mcpv1alpha1.MCPBackendCredentialBinding, count map[string]int,
) (error, error) {
	var conflicts []string
	var result declarativeCredentials
	for _, resource := range selected {
		if count[resource.Spec.Server] < 2 {
			continue
		}
		if !slices.Contains(conflicts, resource.Spec.Server) {
			conflicts = append(conflicts, resource.Spec.Server)
		}
		_ = r.denyBackendCredential(ctx, resource, ReasonBackendCredentialConflict,
			fmt.Sprintf("MCPServer %q has more than one credential binding in this toolset", resource.Spec.Server), &result)
	}
	if len(conflicts) == 0 {
		return nil, result.statusErr
	}
	parts := make([]error, 0, len(conflicts))
	for _, server := range conflicts {
		parts = append(parts, fmt.Errorf("more than one credential binding for MCPServer %q", server))
	}
	return boundedJoinErrors(parts, "more conflicting server(s)"), result.statusErr
}

// denyBackendCredential reports why no credential is granted and returns the
// denial. The denial never depends on the status write, whose failure is
// recorded in result for a separate retry.
func (r *MCPToolsetReconciler) denyBackendCredential(
	ctx context.Context, resource *mcpv1alpha1.MCPBackendCredentialBinding, reason, message string, result *declarativeCredentials,
) error {
	if err := r.setBackendCredentialCondition(ctx, resource, metav1.ConditionFalse, reason, message); err != nil {
		result.statusErr = errors.Join(result.statusErr, err)
	}
	return fmt.Errorf("backend credential binding %q is not approved: %s", resource.Name, message)
}

func (r *MCPToolsetReconciler) setBackendCredentialCondition(
	ctx context.Context, resource *mcpv1alpha1.MCPBackendCredentialBinding, status metav1.ConditionStatus, reason, message string,
) error {
	if !meta.SetStatusCondition(&resource.Status.Conditions, backendCredentialCondition(resource, status, reason, message)) {
		return nil
	}
	// The resourceVersion from the live list makes this a compare-and-swap.
	if err := r.Status().Update(ctx, resource); err != nil {
		return fmt.Errorf("updating status of backend credential binding %q: %w", resource.Name, err)
	}
	return nil
}

func backendCredentialCondition(
	resource *mcpv1alpha1.MCPBackendCredentialBinding, status metav1.ConditionStatus, reason, message string,
) metav1.Condition {
	return metav1.Condition{
		Type: ConditionTypeApproved, Status: status, Reason: reason, Message: message,
		ObservedGeneration: resource.Generation,
	}
}

// invalidProviderDelegationMessage is the tenant-visible denial for a
// malformed delegation. The parse error names other tenants' providers and
// namespaces, so it is logged by the operator only.
const invalidProviderDelegationMessage = "the operator's provider delegation configuration is invalid; contact the cluster administrator"

const backendCredentialApprovedMessage = "provider is delegated to this namespace and the binding is pinned to the current toolset and server"

func (r *MCPToolsetReconciler) approvedBackendCredential(
	ctx context.Context, toolset, liveToolset *mcpv1alpha1.MCPToolset, resource *mcpv1alpha1.MCPBackendCredentialBinding,
	endpoints []codemode.Endpoint, identity backendIdentity, result *declarativeCredentials,
) (backendCredentialBinding, error) {
	spec := resource.Spec
	binding := backendCredentialBinding{
		Namespace: resource.Namespace, Toolset: spec.Toolset, Server: spec.Server, URL: spec.URL,
		Provider: spec.Provider, TokenEnv: spec.TokenEnv,
	}
	approval := resource.Status.Approval
	if approval == nil {
		var err error
		approval, err = r.pinBackendCredential(ctx, toolset, liveToolset, resource, binding, endpoints, identity)
		switch {
		case errors.Is(err, errBackendCredentialPending):
			if statusErr := r.setBackendCredentialCondition(ctx, resource, metav1.ConditionFalse, ReasonBackendCredentialPending,
				fmt.Sprintf("waiting for MCPServer %q to have a verified endpoint", spec.Server)); statusErr != nil {
				result.statusErr = errors.Join(result.statusErr, statusErr)
			}
			return backendCredentialBinding{}, err
		case errors.Is(err, errBackendCredentialInvalid):
			return backendCredentialBinding{}, r.denyBackendCredential(ctx, resource, ReasonBackendCredentialInvalid, err.Error(), result)
		case err != nil:
			// A race or a failed write while pinning is retried. It never
			// withdraws other servers and never keeps an older credential.
			return backendCredentialBinding{}, fmt.Errorf("%w: %w: %w", errRetryBackendCredentialLookup, errBackendCredentialNotPinned, err)
		}
	} else if approval.ToolsetUID != liveToolset.UID || (identity.UID != "" && approval.ServerUID != identity.UID) {
		return backendCredentialBinding{}, r.denyBackendCredential(ctx, resource, ReasonBackendCredentialStale,
			"the approval was recorded for a previous MCPToolset or MCPServer; delete and recreate the binding to approve the replacement", result)
	} else if identity.UID == "" {
		// The server is missing or not verified for its current spec, so it
		// is unresolved. Its approval is checked again once it resolves.
		if statusErr := r.setBackendCredentialCondition(ctx, resource, metav1.ConditionFalse, ReasonBackendCredentialPending,
			fmt.Sprintf("waiting for MCPServer %q to be available", spec.Server)); statusErr != nil {
			result.statusErr = errors.Join(result.statusErr, statusErr)
		}
		return backendCredentialBinding{}, errBackendCredentialPending
	} else if err := checkResolvedEndpoint(endpoints, binding); err != nil {
		// The pin is kept. The toolset withdraws the credential, so the
		// binding reports why instead of staying approved.
		return backendCredentialBinding{}, r.denyBackendCredential(ctx, resource, ReasonBackendCredentialInvalid, err.Error(), result)
	} else if err := r.setBackendCredentialCondition(ctx, resource, metav1.ConditionTrue, ReasonBackendCredentialApproved, backendCredentialApprovedMessage); err != nil {
		// The approval itself is recorded, so only the report is retried.
		result.statusErr = errors.Join(result.statusErr, err)
	}
	binding.ToolsetUID, binding.ServerUID = approval.ToolsetUID, approval.ServerUID
	return binding, nil
}

func (r *MCPToolsetReconciler) pinBackendCredential(
	ctx context.Context, toolset, liveToolset *mcpv1alpha1.MCPToolset, resource *mcpv1alpha1.MCPBackendCredentialBinding,
	binding backendCredentialBinding, endpoints []codemode.Endpoint, identity backendIdentity,
) (*mcpv1alpha1.MCPBackendCredentialBindingApproval, error) {
	index := slices.IndexFunc(endpoints, func(ep codemode.Endpoint) bool { return ep.Server == binding.Server })
	if index < 0 || identity.UID == "" {
		// The server is unresolved, so it receives no credential and no new
		// dispatcher can serve it.
		return nil, errBackendCredentialPending
	}
	if err := checkResolvedEndpoint(endpoints, binding); err != nil {
		return nil, fmt.Errorf("%w: %w", errBackendCredentialInvalid, err)
	}
	if liveToolset.Generation != toolset.Generation {
		return nil, fmt.Errorf("MCPToolset changed during credential pinning: %w", errBackendCredentialRevisionChanged)
	}
	binding.ToolsetUID, binding.ServerUID = liveToolset.UID, identity.UID
	if err := r.verifyBackendCredentialRevision(ctx, liveToolset.Namespace, binding, identity, false); err != nil {
		// The endpoint was resolved moments ago. A live mismatch means that
		// the server changed since then, which a retry observes.
		return nil, err
	}
	resource.Status.Approval = &mcpv1alpha1.MCPBackendCredentialBindingApproval{
		ToolsetUID: binding.ToolsetUID, ServerUID: binding.ServerUID,
	}
	meta.SetStatusCondition(&resource.Status.Conditions,
		backendCredentialCondition(resource, metav1.ConditionTrue, ReasonBackendCredentialApproved, backendCredentialApprovedMessage))
	// The resourceVersion from the live list makes this a compare-and-swap
	// against concurrent approval, deletion, or replacement of the binding.
	if err := r.Status().Update(ctx, resource); err != nil {
		return nil, fmt.Errorf("%w: storing approval for backend credential binding %q: %w", errRetryBackendCredentialLookup, resource.Name, err)
	}
	return resource.Status.Approval, nil
}

// checkResolvedEndpoint checks that the resolved endpoint of the binding's
// server, if any, has the bound URL and can carry the bound credential. A
// server without a resolved endpoint passes.
func checkResolvedEndpoint(endpoints []codemode.Endpoint, binding backendCredentialBinding) error {
	index := slices.IndexFunc(endpoints, func(ep codemode.Endpoint) bool { return ep.Server == binding.Server })
	if index < 0 {
		return nil
	}
	endpoint := endpoints[index]
	if endpoint.URL != binding.URL {
		return fmt.Errorf("MCPServer %q verified endpoint %q, not %q", binding.Server, endpoint.URL, binding.URL)
	}
	endpoint.Credential = &binding.BackendCredential
	return openshell.ValidateEndpoints([]codemode.Endpoint{endpoint})
}

// boundedError keeps every cause for errors.Is but bounds its message, which
// ends up in a status condition.
type boundedError struct {
	message string
	errs    []error
}

func (e *boundedError) Error() string   { return e.message }
func (e *boundedError) Unwrap() []error { return e.errs }

// boundedJoinErrors joins errs like errors.Join, but its message lists only as
// many complete entries as fit half of a condition message, followed by the
// number of omitted ones. The other half leaves room for context added later.
func boundedJoinErrors(errs []error, omitted string) error {
	parts := make([]string, 0, len(errs))
	for _, err := range errs {
		parts = append(parts, err.Error())
	}
	return &boundedError{message: boundedJoin("", "; ", parts, omitted, maxConditionMessageBytes/2), errs: errs}
}
