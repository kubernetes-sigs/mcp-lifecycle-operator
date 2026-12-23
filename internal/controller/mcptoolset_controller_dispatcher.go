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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

const (
	// dispatcherPort is the container/Service port the execute_code dispatcher
	// listens on (matches the dispatcher's default listen address).
	dispatcherPort = 8080
	// dispatcherPortName names the port so the Service can target it by name.
	dispatcherPortName = "mcp"
	// dispatcherMCPPath is the HTTP path the dispatcher serves MCP on.
	dispatcherMCPPath   = "/mcp"
	dispatcherTLSVolume = "dispatcher-tls"
	dispatcherTLSDir    = "/var/run/mcplo/dispatcher-tls"
	// dispatcherComponent labels the dispatcher resources.
	dispatcherComponent = "code-mode-dispatcher"
	// dispatcherContainer names the dispatcher container in its pod.
	dispatcherContainer = "dispatcher"
	// dispatcherTerminationGracePeriodSeconds lets a stopping dispatcher drain
	// requests for 25 seconds and then wait up to 35 seconds for the sandbox
	// cleanup of interrupted executions (cmd/codemode-dispatcher), with margin.
	dispatcherTerminationGracePeriodSeconds = 75
)

// Dispatcher configuration wire contract. These env var names MUST match the
// ones the dispatcher reads in cmd/codemode-dispatcher/main.go.
const (
	envDispToolset        = "MCPTOOLSET_NAME"
	envDispNamespace      = "MCPTOOLSET_NAMESPACE"
	envDispRunnerImage    = "MCPTOOLSET_RUNNER_IMAGE"
	envDispEndpoints      = "MCPTOOLSET_ENDPOINTS"
	envDispDefaultTimeout = "MCPTOOLSET_DEFAULT_TIMEOUT_SECONDS"
	envDispListenAddr     = "MCPTOOLSET_LISTEN_ADDR"
)

// The dispatcher mounts the operator-level OpenShell gateway Secret from the
// dispatcher namespace. A new Secret revision rolls the dispatcher pod.
const (
	openShellConfigDir               = "/etc/codemode/openshell"
	openShellConfigVolume            = "openshell-config"
	openShellConfigVersionAnnotation = "mcp.x-k8s.io/openshell-config-version"
	backendIdentitiesAnnotation      = "mcp.x-k8s.io/code-mode-backend-identities"
	// declarativeCredentialsAnnotation records, as a JSON object, the UID of
	// the toolset and the servers whose deployed credential comes from an
	// MCPBackendCredentialBinding rather than from the gateway Secret
	// annotation. The server UIDs are recorded in backendIdentitiesAnnotation.
	// Only the operator
	// writes dispatcher Deployments, which live in the operator-controlled
	// dispatcher namespace, so tenants cannot forge it.
	declarativeCredentialsAnnotation = "mcp.x-k8s.io/code-mode-declarative-credentials"
)

// Dispatcher resources live in the dispatcher namespace, so they cannot carry
// an owner reference to their MCPToolset in another namespace. Labels make
// them selectable, for example by a NetworkPolicy peer, and hold values that
// are truncated and hashed when they exceed the label value limit. The
// annotations with the same keys hold the full toolset name and namespace,
// which identify the owning toolset exactly.
const (
	labelManagedBy        = "app.kubernetes.io/managed-by"
	labelComponent        = "app.kubernetes.io/component"
	labelToolset          = "mcp.x-k8s.io/toolset"
	labelToolsetNamespace = "mcp.x-k8s.io/toolset-namespace"
	managedByValue        = "mcp-lifecycle-operator"
)

// dispatcherName is the name shared by the dispatcher's Deployment, Service,
// and ServiceAccount for a toolset. Toolsets from different namespaces share
// the dispatcher namespace, so the name ends with a hash of the toolset
// namespace and name. The readable part is truncated so that the name stays a
// valid Service name of at most 63 characters, and the "cm-" prefix makes the
// name start with a letter even when the namespace starts with a digit.
func dispatcherName(namespace, toolset string) string {
	const prefix, maxReadable, hashLen = "cm-", 49, 10
	sum := sha256.Sum256([]byte(namespace + "/" + toolset))
	readable := namespace + "-" + toolset
	if len(readable) > maxReadable {
		readable = strings.TrimRight(readable[:maxReadable], "-")
	}
	return prefix + readable + "-" + hex.EncodeToString(sum[:])[:hashLen]
}

