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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode/openshell"
)

// MCPToolset condition types.
const (
	// ConditionTypeServersResolved is True when every entry in spec.servers maps
	// to an existing, ready MCPServer endpoint.
	ConditionTypeServersResolved = "ServersResolved"
	// ConditionTypeReady is True when servers resolved and the dispatcher is
	// deployed with an ExecuteEndpoint.
	ConditionTypeReady = "Ready"
)

// Reasons for the MCPToolset ServersResolved condition.
const (
	ReasonAllServersReady = "AllServersReady"
	ReasonServersMissing  = "ServersMissing"
)

// Reasons for the MCPToolset Ready condition.
const (
	ReasonOpenShellConfigMissing    = "OpenShellConfigMissing"
	ReasonInvalidBackendCredentials = "InvalidBackendCredentials"
	ReasonServersNotResolved        = "ServersNotResolved"
	ReasonDispatcherAvailable       = "DispatcherAvailable"
	ReasonDispatcherProgressing     = "DispatcherProgressing"
	ReasonInvalidEndpoints          = "InvalidEndpoints"
	ReasonDispatcherError           = "DispatcherError"
)

// mcpToolsetFinalizer lets the controller delete the dispatcher resources of a
// deleted MCPToolset. They live in the dispatcher namespace, so an owner
// reference cannot garbage-collect them.
const mcpToolsetFinalizer = "mcp.x-k8s.io/code-mode-dispatcher"

// dispatcherRequeueAfter re-checks a dispatcher that is deployed but not yet
// Available, as a backstop to the owned-Deployment watch.
const dispatcherRequeueAfter = 15 * time.Second

// credentialLookupRequeueAfter re-checks a toolset whose credential bindings
// cannot be read because access or the CRD is missing.
const credentialLookupRequeueAfter = time.Minute

// MCPToolsetReconciler reconciles an MCPToolset: it resolves the referenced
// servers, checks that OpenShell can build a sandbox policy for them, and
// deploys the long-lived execute_code dispatcher (ServiceAccount, Deployment,
// and Service). It publishes status.executeEndpoint and conditions.
//
// The dispatcher holds the OpenShell gateway identity, which can create
// sandboxes with any policy and run commands in any sandbox of the workspace.
// The identity must therefore never be readable from a tenant namespace. The
// reconciler runs every dispatcher in DispatcherNamespace, which the operator
// controls, and mounts the operator-level gateway Secret from there.
//
// The reconciler owns only long-lived infrastructure. Executions reach the
// dispatcher directly at ExecuteEndpoint and never go through the operator.
type MCPToolsetReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	// APIReader reads Secrets, verifies credential bindings, and checks live dispatcher resources.
	APIReader client.Reader

	// DispatcherImage is the execute_code dispatcher image the controller deploys
	// (one Deployment per toolset).
	DispatcherImage string
	// RunnerImage is the portable runner image the dispatcher launches per
	// execution. It is injected into the dispatcher's environment.
	RunnerImage string
	// DispatcherNamespace is the namespace the dispatchers of all toolsets run
	// in. The operator controls it, and tenants have no access to it.
	DispatcherNamespace string
	// DispatcherServiceAccount has permission to create authentication and
	// authorization reviews. Operators provision it in DispatcherNamespace.
	DispatcherServiceAccount string
	// DispatcherTLSSecret holds the dispatchers' serving certificate and key.
	DispatcherTLSSecret string
	// OpenShellConfigSecret names the Secret in DispatcherNamespace with the
	// OpenShell gateway address, CA, mTLS client identity, and optional
	// workspace. Toolsets stay not ready while it is unset or missing.
	OpenShellConfigSecret string
	// NetworkPolicyDefaultPosture selects the ingress sources of the
	// dispatcher NetworkPolicy. The restricted posture admits only pods in the
	// toolset's namespace.
	NetworkPolicyDefaultPosture NetworkPolicyDefaultPosture
}

// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcptoolsets,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcptoolsets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcptoolsets/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpbackendcredentialbindings,verbs=get;list;watch
// +kubebuilder:rbac:groups=mcp.x-k8s.io,resources=mcpbackendcredentialbindings/status,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;create;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete

