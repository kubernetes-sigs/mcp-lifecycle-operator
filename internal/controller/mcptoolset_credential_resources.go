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
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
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
	ReasonBackendCredentialDeleting = "Deleting"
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

// watchBackendCredentialBindings adds the binding watch if the binding CRD is
// installed. Without it, the controller still starts: toolsets without a
// binding are unaffected, and no binding is honored until a restart.
func (r *MCPToolsetReconciler) watchBackendCredentialBindings(mgr ctrl.Manager, b *builder.Builder) {
	gvk := mcpv1alpha1.GroupVersion.WithKind("MCPBackendCredentialBinding")
	if _, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); meta.IsNoMatchError(err) {
		r.credentialState.bindingWatchMissing = true
		mgr.GetLogger().Info("The MCPBackendCredentialBinding CRD is not installed. Toolsets with bindings stay not ready until the CRD is installed and the operator restarts.")
		return
	}
	// Other discovery errors keep the watch, which then reports them at start.
	b.Watches(&mcpv1alpha1.MCPBackendCredentialBinding{}, handler.EnqueueRequestsFromMapFunc(toolsetForBackendCredentialBinding))
}

// toolsetReadFailed returns the error of reading a toolset. A toolset that
// does not exist instead has its bindings reported.
func (r *MCPToolsetReconciler) toolsetReadFailed(ctx context.Context, key client.ObjectKey, err error) error {
	if apierrors.IsNotFound(err) {
		return r.reportBindingsOfMissingToolset(ctx, key)
	}
	return err
}

// reportBindingsOfMissingToolset withdraws the approval reported by the
// bindings of a toolset that does not exist, for example after it was
// deleted. Their pins are kept, and a recreated toolset reports them stale.
func (r *MCPToolsetReconciler) reportBindingsOfMissingToolset(ctx context.Context, key client.ObjectKey) error {
	if r.credentialState.bindingWatchMissing {
		return nil
	}
	// The cache tells cheaply whether the toolset had bindings. A binding it
	// has not seen yet raises its own event.
	if bindings, err := bindingsOfToolset(ctx, r.Client, key); err != nil || len(bindings) == 0 {
		return err
	}
	// The cache can lag behind a toolset that was just created.
	var live mcpv1alpha1.MCPToolset
	if err := r.APIReader.Get(ctx, key, &live); !apierrors.IsNotFound(err) {
		return client.IgnoreNotFound(err)
	}
	// The status writes below use the listed resourceVersion, which a
	// lagging cache would make conflict, so the bindings are read live.
	bindings, err := bindingsOfToolset(ctx, r.APIReader, key)
	if err != nil {
		return err
	}
	var statusErr error
	for _, binding := range bindings {
		if !binding.DeletionTimestamp.IsZero() {
			statusErr = errors.Join(statusErr, r.reportDeletingBackendCredential(ctx, binding))
			continue
		}
		statusErr = errors.Join(statusErr, r.setBackendCredentialCondition(ctx, binding, metav1.ConditionFalse,
			ReasonBackendCredentialPending, fmt.Sprintf("MCPToolset %q does not exist", key.Name)))
	}
	return statusErr
}

// bindingsOfToolset lists the bindings that name a toolset. Bindings that
// cannot be listed because access or the CRD is missing are treated as
// absent.
func bindingsOfToolset(ctx context.Context, reader client.Reader, key client.ObjectKey) ([]*mcpv1alpha1.MCPBackendCredentialBinding, error) {
	var list mcpv1alpha1.MCPBackendCredentialBindingList
	if err := reader.List(ctx, &list, client.InNamespace(key.Namespace)); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
			log.FromContext(ctx).V(1).Info("Cannot list backend credential bindings of a missing toolset", "error", err.Error())
			return nil, nil
		}
		return nil, fmt.Errorf("listing backend credential bindings of a missing toolset: %w", err)
	}
	var bindings []*mcpv1alpha1.MCPBackendCredentialBinding
	for i := range list.Items {
		if list.Items[i].Spec.Toolset == key.Name {
			bindings = append(bindings, &list.Items[i])
		}
	}
	return bindings, nil
}