// dispatcherEndpointURL is the in-cluster URL callers submit code to. The
// Service lives in the dispatcher namespace, so the URL names that namespace.
func dispatcherEndpointURL(dispatcherNamespace string, toolset *mcpv1alpha1.MCPToolset) string {
	return fmt.Sprintf("https://%s.%s.svc:%d%s",
		dispatcherName(toolset.Namespace, toolset.Name), dispatcherNamespace, dispatcherPort, dispatcherMCPPath)
}

// effectiveTimeout resolves the default per-execution timeout for a toolset.
func effectiveTimeout(toolset *mcpv1alpha1.MCPToolset) time.Duration {
	seconds := int32(120)
	if toolset.Spec.TimeoutSeconds != nil {
		seconds = *toolset.Spec.TimeoutSeconds
	}
	return time.Duration(seconds) * time.Second
}

// toolsetLabelValue returns value when it is a valid label value length. A
// longer value is truncated and suffixed with a hash of the full value, so
// distinct values keep distinct labels.
func toolsetLabelValue(value string) string {
	const maxLen, hashLen = 63, 10
	if len(value) <= maxLen {
		return value
	}
	sum := sha256.Sum256([]byte(value))
	return value[:maxLen-hashLen-1] + "-" + hex.EncodeToString(sum[:])[:hashLen]
}

func dispatcherLabels(namespace, toolset string) map[string]string {
	labels := dispatcherSelector(namespace, toolset)
	labels[labelManagedBy] = managedByValue
	return labels
}

// dispatcherSelector selects the dispatcher pods of one toolset. The MCPServer
// NetworkPolicy uses the same labels to admit those pods.
func dispatcherSelector(namespace, toolset string) map[string]string {
	return map[string]string{
		labelComponent:        dispatcherComponent,
		labelToolset:          toolsetLabelValue(toolset),
		labelToolsetNamespace: toolsetLabelValue(namespace),
	}
}

func dispatcherAnnotations(toolset *mcpv1alpha1.MCPToolset) map[string]string {
	return map[string]string{
		labelToolset:          toolset.Name,
		labelToolsetNamespace: toolset.Namespace,
	}
}

// dispatcherOwnedBy reports whether obj is a dispatcher resource of toolset.
func dispatcherOwnedBy(obj client.Object, toolset *mcpv1alpha1.MCPToolset) bool {
	annotations := obj.GetAnnotations()
	return obj.GetLabels()[labelComponent] == dispatcherComponent &&
		annotations[labelToolset] == toolset.Name &&
		annotations[labelToolsetNamespace] == toolset.Namespace
}

// toolsetForDispatcherObject maps a dispatcher resource back to its MCPToolset,
// so that a change to or the deletion of the resource triggers a reconcile
// that repairs it.
func (r *MCPToolsetReconciler) toolsetForDispatcherObject(_ context.Context, obj client.Object) []reconcile.Request {
	if r.DispatcherNamespace == "" || obj.GetNamespace() != r.DispatcherNamespace ||
		obj.GetLabels()[labelComponent] != dispatcherComponent {
		return nil
	}
	annotations := obj.GetAnnotations()
	name, namespace := annotations[labelToolset], annotations[labelToolsetNamespace]
	if name == "" || namespace == "" {
		return nil
	}
	return []reconcile.Request{{Namespace: namespace, Name: name}}
}

var errDispatcherResourceCollision = errors.New("dispatcher resource ownership collision")