// Reconcile drives an MCPToolset toward its desired state.
func (r *MCPToolsetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)

	var toolset mcpv1alpha1.MCPToolset
	if err := r.Get(ctx, req.NamespacedName, &toolset); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !toolset.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &toolset)
	}
	if controllerutil.AddFinalizer(&toolset, mcpToolsetFinalizer) {
		if err := r.Update(ctx, &toolset); err != nil {
			return ctrl.Result{}, fmt.Errorf("adding finalizer: %w", err)
		}
	}

	// Stop a dispatcher without caller authentication or the current serving
	// identity before any backend read can return early, so a backend outage
	// cannot keep it serving, for example after an operator upgrade.
	if err := r.stopDispatcherWithoutCurrentAccess(ctx, &toolset); err != nil {
		return r.markTransientFailure(ctx, &toolset, ReasonDispatcherError,
			fmt.Sprintf("stopping dispatcher without current access configuration: %v", err), err)
	}

	// Resolve each referenced server to a reachable endpoint.
	endpoints, unresolved, identities, resolveErr := ResolveServers(ctx, r.Client, r.APIReader, toolset.Namespace, toolset.Spec.Servers)
	if resolveErr == nil {
		resolvedNames := make([]string, 0, len(endpoints))
		for _, ep := range endpoints {
			resolvedNames = append(resolvedNames, ep.Server)
		}
		toolset.Status.ResolvedServers = resolvedNames
		if len(unresolved) > 0 {
			meta.SetStatusCondition(&toolset.Status.Conditions, metav1.Condition{
				Type:               ConditionTypeServersResolved,
				Status:             metav1.ConditionFalse,
				Reason:             ReasonServersMissing,
				Message:            unresolvedMessage(unresolved),
				ObservedGeneration: toolset.Generation,
			})
		} else {
			meta.SetStatusCondition(&toolset.Status.Conditions, metav1.Condition{
				Type:               ConditionTypeServersResolved,
				Status:             metav1.ConditionTrue,
				Reason:             ReasonAllServersReady,
				Message:            "all referenced servers resolved to a ready endpoint",
				ObservedGeneration: toolset.Generation,
			})
		}
	}

	// Without the gateway configuration no dispatcher can run. markNotReady
	// also stops a dispatcher that still serves with a mounted copy of a
	// deleted Secret.
	gatewayConfig, missing, err := r.openShellConfig(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	if missing != "" {
		return r.markNotReady(ctx, &toolset, ReasonOpenShellConfigMissing, missing)
	}
	if resolveErr != nil {
		return ctrl.Result{}, resolveErr
	}
	if missing := r.missingDispatcherSettings(); missing != "" {
		return r.markNotReady(ctx, &toolset, ReasonDispatcherError, missing)
	}
	credentials, credentialErr := r.bindBackendCredentials(ctx, &toolset, endpoints, unresolved, identities, gatewayConfig)
	if credentials.statusErr != nil {
		// A failed binding status write is retried after the toolset is
		// reconciled. It never relaxes the credential outcome.
		defer func() {
			result, err = ctrl.Result{}, errors.Join(err, credentials.statusErr)
		}()
	}
	if credentialErr != nil && !errors.Is(credentialErr, errRetryBackendCredentialLookup) {
		return r.markCredentialsDenied(ctx, &toolset, credentialErr)
	}

	identitiesJSON, err := json.Marshal(identities)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("encoding backend identities: %w", err)
	}
	current, err := r.dispatcherHasCurrentEndpoints(ctx, &toolset, endpoints, unresolved, gatewayConfig.revision, string(identitiesJSON), credentialErr != nil, credentials.keep, credentials.declarative)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !current {
		// Remove the old Service and wait for foreground Deployment deletion
		// before creating a replacement with the new allow-list.
		if err := r.disableExecution(ctx, &toolset); err != nil {
			return r.markTransientFailure(ctx, &toolset, ReasonDispatcherError,
				fmt.Sprintf("stopping dispatcher with obsolete configuration: %v", err), err)
		}
	}
	// Keep the dispatcher NetworkPolicy current on every reconcile that can
	// leave a dispatcher serving, including during a backend outage. It runs
	// after an obsolete dispatcher is stopped, so a policy error cannot keep
	// an obsolete dispatcher serving, and before any replacement is created.
	if err := r.reconcileDispatcherNetworkPolicy(ctx, &toolset); err != nil {
		return r.markTransientFailure(ctx, &toolset, ReasonDispatcherError,
			fmt.Sprintf("reconciling dispatcher NetworkPolicy: %v", err), err)
	}

	if credentialErr != nil {
		if !current {
			return r.markTransientFailure(ctx, &toolset, ReasonDispatcherProgressing, "waiting to verify backend credentials for the replacement dispatcher", credentialErr)
		}
		return ctrl.Result{}, credentialErr
	}

	if len(unresolved) > 0 {
		meta.SetStatusCondition(&toolset.Status.Conditions, metav1.Condition{
			Type:               ConditionTypeReady,
			Status:             metav1.ConditionFalse,
			Reason:             ReasonServersNotResolved,
			Message:            serversNotResolvedMessage(credentials.pending),
			ObservedGeneration: toolset.Generation,
		})
		// A dispatcher with a current allow-list can keep serving during a
		// temporary backend outage. The MCPServer watch handles recovery.
		toolset.Status.ExecuteEndpoint = ""
		return r.updateStatus(ctx, &toolset)
	}

	if !current {
		return r.dispatcherProgressing(ctx, &toolset, "waiting for the previous dispatcher to stop")
	}

	// OpenShell must be able to build a sandbox network policy for every
	// endpoint, otherwise every execution would fail.
	if err := openshell.ValidateEndpoints(endpoints); err != nil {
		logger.Error(err, "invalid sandbox endpoints")
		return r.markTransientFailure(ctx, &toolset, ReasonInvalidEndpoints,
			fmt.Sprintf("building the OpenShell sandbox policy: %v", err), err)
	}

	// Reconcile the dispatcher infrastructure.
	timeout := effectiveTimeout(&toolset)
	deploy, err := r.reconcileDispatcher(ctx, &toolset, endpoints, timeout, gatewayConfig.revision, string(identitiesJSON), credentials.declarative)
	if err != nil {
		logger.Error(err, "dispatcher reconcile failed")
		return r.markTransientFailure(ctx, &toolset, ReasonDispatcherError,
			fmt.Sprintf("deploying dispatcher: %v", err), err)
	}

	// Gate readiness on the dispatcher actually being available for the current
	// generation. Creating the resources is not enough: an image-pull failure, a
	// pending pod, or a stalled rollout must keep the toolset out of Ready.
	if !dispatcherAvailable(deploy) {
		return r.dispatcherProgressing(ctx, &toolset, "dispatcher deployed; waiting for it to become available")
	}

	// Publish the endpoint and Ready=True.
	toolset.Status.ExecuteEndpoint = dispatcherEndpointURL(r.DispatcherNamespace, &toolset)
	meta.SetStatusCondition(&toolset.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeReady,
		Status:             metav1.ConditionTrue,
		Reason:             ReasonDispatcherAvailable,
		Message:            "dispatcher available and execute endpoint published",
		ObservedGeneration: toolset.Generation,
	})
	return r.updateStatus(ctx, &toolset)
}