// reportDeletingBackendCredential reports that a binding being deleted grants
// no credential. The binding can be gone by the time of the write.
func (r *MCPToolsetReconciler) reportDeletingBackendCredential(ctx context.Context, binding *mcpv1alpha1.MCPBackendCredentialBinding) error {
	err := r.setBackendCredentialCondition(ctx, binding, metav1.ConditionFalse,
		ReasonBackendCredentialDeleting, "the binding is being deleted and grants no credential")
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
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
	// retainable names, for an unverified server with a binding that is being
	// deleted, the only deployed credentials it can keep: those of its other
	// bindings with a recorded approval.
	retainable map[string][]codemode.BackendCredential
	// statusErr reports binding status work that failed, a failed write or a
	// failed read for the report. It never relaxes a denial and is retried
	// separately from the credential lookup.
	statusErr error
}

// restrictDeletingServers keeps a server with a binding that is being deleted
// from retaining that binding's credential while its other bindings cannot be
// verified. Without another binding that has a recorded approval, the server
// keeps no deployed credential. Otherwise it keeps only the credential of
// such a binding, so a lingering deletion does not withdraw a replacement
// that is already approved and deployed. Only an approval pinned to the
// toolset and to the resolved identity of the server counts. A stale one
// grants nothing once bindings can be read, and a server without a resolved
// identity keeps nothing.
func restrictDeletingServers(
	out *declarativeCredentials, deleting map[string]bool, candidates []*mcpv1alpha1.MCPBackendCredentialBinding,
	toolsetUID types.UID, identities map[string]backendIdentity,
) {
	for server := range deleting {
		if !out.unverified[server] {
			continue
		}
		serverUID := identities[server].UID
		var approved []codemode.BackendCredential
		for _, binding := range candidates {
			approval := binding.Status.Approval
			if binding.Spec.Server == server && approval != nil && serverUID != "" &&
				approval.ToolsetUID == toolsetUID && approval.ServerUID == serverUID {
				approved = append(approved, codemode.BackendCredential{Provider: binding.Spec.Provider, TokenEnv: binding.Spec.TokenEnv})
			}
		}
		if len(approved) == 0 {
			delete(out.unverified, server)
			continue
		}
		if out.retainable == nil {
			out.retainable = make(map[string][]codemode.BackendCredential)
		}
		out.retainable[server] = approved
	}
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
		if meta.IsNoMatchError(err) {
			// The CRD is not installed, so no binding exists and none can
			// grant a credential.
			return declarativeCredentials{}, nil
		}
		if apierrors.IsForbidden(err) || apierrors.IsNotFound(err) {
			// Missing access does not clear on its own, and whether bindings
			// exist cannot be told. A CRD removed after its REST mapping was
			// cached lists as NotFound.
			return declarativeCredentials{}, fmt.Errorf("%w: listing backend credential bindings: %w", errBackendCredentialLookupUnavailable, err)
		}
		unverified := make(map[string]bool, len(toolset.Spec.Servers))
		for _, server := range toolset.Spec.Servers {
			unverified[server] = true
		}
		return declarativeCredentials{unverified: unverified},
			fmt.Errorf("%w: listing backend credential bindings: %w", errRetryBackendCredentialLookup, err)
	}

	var candidates []*mcpv1alpha1.MCPBackendCredentialBinding
	// deleting names the servers with a binding that is being deleted.
	deleting := map[string]bool{}
	var statusErr error
	for i := range list.Items {
		binding := &list.Items[i]
		if binding.Spec.Toolset != toolset.Name {
			continue
		}
		if !binding.DeletionTimestamp.IsZero() {
			// A binding that is being deleted is revoked, also while another
			// finalizer holds it. Only its own server loses the credential.
			deleting[binding.Spec.Server] = true
			statusErr = errors.Join(statusErr, r.reportDeletingBackendCredential(ctx, binding))
			continue
		}
		candidates = append(candidates, binding)
	}
	defer func() {
		if statusErr != nil {
			out.statusErr = errors.Join(out.statusErr, statusErr)
		}
		restrictDeletingServers(&out, deleting, candidates, toolset.UID, identities)
	}()
	if len(candidates) == 0 {
		return declarativeCredentials{}, nil
	}
	if r.credentialState.bindingWatchMissing {
		// Without a watch, a deleted binding would not withdraw its
		// credential promptly, so no binding is honored.
		return declarativeCredentials{}, fmt.Errorf("%w: the operator started before the MCPBackendCredentialBinding CRD was installed; restart the operator to use bindings", errBackendCredentialLookupUnavailable)
	}

	// Bindings of servers that the cached toolset does not reference grant
	// nothing. A conflict between the others is known from the list alone, so
	// it is denied even if the live toolset cannot be read.
	var selected []*mcpv1alpha1.MCPBackendCredentialBinding
	for _, binding := range candidates {
		if slices.Contains(toolset.Spec.Servers, binding.Spec.Server) {
			selected = append(selected, binding)
		}
	}
	conflict, conflictStatusErr := r.denyConflictingBackendCredentials(ctx, toolset, selected, legacy)
	statusErr = errors.Join(statusErr, conflictStatusErr)

	// The cached toolset can lag behind a replacement or a spec change.
	// Recorded approvals are compared against the live UID and spec.
	var liveToolset mcpv1alpha1.MCPToolset
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(toolset), &liveToolset); err != nil {
		if len(selected) < len(candidates) {
			// Unreferenced bindings are reported against the live toolset.
			// The report is retried without affecting the credentials.
			statusErr = errors.Join(statusErr, fmt.Errorf("reporting credential bindings of unreferenced servers: %w", err))
		}
		return credentialsWithoutLiveToolset(selected, conflict, err)
	}
	if liveToolset.UID != toolset.UID || !liveToolset.DeletionTimestamp.IsZero() {
		return declarativeCredentials{}, fmt.Errorf("MCPToolset changed since it was read: %w", errBackendCredentialRevisionChanged)
	}

	statusErr = errors.Join(statusErr, r.reportUnreferencedBackendCredentials(ctx, toolset, &liveToolset, candidates))
	if conflict != nil {
		return declarativeCredentials{}, conflict
	}
	if len(selected) == 0 {
		return declarativeCredentials{}, nil
	}

	// A malformed delegation denies declarative bindings only. Toolsets
	// without one never parse it.
	delegations, delegationErr := providerNamespaces(delegationAnnotation)
	r.credentialState.logInvalidAnnotation(ctx, providerNamespacesAnnotation, delegationAnnotation, delegationErr,
		"denying backend credential bindings: invalid provider delegation on the OpenShell gateway Secret")

	result := declarativeCredentials{unverified: make(map[string]bool)}
	// Every binding is checked so that each one reports its own denial. Any
	// denial still withdraws the whole toolset. A pending binding affects only
	// its own server.
	var retryErr error
	var denials []error
	for _, resource := range selected {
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

// credentialsWithoutLiveToolset is the outcome for the selected bindings of a
// toolset that could not be read live: a known conflict is denied, and
// otherwise their servers are unverified and the lookup is retried.
func credentialsWithoutLiveToolset(
	selected []*mcpv1alpha1.MCPBackendCredentialBinding, conflict, readErr error,
) (declarativeCredentials, error) {
	if conflict != nil {
		return declarativeCredentials{}, conflict
	}
	if len(selected) == 0 {
		return declarativeCredentials{}, nil
	}
	unverified := make(map[string]bool, len(selected))
	for _, resource := range selected {
		unverified[resource.Spec.Server] = true
	}
	return declarativeCredentials{unverified: unverified},
		fmt.Errorf("%w: verifying MCPToolset for its credential bindings: %w", errRetryBackendCredentialLookup, readErr)
}

// reportUnreferencedBackendCredentials reports the bindings whose server
// neither the cached nor the live toolset references, so a lagging cache does
// not mark a binding for a newly added server. It returns any failed status
// write.
func (r *MCPToolsetReconciler) reportUnreferencedBackendCredentials(
	ctx context.Context, toolset, liveToolset *mcpv1alpha1.MCPToolset, candidates []*mcpv1alpha1.MCPBackendCredentialBinding,
) error {
	var statusErr error
	for _, binding := range candidates {
		if slices.Contains(toolset.Spec.Servers, binding.Spec.Server) || slices.Contains(liveToolset.Spec.Servers, binding.Spec.Server) {
			// A referenced binding is handled by this reconcile, or by the
			// reconcile for the new spec.
			continue
		}
		// A server the toolset no longer references receives no credential,
		// so an earlier approval is not reported as current. The pin is kept
		// for the case that the server is added back.
		statusErr = errors.Join(statusErr, r.setBackendCredentialCondition(ctx, binding, metav1.ConditionFalse,
			ReasonBackendCredentialPending, fmt.Sprintf("MCPServer %q is not referenced by MCPToolset %q", binding.Spec.Server, toolset.Name)))
	}
	return statusErr
}

// denyConflictingBackendCredentials denies every binding that shares its
// server, OpenShell provider, or token environment variable with another
// binding of the toolset, from a resource or the gateway Secret annotation.
// OpenShell cannot serve such a configuration, so each binding explains the
// outage instead of only the toolset. It returns the denial and any failed
// status write.
func (r *MCPToolsetReconciler) denyConflictingBackendCredentials(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, selected []*mcpv1alpha1.MCPBackendCredentialBinding, legacy []backendCredentialBinding,
) (error, error) {
	servers, providers, tokenEnvs := map[string]int{}, map[string]int{}, map[string]int{}
	for _, binding := range legacy {
		if binding.Namespace != toolset.Namespace || binding.Toolset != toolset.Name ||
			!slices.Contains(toolset.Spec.Servers, binding.Server) {
			continue
		}
		servers[binding.Server]++
		providers[binding.Provider]++
		tokenEnvs[binding.TokenEnv]++
	}
	for _, resource := range selected {
		servers[resource.Spec.Server]++
		providers[resource.Spec.Provider]++
		tokenEnvs[resource.Spec.TokenEnv]++
	}
	var parts []error
	reported := map[string]bool{}
	report := func(key string, err error) {
		if !reported[key] {
			reported[key] = true
			parts = append(parts, err)
		}
	}
	var result declarativeCredentials
	for _, resource := range selected {
		spec := resource.Spec
		var message string
		switch {
		case servers[spec.Server] > 1:
			message = fmt.Sprintf("MCPServer %q has more than one credential binding in this toolset", spec.Server)
			report("server/"+spec.Server, fmt.Errorf("more than one credential binding for MCPServer %q", spec.Server))
		case providers[spec.Provider] > 1:
			message = fmt.Sprintf("OpenShell provider %q is used by more than one credential binding in this toolset", spec.Provider)
			report("provider/"+spec.Provider, fmt.Errorf("more than one credential binding uses OpenShell provider %q", spec.Provider))
		case tokenEnvs[spec.TokenEnv] > 1:
			message = fmt.Sprintf("token environment variable %q is used by more than one credential binding in this toolset", spec.TokenEnv)
			report("tokenEnv/"+spec.TokenEnv, fmt.Errorf("more than one credential binding uses token environment variable %q", spec.TokenEnv))
		default:
			continue
		}
		_ = r.denyBackendCredential(ctx, resource, ReasonBackendCredentialConflict, message, &result)
	}
	if len(parts) == 0 {
		return nil, result.statusErr
	}
	return boundedJoinErrors(parts, "more conflicts"), result.statusErr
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