// reconcileDispatcher creates or updates every resource the dispatcher needs
// in the dispatcher namespace: a ServiceAccount, the Deployment, and the
// Service. The MCPToolset finalizer deletes them.
func (r *MCPToolsetReconciler) reconcileDispatcher(
	ctx context.Context,
	toolset *mcpv1alpha1.MCPToolset,
	endpoints []codemode.Endpoint,
	timeout time.Duration,
	openShellConfigVersion, identitiesJSON string,
	declarativeCredentials []string,
) (*appsv1.Deployment, error) {
	name := dispatcherName(toolset.Namespace, toolset.Name)

	sa := &corev1.ServiceAccount{Name: name, Namespace: r.DispatcherNamespace}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, sa, func() error {
		if err := setDispatcherMetadata(toolset, sa); err != nil {
			return err
		}
		sa.Annotations[cleanupImageAnnotation] = r.DispatcherImage
		sa.Annotations[cleanupGatewaySecretAnnotation] = r.OpenShellConfigSecret
		return nil
	}); err != nil {
		return nil, fmt.Errorf("service account: %w", err)
	}

	endpointsJSON, err := codemode.MarshalEndpoints(endpoints)
	if err != nil {
		return nil, fmt.Errorf("encoding endpoints: %w", err)
	}
	declarativeJSON, err := json.Marshal(declarativeCredentialRecord{ToolsetUID: toolset.UID, Servers: declarativeCredentials})
	if err != nil {
		return nil, fmt.Errorf("encoding declarative credential servers: %w", err)
	}

	deploy := &appsv1.Deployment{Name: name, Namespace: r.DispatcherNamespace}
	var previousGatewayVersion string
	operation, err := controllerutil.CreateOrUpdate(ctx, r.Client, deploy, func() error {
		if err := setDispatcherMetadata(toolset, deploy); err != nil {
			return err
		}
		previousGatewayVersion = deploy.Spec.Template.Annotations[openShellConfigVersionAnnotation]
		previous := deploy.Spec.Template.Spec
		r.mutateDispatcherDeployment(deploy, toolset, endpointsJSON, timeout)
		mountOpenShellConfig(&deploy.Spec.Template, r.OpenShellConfigSecret, openShellConfigVersion)
		preserveDispatcherDefaults(&deploy.Spec.Template.Spec, &previous)
		deploy.Spec.Template.Annotations[backendIdentitiesAnnotation] = identitiesJSON
		// Dispatchers without declarative credentials keep their template.
		if len(declarativeCredentials) > 0 {
			deploy.Spec.Template.Annotations[declarativeCredentialsAnnotation] = string(declarativeJSON)
		} else {
			delete(deploy.Spec.Template.Annotations, declarativeCredentialsAnnotation)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("deployment: %w", err)
	}
	switch operation {
	case controllerutil.OperationResultCreated:
		r.recordToolsetEvent(toolset, corev1.EventTypeNormal, "DispatcherDeployed", "CreateDispatcher", "Created the dispatcher Deployment")
	case controllerutil.OperationResultUpdated:
		if previousGatewayVersion != "" && previousGatewayVersion != openShellConfigVersion {
			r.recordToolsetEvent(toolset, corev1.EventTypeNormal, "GatewaySecretChanged", "RollDispatcher", "Updated the dispatcher Deployment to use the new OpenShell gateway Secret revision")
		}
	}

	svc := &corev1.Service{Name: name, Namespace: r.DispatcherNamespace}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		if err := setDispatcherMetadata(toolset, svc); err != nil {
			return err
		}
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		svc.Spec.Selector = dispatcherSelector(toolset.Namespace, toolset.Name)
		svc.Spec.Ports = []corev1.ServicePort{{
			Name:       dispatcherPortName,
			Port:       dispatcherPort,
			TargetPort: intstr.FromString(dispatcherPortName),
			Protocol:   corev1.ProtocolTCP,
		}}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("service: %w", err)
	}

	return deploy, nil
}

// setDispatcherMetadata labels and annotates a dispatcher resource for
// toolset. It refuses to take over an existing resource that belongs to
// someone else.
func setDispatcherMetadata(toolset *mcpv1alpha1.MCPToolset, obj client.Object) error {
	if obj.GetResourceVersion() != "" && !dispatcherOwnedBy(obj, toolset) {
		return fmt.Errorf("resource %s is not managed by MCPToolset %s/%s: %w",
			client.ObjectKeyFromObject(obj), toolset.Namespace, toolset.Name, errDispatcherResourceCollision)
	}
	applyDispatcherMetadata(toolset, obj)
	return nil
}

// applyDispatcherMetadata adds the labels and annotations that mark obj as a
// dispatcher resource of toolset.
func applyDispatcherMetadata(toolset *mcpv1alpha1.MCPToolset, obj client.Object) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	maps.Copy(labels, dispatcherLabels(toolset.Namespace, toolset.Name))
	obj.SetLabels(labels)
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	maps.Copy(annotations, dispatcherAnnotations(toolset))
	obj.SetAnnotations(annotations)
}