// markCredentialsDenied withdraws execution when the backend credentials of a
// toolset cannot be granted.
func (r *MCPToolsetReconciler) markCredentialsDenied(ctx context.Context, toolset *mcpv1alpha1.MCPToolset, denial error) (ctrl.Result, error) {
	if errors.Is(denial, errBackendCredentialRevisionChanged) {
		err := denial
		if stopErr := r.disableExecution(ctx, toolset); stopErr != nil {
			err = errors.Join(err, stopErr)
		}
		return r.markTransientFailure(ctx, toolset, ReasonInvalidBackendCredentials, err.Error(), err)
	}
	result, err := r.markNotReady(ctx, toolset, ReasonInvalidBackendCredentials, denial.Error())
	if err == nil && errors.Is(denial, errBackendCredentialLookupUnavailable) {
		// No watch event reports restored access or a restored CRD.
		result.RequeueAfter = credentialLookupRequeueAfter
	}
	return result, err
}

// serversNotResolvedMessage explains a toolset that is not ready because some
// servers are unresolved, naming those whose credential binding waits.
func serversNotResolvedMessage(pending []string) string {
	const message = "one or more referenced servers are missing or not ready"
	if len(pending) == 0 {
		return message
	}
	return boundedJoin(message+"; credential bindings wait for a verified endpoint of: ", ", ",
		pending, "more server(s)", maxConditionMessageBytes)
}