// mountOpenShellConfig mounts the operator-level OpenShell gateway Secret into
// the dispatcher pod. The dispatcher loads the configuration on startup, so
// the Secret's content revision in a pod annotation rolls the pod on rotation.
func mountOpenShellConfig(template *corev1.PodTemplateSpec, secretName, version string) {
	if template.Annotations == nil {
		template.Annotations = map[string]string{}
	}
	template.Annotations[openShellConfigVersionAnnotation] = version
	template.Spec.Volumes = append(template.Spec.Volumes, corev1.Volume{
		Name:   openShellConfigVolume,
		Secret: &corev1.SecretVolumeSource{SecretName: secretName},
	})
	dispatcher := &template.Spec.Containers[0]
	dispatcher.VolumeMounts = append(dispatcher.VolumeMounts, corev1.VolumeMount{
		Name: openShellConfigVolume, MountPath: openShellConfigDir, ReadOnly: true,
	})
	dispatcher.Env = append(dispatcher.Env, corev1.EnvVar{Name: codemode.EnvOpenShellConfigDir, Value: openShellConfigDir})
}

// preserveDispatcherDefaults keeps API-defaulted fields on the PodSpec and the
// dispatcher container that are otherwise rebuilt on every reconcile.
func preserveDispatcherDefaults(desired, previous *corev1.PodSpec) {
	desired.RestartPolicy = previous.RestartPolicy
	desired.DNSPolicy = previous.DNSPolicy
	desired.SchedulerName = previous.SchedulerName
	desired.EnableServiceLinks = previous.EnableServiceLinks
	if previous.DeprecatedServiceAccount != "" {
		desired.DeprecatedServiceAccount = desired.ServiceAccountName
	}
	for _, existing := range previous.Containers {
		if existing.Name != desired.Containers[0].Name {
			continue
		}
		dispatcher := &desired.Containers[0]
		if existing.Image == dispatcher.Image {
			dispatcher.ImagePullPolicy = existing.ImagePullPolicy
		}
		dispatcher.TerminationMessagePath = existing.TerminationMessagePath
		dispatcher.TerminationMessagePolicy = existing.TerminationMessagePolicy
		if existing.ReadinessProbe != nil {
			dispatcher.ReadinessProbe.TimeoutSeconds = existing.ReadinessProbe.TimeoutSeconds
			dispatcher.ReadinessProbe.SuccessThreshold = existing.ReadinessProbe.SuccessThreshold
			dispatcher.ReadinessProbe.FailureThreshold = existing.ReadinessProbe.FailureThreshold
		}
		break
	}
	for i := range desired.Volumes {
		volume := &desired.Volumes[i]
		for _, existing := range previous.Volumes {
			if existing.Name == volume.Name && existing.Secret != nil && volume.Secret != nil {
				volume.Secret.DefaultMode = existing.Secret.DefaultMode
				break
			}
		}
	}
}

// dispatcherPropagation tears the dispatcher workload down with foreground
// propagation (ReplicaSet and pods included) when execution must be disabled.
const dispatcherPropagation = metav1.DeletePropagationForeground

// dispatcherHasCurrentEndpoints checks whether the existing dispatcher still
// serves the desired endpoints. When retaining without full backend or
// credential verification, it also requires a complete rollout of the current
// backend and gateway revisions and the effective timeout. During a credential
// retry, servers selected by keepCredential keep their deployed credential,
// because a transient lookup failure must not withdraw a current dispatcher.
//
// The caller deletes a dispatcher that is not current. The cache can still
// hold a Deployment that a current replacement has superseded, so a cached
// "not current" is confirmed with a live read. A credential retry reads live
// from the start.
func (r *MCPToolsetReconciler) dispatcherHasCurrentEndpoints(ctx context.Context, toolset *mcpv1alpha1.MCPToolset, resolved []codemode.Endpoint, unresolved []UnresolvedServer, gatewayVersion, identitiesJSON string, retryCredentials bool, keepCredential keepDeployedCredential, wantDeclarative []string) (bool, error) {
	readers := []client.Reader{r.Client, r.APIReader}
	if retryCredentials {
		readers = readers[1:]
	}
	for _, reader := range readers {
		current, err := r.dispatcherCurrentIn(ctx, reader, toolset, resolved, unresolved, gatewayVersion, identitiesJSON, retryCredentials, keepCredential, wantDeclarative)
		if err != nil || current {
			return current, err
		}
	}
	return false, nil
}

// dispatcherCurrentIn checks the dispatcher Deployment that reader returns.
func (r *MCPToolsetReconciler) dispatcherCurrentIn(ctx context.Context, reader client.Reader, toolset *mcpv1alpha1.MCPToolset, resolved []codemode.Endpoint, unresolved []UnresolvedServer, gatewayVersion, identitiesJSON string, retryCredentials bool, keepCredential keepDeployedCredential, wantDeclarative []string) (bool, error) {
	key := client.ObjectKey{Namespace: r.DispatcherNamespace, Name: dispatcherName(toolset.Namespace, toolset.Name)}
	var deploy appsv1.Deployment
	if err := reader.Get(ctx, key, &deploy); err != nil {
		return !retryCredentials && apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	if !dispatcherOwnedBy(&deploy, toolset) {
		// Reporting a foreign Deployment as current keeps it from being
		// deleted, and reconcileDispatcher reports the collision. A credential
		// retry returns before that point and would publish a current
		// dispatcher as available, so it must not see one.
		return !retryCredentials, nil
	}
	if !deploy.DeletionTimestamp.IsZero() {
		return false, nil
	}
	if !r.dispatcherHasCurrentAccessConfig(&deploy.Spec.Template.Spec) {
		// Stop the old workload before rolling from a dispatcher that lacks
		// caller authentication or the current serving identity.
		return false, nil
	}
	retaining := len(unresolved) > 0 || retryCredentials
	if retaining {
		annotations := deploy.Spec.Template.Annotations
		// During an outage or retry we cannot rebuild from a complete, verified
		// allow-list. Retain the workload only if its backend and gateway
		// revisions are unchanged and the rollout has replaced every old replica.
		if annotations[openShellConfigVersionAnnotation] != gatewayVersion ||
			annotations[backendIdentitiesAnnotation] != identitiesJSON ||
			!dispatcherAvailable(&deploy) {
			return false, nil
		}
	}
	currentEndpoints := currentDispatcherEndpoints(toolset, resolved, unresolved)
	for _, container := range deploy.Spec.Template.Spec.Containers {
		if container.Name != dispatcherContainer {
			continue
		}
		if retaining && !slices.ContainsFunc(container.Env, func(env corev1.EnvVar) bool {
			return env.Name == envDispDefaultTimeout && env.Value == strconv.FormatInt(int64(effectiveTimeout(toolset).Seconds()), 10)
		}) {
			return false, nil
		}
		for _, env := range container.Env {
			if env.Name != envDispEndpoints {
				continue
			}
			endpoints, err := codemode.UnmarshalEndpoints(env.Value)
			if err != nil {
				return false, nil
			}
			keep := keepCredential
			if !retryCredentials || keep == nil {
				keep = func(string, *codemode.BackendCredential, bool) bool { return false }
			}
			declarative, declarativeToolset := deployedDeclarativeCredentials(deploy.Spec.Template.Annotations[declarativeCredentialsAnnotation])
			// A retained dispatcher keeps its record, so the record must
			// describe the current credential sources. A retry cannot tell.
			if !retryCredentials && (!sameServers(declarative, wantDeclarative) || (len(declarative) > 0 && declarativeToolset != toolset.UID)) {
				return false, nil
			}
			if !deployedEndpointsCurrent(endpoints, currentEndpoints, declarative, keep) {
				return false, nil
			}
			if !retryCredentials {
				return true, nil
			}
			return r.retainedCredentialsCurrent(ctx, toolset, &deploy, endpoints, declarative, declarativeToolset, keep, unresolved), nil
		}
	}
	return false, nil
}

// currentDispatcherEndpoints maps each server to the endpoint a current
// dispatcher must serve: the resolved endpoints plus, during a
// same-generation outage, the last verified endpoint of a not-ready server.
func currentDispatcherEndpoints(toolset *mcpv1alpha1.MCPToolset, resolved []codemode.Endpoint, unresolved []UnresolvedServer) map[string]codemode.Endpoint {
	currentEndpoints := make(map[string]codemode.Endpoint, len(toolset.Spec.Servers))
	for _, server := range unresolved {
		// A stale verification belongs to an earlier spec. Keep serving
		// during a same-generation outage only.
		if server.Reason == ResolveReasonNotReady {
			currentEndpoints[server.Server] = codemode.Endpoint{URL: server.credentialURL, CABundle: server.caBundle, Credential: server.credential}
		}
	}
	for _, endpoint := range resolved {
		currentEndpoints[endpoint.Server] = endpoint
	}
	return currentEndpoints
}

// declarativeCredentialRecord is the content of declarativeCredentialsAnnotation.
type declarativeCredentialRecord struct {
	ToolsetUID types.UID `json:"toolsetUID"`
	Servers    []string  `json:"servers"`
}

// deployedDeclarativeCredentials parses the declarative credential servers
// and the toolset UID that a dispatcher recorded. A missing or malformed
// record, for example on a dispatcher deployed before bindings existed, marks
// no credential as declarative, so none of them is retained during a binding
// lookup failure.
func deployedDeclarativeCredentials(annotation string) (map[string]bool, types.UID) {
	var record declarativeCredentialRecord
	if annotation == "" || json.Unmarshal([]byte(annotation), &record) != nil || record.ToolsetUID == "" {
		return nil, ""
	}
	declarative := make(map[string]bool, len(record.Servers))
	for _, server := range record.Servers {
		declarative[server] = true
	}
	return declarative, record.ToolsetUID
}

// retainedCredentialsCurrent re-checks the identities behind the deployed
// declarative credentials that are kept while their bindings cannot be read.
// The cached toolset and servers can lag behind a replacement, so the toolset
// and every server whose credential is kept are read live and compared with
// the UIDs the dispatcher recorded and its endpoint URL. A replacement or a
// changed endpoint withdraws the dispatcher. So does a failed read: an
// identity that cannot be confirmed keeps no credential.
func (r *MCPToolsetReconciler) retainedCredentialsCurrent(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, deploy *appsv1.Deployment, deployed []codemode.Endpoint,
	declarative map[string]bool, toolsetUID types.UID, keep keepDeployedCredential, unresolved []UnresolvedServer,
) bool {
	var identities map[string]backendIdentity
	checkedToolset := false
	for _, endpoint := range deployed {
		if endpoint.Credential == nil || !declarative[endpoint.Server] || !keep(endpoint.Server, endpoint.Credential, true) {
			continue
		}
		if !checkedToolset {
			checkedToolset = true
			if toolsetUID != toolset.UID ||
				json.Unmarshal([]byte(deploy.Spec.Template.Annotations[backendIdentitiesAnnotation]), &identities) != nil {
				return false
			}
			var live mcpv1alpha1.MCPToolset
			err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(toolset), &live)
			if err != nil || live.UID != toolsetUID || !live.DeletionTimestamp.IsZero() {
				return false
			}
		}
		identity, ok := identities[endpoint.Server]
		if !ok || identity.UID == "" {
			return false
		}
		outage := slices.ContainsFunc(unresolved, func(server UnresolvedServer) bool {
			return server.Server == endpoint.Server && server.Reason == ResolveReasonNotReady
		})
		binding := backendCredentialBinding{Server: endpoint.Server, ServerUID: identity.UID, URL: endpoint.URL}
		if err := r.verifyBackendCredentialRevision(ctx, toolset.Namespace, binding, identity, outage); err != nil {
			return false
		}
	}
	return true
}