// missingDispatcherSettings describes the operator settings that a dispatcher
// requires but that are unset, or returns the empty string.
func (r *MCPToolsetReconciler) missingDispatcherSettings() string {
	if r.DispatcherImage == "" || r.RunnerImage == "" {
		return "Code Mode requires both --dispatcher-image and --runner-image"
	}
	if r.DispatcherServiceAccount == "" || r.DispatcherTLSSecret == "" {
		return "Code Mode requires --code-mode-dispatcher-service-account and --code-mode-dispatcher-tls-secret"
	}
	return ""
}

func (r *MCPToolsetReconciler) dispatcherProgressing(ctx context.Context, toolset *mcpv1alpha1.MCPToolset, message string) (ctrl.Result, error) {
	toolset.Status.ExecuteEndpoint = ""
	meta.SetStatusCondition(&toolset.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeReady,
		Status:             metav1.ConditionFalse,
		Reason:             ReasonDispatcherProgressing,
		Message:            message,
		ObservedGeneration: toolset.Generation,
	})
	if _, err := r.updateStatus(ctx, toolset); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: dispatcherRequeueAfter}, nil
}

type openShellGatewayConfig struct {
	revision string
	// bindings and providerNamespaces are operator approvals. They are kept
	// out of revision so editing them only affects the toolsets they name.
	bindings           string
	providerNamespaces string
}

// openShellConfig reads the named gateway Secret directly. The Secret watch
// remains metadata-only so the operator does not cache credential payloads.
func (r *MCPToolsetReconciler) openShellConfig(ctx context.Context) (openShellGatewayConfig, string, error) {
	if r.DispatcherNamespace == "" {
		return openShellGatewayConfig{}, "the operator has no Code Mode namespace for dispatchers; set --code-mode-namespace", nil
	}
	if r.OpenShellConfigSecret == "" {
		return openShellGatewayConfig{}, "the operator has no OpenShell gateway configuration; set --openshell-config-secret", nil
	}
	var secret corev1.Secret
	key := client.ObjectKey{Namespace: r.DispatcherNamespace, Name: r.OpenShellConfigSecret}
	if err := r.APIReader.Get(ctx, key, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			return openShellGatewayConfig{}, fmt.Sprintf("OpenShell gateway Secret %s/%s is missing", key.Namespace, key.Name), nil
		}
		return openShellGatewayConfig{}, "", fmt.Errorf("reading OpenShell gateway Secret: %w", err)
	}
	// UID detects Secret replacement and JSON encodes the data map in key
	// order. Bindings are checked separately against each dispatcher's endpoints.
	digest := sha256.New()
	if err := json.NewEncoder(digest).Encode(struct {
		UID  types.UID
		Data map[string][]byte
	}{UID: secret.UID, Data: secret.Data}); err != nil {
		return openShellGatewayConfig{}, "", fmt.Errorf("encoding OpenShell gateway configuration revision: %w", err)
	}
	return openShellGatewayConfig{
		revision:           fmt.Sprintf("sha256:%x", digest.Sum(nil)),
		bindings:           secret.Annotations[backendCredentialsAnnotation],
		providerNamespaces: secret.Annotations[providerNamespacesAnnotation],
	}, "", nil
}

// finalize deletes the dispatcher resources of a deleted toolset and then
// releases the toolset.
func (r *MCPToolsetReconciler) finalize(ctx context.Context, toolset *mcpv1alpha1.MCPToolset) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(toolset, mcpToolsetFinalizer) {
		return ctrl.Result{}, nil
	}
	clean, err := r.cleanUpToolset(ctx, toolset)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !clean {
		return ctrl.Result{RequeueAfter: dispatcherRequeueAfter}, nil
	}
	var latest mcpv1alpha1.MCPToolset
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(toolset), &latest); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if latest.UID != toolset.UID || !controllerutil.RemoveFinalizer(&latest, mcpToolsetFinalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.Update(ctx, &latest); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	log.FromContext(ctx).Info("Deleted Code Mode dispatcher", "toolset", toolset.Name)
	return ctrl.Result{}, nil
}

// markNotReady sets Ready=False when the configuration itself is invalid (for
// example a missing OpenShell gateway Secret). It also
// disables execution - tearing down any dispatcher left from a previously valid
// configuration and clearing the published endpoint - so an invalid toolset never
// keeps a stale dispatcher serving. Re-reconcile is driven by a spec change.
func (r *MCPToolsetReconciler) markNotReady(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, reason, message string,
) (ctrl.Result, error) {
	if err := r.disableExecution(ctx, toolset); err != nil {
		return r.markTransientFailure(ctx, toolset, reason, message, err)
	}
	meta.SetStatusCondition(&toolset.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeReady,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: toolset.Generation,
	})
	return r.updateStatus(ctx, toolset)
}