// sameServers reports whether recorded names exactly the servers in want.
func sameServers(recorded map[string]bool, want []string) bool {
	if len(recorded) != len(want) {
		return false
	}
	for _, server := range want {
		if !recorded[server] {
			return false
		}
	}
	return true
}

// deployedEndpointsCurrent compares a dispatcher's deployed endpoints with the
// current ones. A server for which keepCredential is true keeps its deployed
// credential. It consumes current.
func deployedEndpointsCurrent(deployed []codemode.Endpoint, current map[string]codemode.Endpoint, declarative map[string]bool, keepCredential keepDeployedCredential) bool {
	if len(deployed) != len(current) {
		return false
	}
	for _, endpoint := range deployed {
		want, ok := current[endpoint.Server]
		if !ok || (want.URL != "" && want.URL != endpoint.URL) || want.CABundle != endpoint.CABundle ||
			(!keepCredential(endpoint.Server, endpoint.Credential, declarative[endpoint.Server]) && !equalBackendCredential(want.Credential, endpoint.Credential)) {
			return false
		}
		delete(current, endpoint.Server)
	}
	return len(current) == 0
}

// stopDispatcherWithoutCurrentAccess stops the dispatcher of toolset if it
// lacks the current access configuration. It reads only the dispatcher
// Deployment, so it does not depend on the gateway Secret or the backends.
// A terminating Deployment still passes, so a Service delete that failed
// earlier is retried.
func (r *MCPToolsetReconciler) stopDispatcherWithoutCurrentAccess(ctx context.Context, toolset *mcpv1alpha1.MCPToolset) error {
	if r.DispatcherNamespace == "" {
		return nil
	}
	key := client.ObjectKey{Namespace: r.DispatcherNamespace, Name: dispatcherName(toolset.Namespace, toolset.Name)}
	obsolete := func(reader client.Reader) (bool, error) {
		var deploy appsv1.Deployment
		if err := reader.Get(ctx, key, &deploy); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		return dispatcherOwnedBy(&deploy, toolset) && !r.dispatcherHasCurrentAccessConfig(&deploy.Spec.Template.Spec), nil
	}
	// The cache can still hold a Deployment that a current replacement has
	// superseded, so confirm with a live read before deleting anything.
	for _, reader := range []client.Reader{r.Client, r.APIReader} {
		if stop, err := obsolete(reader); err != nil || !stop {
			return err
		}
	}
	return r.disableExecution(ctx, toolset)
}

// dispatcherHasCurrentAccessConfig reports whether a dispatcher pod
// authenticates callers with the review identity and serves HTTPS with the
// current certificate: the volume, its mount, the directory the dispatcher
// reads, and an HTTPS readiness probe.
func (r *MCPToolsetReconciler) dispatcherHasCurrentAccessConfig(pod *corev1.PodSpec) bool {
	if pod.ServiceAccountName != r.DispatcherServiceAccount ||
		pod.AutomountServiceAccountToken == nil || !*pod.AutomountServiceAccountToken ||
		!slices.ContainsFunc(pod.Volumes, func(volume corev1.Volume) bool {
			return volume.Name == dispatcherTLSVolume && volume.Secret != nil && volume.Secret.SecretName == r.DispatcherTLSSecret
		}) {
		return false
	}
	index := slices.IndexFunc(pod.Containers, func(container corev1.Container) bool { return container.Name == dispatcherContainer })
	if index < 0 {
		return false
	}
	container := &pod.Containers[index]
	probe := container.ReadinessProbe
	return slices.Contains(container.Env, corev1.EnvVar{Name: codemode.EnvDispatcherTLSDir, Value: dispatcherTLSDir}) &&
		slices.ContainsFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool {
			return mount.Name == dispatcherTLSVolume && mount.MountPath == dispatcherTLSDir && mount.SubPath == "" && mount.SubPathExpr == ""
		}) &&
		probe != nil && probe.HTTPGet != nil && probe.HTTPGet.Scheme == corev1.URISchemeHTTPS
}

// deleteDispatcherWorkload stops the dispatcher from serving by deleting its
// Deployment and Service. It tolerates already-absent resources so it is
// idempotent. The ServiceAccount is left in place: it grants no serving
// capability on its own, and the MCPToolset finalizer deletes it.
func (r *MCPToolsetReconciler) deleteDispatcherWorkload(ctx context.Context, toolset *mcpv1alpha1.MCPToolset) error {
	return r.deleteDispatcherObjects(ctx, toolset, dispatcherPropagation, &corev1.Service{}, &appsv1.Deployment{})
}

// deleteDispatcherObjects deletes the named dispatcher objects of toolset. It
// skips absent objects, objects that are already being deleted, and objects
// that belong to someone else.
func (r *MCPToolsetReconciler) deleteDispatcherObjects(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, propagation metav1.DeletionPropagation, objs ...client.Object,
) error {
	if r.DispatcherNamespace == "" {
		return nil
	}
	key := client.ObjectKey{Namespace: r.DispatcherNamespace, Name: dispatcherName(toolset.Namespace, toolset.Name)}
	var errs []error
	for _, obj := range objs {
		if err := r.APIReader.Get(ctx, key, obj); err != nil {
			if !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("getting dispatcher %T: %w", obj, err))
			}
			continue
		}
		if !dispatcherOwnedBy(obj, toolset) || !obj.GetDeletionTimestamp().IsZero() {
			continue
		}
		// The UID keeps the delete on the object read above. A resource
		// version precondition would fail on every status update.
		opts := []client.DeleteOption{client.Preconditions{UID: new(obj.GetUID())}}
		_, isDeployment := obj.(*appsv1.Deployment)
		if isDeployment {
			opts = append(opts, client.PropagationPolicy(propagation))
		}
		if err := r.Delete(ctx, obj, opts...); err == nil {
			if isDeployment {
				r.recordToolsetEvent(toolset, corev1.EventTypeNormal, "DispatcherStopping", "DeleteDispatcher", "Requested foreground deletion of the dispatcher Deployment")
			}
		} else if !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("deleting dispatcher %T: %w", obj, err))
		}
	}
	return errors.Join(errs...)
}