// markTransientFailure sets Ready=False, persists the condition, and returns the
// underlying error so reconciliation retries with backoff. It is used for errors
// that may clear on their own (an endpoint change or a dispatcher apply that
// hit a temporary API failure), so the toolset is not wedged until the next spec change.
// Execution is deliberately not torn down here: the failure is transient and a
// retry is expected to converge.
func (r *MCPToolsetReconciler) markTransientFailure(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, reason, message string, cause error,
) (ctrl.Result, error) {
	previous := meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)
	newCollision := errors.Is(cause, errDispatcherResourceCollision) &&
		(previous == nil || previous.Reason != reason || previous.Message != message)
	meta.SetStatusCondition(&toolset.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeReady,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: toolset.Generation,
	})
	toolset.Status.ExecuteEndpoint = ""
	if _, err := r.updateStatus(ctx, toolset); err != nil {
		// Surface the status-write error; the reconcile still retries.
		return ctrl.Result{}, err
	}
	if newCollision {
		r.recordToolsetEvent(toolset, corev1.EventTypeWarning, "ResourceCollision", "RejectDispatcherResource", "An existing resource is not owned by this MCPToolset")
	}
	return ctrl.Result{}, cause
}

func (r *MCPToolsetReconciler) recordToolsetEvent(toolset *mcpv1alpha1.MCPToolset, eventType, reason, action, message string) {
	if r.Recorder != nil {
		r.Recorder.Eventf(toolset, nil, eventType, reason, action, "%s", message)
	}
}

// disableExecution stops a toolset from serving executions: it deletes the
// dispatcher workload (Deployment + Service) and clears the published endpoint on
// the in-memory status (persisted by the caller's updateStatus).
func (r *MCPToolsetReconciler) disableExecution(ctx context.Context, toolset *mcpv1alpha1.MCPToolset) error {
	if err := r.deleteDispatcherWorkload(ctx, toolset); err != nil {
		return err
	}
	toolset.Status.ExecuteEndpoint = ""
	return nil
}

// updateStatus writes observedGeneration and persists the status subresource.
func (r *MCPToolsetReconciler) updateStatus(ctx context.Context, toolset *mcpv1alpha1.MCPToolset) (ctrl.Result, error) {
	toolset.Status.ObservedGeneration = toolset.Generation
	if err := r.Status().Update(ctx, toolset); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// maxConditionMessageBytes is the metav1.Condition message limit in
// characters. Messages are measured in bytes, which is conservative.
const maxConditionMessageBytes = 32768

// unresolvedMessage renders the unresolved servers into a single condition message.
func unresolvedMessage(unresolved []UnresolvedServer) string {
	parts := make([]string, 0, len(unresolved))
	for _, u := range unresolved {
		if u.Reason == ResolveReasonCABundleUnavailable {
			parts = append(parts, fmt.Sprintf("%s (%s: %s)", u.Server, u.Reason, u.Message))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", u.Server, u.Reason))
	}
	return boundedJoin("servers not ready: ", ", ", parts, "more unresolved server(s)", maxConditionMessageBytes)
}

// boundedJoin joins parts after prefix within limit bytes. It appends only
// complete entries and ends a truncated message with the number of omitted
// entries.
func boundedJoin(prefix, separator string, parts []string, omitted string, limit int) string {
	if full := prefix + strings.Join(parts, separator); len(full) <= limit {
		return full
	}
	var message strings.Builder
	message.WriteString(prefix)
	for i, entry := range parts {
		summary := fmt.Sprintf("%d %s", len(parts)-i, omitted)
		if i > 0 {
			entry = separator + entry
			summary = separator + summary
		}
		if message.Len()+len(entry)+len(summary)+2 > limit {
			message.WriteString(summary)
			break
		}
		message.WriteString(entry)
	}
	return message.String()
}

// SetupWithManager wires the controller into the manager. It watches MCPToolset
// resources, the dispatcher resources in the dispatcher namespace, the
// Secrets and MCPServers so a toolset re-reconciles when backend readiness or
// trust material changes.
func (r *MCPToolsetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toDispatcherOwner := handler.EnqueueRequestsFromMapFunc(r.toolsetForDispatcherObject)
	return ctrl.NewControllerManagedBy(mgr).
		For(&mcpv1alpha1.MCPToolset{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{},
			predicate.AnnotationChangedPredicate{},
			predicate.LabelChangedPredicate{},
			deletionStartedPredicate(),
		))).
		Watches(&appsv1.Deployment{}, toDispatcherOwner).
		Watches(&corev1.Service{}, toDispatcherOwner).
		Watches(&corev1.ServiceAccount{}, toDispatcherOwner).
		Watches(&networkingv1.NetworkPolicy{}, toDispatcherOwner).
		Watches(
			&mcpv1.MCPServer{},
			handler.EnqueueRequestsFromMapFunc(r.toolsetsForServer),
		).
		Watches(&mcpv1alpha1.MCPBackendCredentialBinding{}, handler.EnqueueRequestsFromMapFunc(toolsetForBackendCredentialBinding)).
		WatchesMetadata(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.toolsetsForSecret)).
		Named("mcptoolset").
		Complete(r)
}