// dispatcherAvailable reports whether the dispatcher Deployment is Available for
// its current generation: the Deployment controller has observed the latest spec,
// every desired replica is available, and the Available condition is True. This
// is what lets Ready mean "executions can actually run" rather than merely
// "resources were created".
func dispatcherAvailable(deploy *appsv1.Deployment) bool {
	if deploy == nil {
		return false
	}
	if deploy.Status.ObservedGeneration < deploy.Generation {
		return false
	}
	desired := int32(1)
	if deploy.Spec.Replicas != nil {
		desired = *deploy.Spec.Replicas
	}
	if deploy.Status.TerminatingReplicas != nil && *deploy.Status.TerminatingReplicas > 0 {
		return false
	}
	if deploy.Status.UpdatedReplicas != desired || deploy.Status.Replicas != desired || deploy.Status.AvailableReplicas != desired {
		return false
	}
	for _, c := range deploy.Status.Conditions {
		if c.Type == appsv1.DeploymentAvailable {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// mutateDispatcherDeployment sets the desired dispatcher Deployment spec in place.
func (r *MCPToolsetReconciler) mutateDispatcherDeployment(
	deploy *appsv1.Deployment,
	toolset *mcpv1alpha1.MCPToolset,
	endpointsJSON string,
	timeout time.Duration,
) {
	labels := dispatcherLabels(toolset.Namespace, toolset.Name)
	selector := dispatcherSelector(toolset.Namespace, toolset.Name)
	replicas := int32(1)

	deploy.Spec.Replicas = &replicas
	deploy.Spec.Selector = &metav1.LabelSelector{MatchLabels: selector}
	deploy.Spec.Template.Labels = labels
	deploy.Spec.Template.Spec = corev1.PodSpec{
		ServiceAccountName: r.DispatcherServiceAccount,
		// Only the dispatcher needs the review identity. The cleanup Job
		// and OpenShell guest use no Kubernetes service account token.
		AutomountServiceAccountToken:  new(true),
		TerminationGracePeriodSeconds: new(int64(dispatcherTerminationGracePeriodSeconds)),
		Volumes: []corev1.Volume{{
			Name:   dispatcherTLSVolume,
			Secret: &corev1.SecretVolumeSource{SecretName: r.DispatcherTLSSecret},
		}},
		SecurityContext: dispatcherPodSecurityContext(),
		Containers: []corev1.Container{{
			Name:  dispatcherContainer,
			Image: r.DispatcherImage,
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("10m"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("256Mi"),
				},
			},
			Ports: []corev1.ContainerPort{{
				Name:          dispatcherPortName,
				ContainerPort: dispatcherPort,
				Protocol:      corev1.ProtocolTCP,
			}},
			// A readiness probe so the Deployment reports Available only once the
			// dispatcher is actually listening; a crash-looping or not-yet-serving
			// pod then keeps the toolset out of Ready (gated on availability).
			ReadinessProbe: &corev1.Probe{
				HTTPGet: &corev1.HTTPGetAction{
					Path: "/healthz", Port: intstr.FromString(dispatcherPortName), Scheme: corev1.URISchemeHTTPS,
				},
				InitialDelaySeconds: 2,
				PeriodSeconds:       10,
			},
			Env: []corev1.EnvVar{
				{Name: envDispToolset, Value: toolset.Name},
				{Name: envDispNamespace, Value: toolset.Namespace},
				{Name: envDispRunnerImage, Value: r.RunnerImage},
				{Name: envDispEndpoints, Value: endpointsJSON},
				{Name: envDispDefaultTimeout, Value: strconv.FormatInt(int64(timeout.Seconds()), 10)},
				{Name: envDispListenAddr, Value: fmt.Sprintf(":%d", dispatcherPort)},
				{Name: codemode.EnvDispatcherTLSDir, Value: dispatcherTLSDir},
			},
			VolumeMounts:    []corev1.VolumeMount{{Name: dispatcherTLSVolume, MountPath: dispatcherTLSDir, ReadOnly: true}},
			SecurityContext: dispatcherContainerSecurityContext(),
		}},
	}
}

func dispatcherPodSecurityContext() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsNonRoot:   new(true),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

func dispatcherContainerSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(false),
		ReadOnlyRootFilesystem:   new(true),
		RunAsNonRoot:             new(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}