// deletionStartedPredicate admits the update that sets the deletion timestamp,
// so the finalizer runs even when the API server does not bump the
// generation.
func deletionStartedPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return !e.ObjectNew.GetDeletionTimestamp().IsZero()
		},
	}
}

// toolsetsForOpenShellConfig reacts to the creation, rotation, and deletion of
// the OpenShell gateway Secret. Every toolset uses it, so every toolset
// re-reconciles.
func (r *MCPToolsetReconciler) toolsetsForOpenShellConfig(ctx context.Context, obj client.Object) []reconcile.Request {
	if r.OpenShellConfigSecret == "" || obj.GetNamespace() != r.DispatcherNamespace ||
		obj.GetName() != r.OpenShellConfigSecret {
		return nil
	}
	var toolsets mcpv1alpha1.MCPToolsetList
	if err := r.List(ctx, &toolsets); err != nil {
		log.FromContext(ctx).Error(err, "listing MCPToolsets for the OpenShell gateway Secret")
		return nil
	}
	requests := make([]reconcile.Request, 0, len(toolsets.Items))
	for _, toolset := range toolsets.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&toolset)})
	}
	return requests
}

// toolsetsForSecret handles gateway configuration and per-backend CA bundles.
// The MCPServer controller registers the existing Secret reference index.
func (r *MCPToolsetReconciler) toolsetsForSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetNamespace() == r.DispatcherNamespace && obj.GetName() == r.OpenShellConfigSecret {
		return r.toolsetsForOpenShellConfig(ctx, obj)
	}
	var servers mcpv1.MCPServerList
	if err := r.List(ctx, &servers, client.InNamespace(obj.GetNamespace()), client.MatchingFields{secretIndexKey: obj.GetName()}); err != nil {
		log.FromContext(ctx).Error(err, "listing MCPServers referencing a Secret")
		return nil
	}
	names := make(map[string]bool)
	for i := range servers.Items {
		server := &servers.Items[i]
		if backendCASecretName(server) == obj.GetName() {
			names[server.Name] = true
		}
	}
	if len(names) == 0 {
		return nil
	}
	return r.toolsetsForServers(ctx, obj.GetNamespace(), func(name string) bool { return names[name] })
}

// toolsetsForServer maps an MCPServer to the toolsets in the same namespace that
// reference it, so a server becoming ready re-triggers those toolsets.
func (r *MCPToolsetReconciler) toolsetsForServer(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.toolsetsForServers(ctx, obj.GetNamespace(), func(name string) bool { return name == obj.GetName() })
}

func (r *MCPToolsetReconciler) toolsetsForServers(ctx context.Context, namespace string, match func(string) bool) []reconcile.Request {
	var toolsets mcpv1alpha1.MCPToolsetList
	if err := r.List(ctx, &toolsets, client.InNamespace(namespace)); err != nil {
		log.FromContext(ctx).Error(err, "listing MCPToolsets referencing an MCPServer")
		return nil
	}
	var requests []reconcile.Request
	for i := range toolsets.Items {
		ts := &toolsets.Items[i]
		if slices.ContainsFunc(ts.Spec.Servers, match) {
			requests = append(requests, reconcile.Request{
				Namespace: ts.Namespace, Name: ts.Name,
			})
		}
	}
	return requests
}
