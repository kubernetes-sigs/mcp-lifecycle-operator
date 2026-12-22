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

package framework

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpcontroller "github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/controller"
)

const backingServiceKind = "Service"

// UpgradeReader is the part of e2e-framework's resource client used by upgrade checks.
type UpgradeReader interface {
	Get(context.Context, string, string, k8s.Object) error
	List(context.Context, k8s.ObjectList, ...resources.ListOption) error
}

// ResourceGetter is retained for checks that only need named resources.
type ResourceGetter interface {
	Get(context.Context, string, string, k8s.Object) error
}

// PodIdentity records the pod identity and container restart counts.
type PodIdentity struct {
	UID      string
	Restarts map[string]int32
}

// UpgradeResources records baseline configuration and identities that must survive disruption.
type UpgradeResources struct {
	Namespace          string
	Name               string
	Generation         int64
	Spec               mcpv1.MCPServerSpec
	MCPServerUID       string
	Labels             map[string]string
	Annotations        map[string]string
	DeploymentUID      string
	DeploymentReplicas int32
	DeploymentTemplate corev1.PodTemplateSpec
	Pods               map[string]PodIdentity
	ServiceUID         string
	NetworkPolicyUID   string
}

// UpgradePhase carries the discovered base API, or selects typed v1 after cutover.
type UpgradePhase string

const PostUpgrade UpgradePhase = ""

// ReadUpgradeMCPServer reads historical APIs without importing their Go packages.
// Common fixture JSON is decoded into v1 data, never production conversion code.
func ReadUpgradeMCPServer(ctx context.Context, r ResourceGetter, namespace, name string, phase UpgradePhase) (*mcpv1.MCPServer, error) {
	server := &mcpv1.MCPServer{}
	if phase != PostUpgrade {
		gv, err := schema.ParseGroupVersion(string(phase))
		if err != nil || gv.Group != "mcp.x-k8s.io" || len(validation.IsDNS1035Label(gv.Version)) != 0 {
			return nil, fmt.Errorf("invalid base MCPServer API %q", phase)
		}
		base := &unstructured.Unstructured{}
		base.SetGroupVersionKind(schema.FromAPIVersionAndKind(string(phase), "MCPServer"))
		if err := r.Get(ctx, name, namespace, base); err != nil {
			return nil, err
		}
		// The fixture uses common JSON fields. Never use production conversion
		// to manufacture expected migration data.
		data, err := json.Marshal(base)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, server); err != nil {
			return nil, err
		}
	} else {
		if err := r.Get(ctx, name, namespace, server); err != nil {
			return nil, err
		}
	}
	return server, nil
}

// CaptureUpgradeResources records the pre-upgrade MCPServer and its backing resources.
func CaptureUpgradeResources(ctx context.Context, r UpgradeReader, namespace, name string, phase UpgradePhase) (UpgradeResources, error) {
	ids := UpgradeResources{Namespace: namespace, Name: name}
	server, err := ReadUpgradeMCPServer(ctx, r, namespace, name, phase)
	if err != nil {
		return ids, fmt.Errorf("get MCPServer: %w", err)
	}
	ids.Generation = server.Generation
	ids.Spec = server.DeepCopy().Spec
	ids.MCPServerUID = string(server.UID)
	ids.Labels = server.DeepCopy().Labels
	ids.Annotations = server.DeepCopy().Annotations
	dep := &appsv1.Deployment{}
	if err := r.Get(ctx, name, namespace, dep); err != nil {
		return ids, fmt.Errorf("get backing Deployment: %w", err)
	}
	ids.DeploymentUID = string(dep.UID)
	if dep.Spec.Replicas != nil {
		ids.DeploymentReplicas = *dep.Spec.Replicas
	}
	ids.DeploymentTemplate = *dep.Spec.Template.DeepCopy()
	pods := &corev1.PodList{}
	selector, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil {
		return ids, fmt.Errorf("parse backing Deployment selector: %w", err)
	}
	if err := r.List(ctx, pods, resources.WithFieldSelector("metadata.namespace="+namespace), resources.WithLabelSelector(selector.String())); err != nil {
		return ids, fmt.Errorf("list backing Deployment pods: %w", err)
	}
	ids.Pods = make(map[string]PodIdentity, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		restarts := make(map[string]int32, len(pod.Status.ContainerStatuses))
		for _, status := range pod.Status.ContainerStatuses {
			restarts[status.Name] = status.RestartCount
		}
		ids.Pods[pod.Name] = PodIdentity{UID: string(pod.UID), Restarts: restarts}
	}
	svc := &corev1.Service{}
	if err := r.Get(ctx, name, namespace, svc); err != nil {
		return ids, fmt.Errorf("get backing Service: %w", err)
	}
	ids.ServiceUID = string(svc.UID)
	netpol := &networkingv1.NetworkPolicy{}
	if err := r.Get(ctx, name, namespace, netpol); err != nil {
		return ids, fmt.Errorf("get backing NetworkPolicy: %w", err)
	}
	ids.NetworkPolicyUID = string(netpol.UID)
	return ids, nil
}

// CheckUpgradeSample checks the post-upgrade v1 CR and backing resources,
// collecting failures without skipping the MCP probe.
func CheckUpgradeSample(ctx context.Context, r UpgradeReader, ids UpgradeResources, probe func(context.Context) error) error {
	var errs []error
	server := &mcpv1.MCPServer{}
	if err := r.Get(ctx, ids.Name, ids.Namespace, server); err != nil {
		errs = append(errs, fmt.Errorf("get MCPServer: %w", err))
	} else {
		if string(server.UID) != ids.MCPServerUID {
			errs = append(errs, fmt.Errorf("MCPServer UID changed: got %q, want %q", server.UID, ids.MCPServerUID))
		}
		if server.Generation != ids.Generation || !equality.Semantic.DeepEqual(server.Spec, ids.Spec) {
			errs = append(errs, fmt.Errorf("stable MCPServer desired state changed from generation %d", ids.Generation))
		}
		if server.Status.ObservedGeneration < ids.Generation {
			errs = append(errs, fmt.Errorf("MCPServer observed generation regressed below baseline %d: got %d", ids.Generation, server.Status.ObservedGeneration))
		}
		for _, kind := range []string{mcpcontroller.ConditionTypeAvailable, mcpcontroller.ConditionTypeAccepted} {
			condition := meta.FindStatusCondition(server.Status.Conditions, kind)
			if condition == nil || condition.Status != metav1.ConditionTrue {
				errs = append(errs, fmt.Errorf("MCPServer condition %s is missing or not True", kind))
			}
		}
	}
	errs = append(errs, CheckUpgradeBackingSample(ctx, r, ids, probe))
	return errors.Join(errs...)
}

// CheckUpgradeBackingSample checks workload identity and availability throughout
// cutover without depending on an MCPServer API that is not served in both phases.
func CheckUpgradeBackingSample(ctx context.Context, r UpgradeReader, ids UpgradeResources, probe func(context.Context) error) error {
	var errs []error
	for _, resource := range []struct {
		kind string
		uid  string
		obj  k8s.Object
	}{
		{"Deployment", ids.DeploymentUID, &appsv1.Deployment{}},
		{backingServiceKind, ids.ServiceUID, &corev1.Service{}},
		{"NetworkPolicy", ids.NetworkPolicyUID, &networkingv1.NetworkPolicy{}},
	} {
		if err := r.Get(ctx, ids.Name, ids.Namespace, resource.obj); err != nil {
			errs = append(errs, fmt.Errorf("get backing %s: %w", resource.kind, err))
			continue
		}
		if string(resource.obj.GetUID()) != resource.uid {
			errs = append(errs, fmt.Errorf("backing %s UID changed: got %q, want %q", resource.kind, resource.obj.GetUID(), resource.uid))
		}
		if resource.kind == "Deployment" {
			dep := resource.obj.(*appsv1.Deployment)
			if !equality.Semantic.DeepEqual(dep.Spec.Template, ids.DeploymentTemplate) {
				errs = append(errs, errors.New("backing Deployment pod template changed"))
			}
			if dep.Spec.Replicas == nil || *dep.Spec.Replicas != ids.DeploymentReplicas {
				errs = append(errs, fmt.Errorf("backing Deployment desired replicas changed: got %v, want %d", dep.Spec.Replicas, ids.DeploymentReplicas))
			}
			if err := checkStablePods(ctx, r, dep, ids.Pods); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if probe != nil {
		if err := probe(ctx); err != nil {
			errs = append(errs, fmt.Errorf("MCP endpoint probe: %w", err))
		}
	}
	return errors.Join(errs...)
}

func checkStablePods(ctx context.Context, r UpgradeReader, dep *appsv1.Deployment, baseline map[string]PodIdentity) error {
	selector, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil {
		return fmt.Errorf("parse backing Deployment selector: %w", err)
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, resources.WithFieldSelector("metadata.namespace="+dep.Namespace), resources.WithLabelSelector(selector.String())); err != nil {
		return fmt.Errorf("list backing Deployment pods: %w", err)
	}
	var errs []error
	if len(pods.Items) != len(baseline) {
		errs = append(errs, fmt.Errorf("backing Deployment pod count changed: got %d, want %d", len(pods.Items), len(baseline)))
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		want, ok := baseline[pod.Name]
		if !ok {
			errs = append(errs, fmt.Errorf("unexpected backing Deployment pod %q", pod.Name))
			continue
		}
		if string(pod.UID) != want.UID {
			errs = append(errs, fmt.Errorf("backing Deployment pod %q UID changed: got %q, want %q", pod.Name, pod.UID, want.UID))
		}
		restarts := make(map[string]int32, len(pod.Status.ContainerStatuses))
		for _, status := range pod.Status.ContainerStatuses {
			restarts[status.Name] = status.RestartCount
		}
		if !equality.Semantic.DeepEqual(restarts, want.Restarts) {
			errs = append(errs, fmt.Errorf("backing Deployment pod %q restart counts changed: got %v, want %v", pod.Name, restarts, want.Restarts))
		}
	}
	return errors.Join(errs...)
}

// CheckMutableReplicaState requires a fresh MCPServer generation and a fully ready Deployment.
func CheckMutableReplicaState(ctx context.Context, r ResourceGetter, ids UpgradeResources, previousGeneration int64, desired int32, phase UpgradePhase) error {
	server, err := ReadUpgradeMCPServer(ctx, r, ids.Namespace, ids.Name, phase)
	if err != nil {
		return fmt.Errorf("get mutable MCPServer: %w", err)
	}
	if string(server.UID) != ids.MCPServerUID {
		return fmt.Errorf("mutable MCPServer UID changed: got %q, want %q", server.UID, ids.MCPServerUID)
	}
	if server.Generation <= previousGeneration || server.Status.ObservedGeneration < server.Generation || !MCPServerReadyAtGeneration(server) {
		return fmt.Errorf("mutable MCPServer has not observed ready generation: generation=%d previous=%d observed=%d", server.Generation, previousGeneration, server.Status.ObservedGeneration)
	}
	if server.Spec.Runtime.Replicas == nil || *server.Spec.Runtime.Replicas != desired {
		return fmt.Errorf("mutable MCPServer desired replicas are not %d", desired)
	}
	dep := &appsv1.Deployment{}
	if err := r.Get(ctx, ids.Name, ids.Namespace, dep); err != nil {
		return fmt.Errorf("get mutable backing Deployment: %w", err)
	}
	if string(dep.UID) != ids.DeploymentUID {
		return fmt.Errorf("mutable backing Deployment UID changed: got %q, want %q", dep.UID, ids.DeploymentUID)
	}
	for _, resource := range []struct {
		kind string
		uid  string
		obj  k8s.Object
	}{
		{backingServiceKind, ids.ServiceUID, &corev1.Service{}},
		{"NetworkPolicy", ids.NetworkPolicyUID, &networkingv1.NetworkPolicy{}},
	} {
		if err := r.Get(ctx, ids.Name, ids.Namespace, resource.obj); err != nil {
			return fmt.Errorf("get mutable backing %s: %w", resource.kind, err)
		}
		if string(resource.obj.GetUID()) != resource.uid {
			return fmt.Errorf("mutable backing %s UID changed: got %q, want %q", resource.kind, resource.obj.GetUID(), resource.uid)
		}
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != desired || dep.Status.ObservedGeneration < dep.Generation ||
		dep.Status.Replicas != desired || dep.Status.ReadyReplicas != desired || dep.Status.AvailableReplicas != desired {
		return fmt.Errorf("mutable Deployment is not fully ready at %d replicas: spec=%v status=%+v generation=%d/%d", desired, dep.Spec.Replicas, dep.Status, dep.Status.ObservedGeneration, dep.Generation)
	}
	return nil
}

// MCPServerReadyAtGeneration rejects stale status left behind by the previous controller.
func MCPServerReadyAtGeneration(server *mcpv1.MCPServer) bool {
	if server.Status.ObservedGeneration < server.Generation {
		return false
	}
	for _, kind := range []string{mcpcontroller.ConditionTypeAvailable, mcpcontroller.ConditionTypeAccepted} {
		condition := meta.FindStatusCondition(server.Status.Conditions, kind)
		if condition == nil || condition.Status != metav1.ConditionTrue || condition.ObservedGeneration < server.Generation {
			return false
		}
	}
	return true
}

// Bounds for the post-upgrade v1 read. Each GET gets its own short deadline so
// one request stuck on the webhook Service cutover cannot use up the window.
const (
	upgradeV1ReadAttemptTimeout = 2 * time.Second
	upgradeV1ReadTimeout        = 30 * time.Second
)

// CheckUpgradeV1Read checks legacy-supported desired data before any post-upgrade write.
// Use the native typed v1 client without invoking a Go API conversion.
func CheckUpgradeV1Read(ctx context.Context, r ResourceGetter, ids UpgradeResources) error {
	server, err := readUpgradeV1MCPServer(ctx, r, ids, upgradeV1ReadAttemptTimeout, upgradeV1ReadTimeout)
	if err != nil {
		return fmt.Errorf("read upgraded MCPServer through v1: %w", err)
	}
	if string(server.GetUID()) != ids.MCPServerUID || server.GetName() != ids.Name || server.GetNamespace() != ids.Namespace || server.GetGeneration() != ids.Generation {
		return fmt.Errorf("v1 MCPServer identity/generation changed for %s/%s", ids.Namespace, ids.Name)
	}
	for key, value := range ids.Labels {
		if got, ok := server.GetLabels()[key]; !ok || got != value {
			return fmt.Errorf("v1 MCPServer label %q changed", key)
		}
	}
	for key, value := range ids.Annotations {
		if got, ok := server.GetAnnotations()[key]; !ok || got != value {
			return fmt.Errorf("v1 MCPServer annotation %q changed", key)
		}
	}
	// These paths have the same documented meaning in alpha, beta and v1.
	// Compare against the saved, intent-checked baseline, not a v1-to-beta round trip.
	data, err := json.Marshal(ids.Spec)
	if err != nil {
		return fmt.Errorf("encode migration baseline spec: %w", err)
	}
	var spec map[string]any
	if err := json.Unmarshal(data, &spec); err != nil {
		return err
	}
	// Normalize JSON numbers on both sides, independent of the client's decoder.
	data, err = json.Marshal(server.Spec)
	if err != nil {
		return fmt.Errorf("encode v1 spec: %w", err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		return err
	}
	const (
		sourceField = "source"
		configField = "config"
	)
	for _, path := range [][]string{
		{sourceField, "type"}, {sourceField, "containerImage", "ref"}, {sourceField, "containerImage", "pullPolicy"},
		{configField, "arguments"}, {configField, "port"}, {configField, "path"}, {configField, "env"},
		{"runtime", "replicas"}, {"extraLabels"}, {"extraAnnotations"},
	} {
		want, _, err := unstructured.NestedFieldNoCopy(spec, path...)
		if err != nil {
			return err
		}
		value, _, err := unstructured.NestedFieldNoCopy(got, path...)
		if err != nil || !reflect.DeepEqual(value, want) {
			return fmt.Errorf("v1 MCPServer spec.%s changed: got %v, want %v (read: %v)", strings.Join(path, "."), value, want, err)
		}
	}
	return nil
}

// readUpgradeV1MCPServer reads the MCPServer through v1 within window, giving each
// GET its own attempt deadline. It retries only GETs that hit that deadline or
// the conversion webhook Service cutover refusal; every other error is final.
// When the window or the caller ends, the error keeps the last refusal and the
// last attempt timeout, so a later timeout cannot hide an earlier refusal.
func readUpgradeV1MCPServer(ctx context.Context, r ResourceGetter, ids UpgradeResources, attempt, window time.Duration) (*mcpv1.MCPServer, error) {
	var server *mcpv1.MCPServer
	var lastRefusal, lastTimeout error
	err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, window, true, func(ctx context.Context) (bool, error) {
		attemptCtx, cancel := context.WithTimeout(ctx, attempt)
		defer cancel()
		got := &mcpv1.MCPServer{}
		err := r.Get(attemptCtx, ids.Name, ids.Namespace, got)
		switch {
		case err == nil:
			server = got
			return true, nil
		case isConversionCutoverRefusal(err):
			lastRefusal = err
			return false, nil
		case ctx.Err() != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)):
			// The window or the caller ended mid-GET. Keep the last retryable
			// causes; the poll reports the interruption.
			if lastRefusal == nil && lastTimeout == nil {
				lastTimeout = err
			}
			return false, nil
		case attemptCtx.Err() != nil && errors.Is(err, context.DeadlineExceeded):
			lastTimeout = fmt.Errorf("v1 GET exceeded its %s attempt deadline: %w", attempt, err)
			return false, nil
		default:
			return false, err
		}
	})
	if err != nil {
		if wait.Interrupted(err) {
			if lastRefusal != nil {
				lastRefusal = fmt.Errorf("last conversion cutover refusal: %w", lastRefusal)
			}
			err = errors.Join(err, lastRefusal, lastTimeout)
		}
		return nil, err
	}
	return server, nil
}

// isConversionCutoverRefusal reports the conversion webhook transport refusal
// seen while the webhook Service moves to the new manager pod. API Status
// serialization loses net.OpError, so match only that observed message and not
// conversion failures.
func isConversionCutoverRefusal(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	s := status.Status()
	return s.Code == 500 && s.Reason == metav1.StatusReasonUnknown &&
		strings.HasPrefix(s.Message, "conversion webhook for ") &&
		strings.Contains(s.Message, ` failed: Post "https://`) &&
		strings.Contains(s.Message, `/convert?`) && strings.Contains(s.Message, ": dial tcp ") &&
		strings.HasSuffix(s.Message, ": connect: connection refused")
}

// ValidateMCPInitializeResponse validates a JSON-RPC initialize result in JSON or SSE form.
func ValidateMCPInitializeResponse(contentType string, body []byte) error {
	var messages [][]byte
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		var data []string
		for rawLine := range strings.SplitSeq(string(body), "\n") {
			line := strings.TrimSuffix(rawLine, "\r")
			if after, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimSpace(after))
			} else if line == "" && len(data) > 0 {
				messages = append(messages, []byte(strings.Join(data, "\n")))
				data = nil
			}
		}
		if len(data) > 0 {
			messages = append(messages, []byte(strings.Join(data, "\n")))
		}
	} else {
		messages = append(messages, body)
	}
	var parseErr error
	for _, message := range messages {
		var response struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Result  struct {
				ServerInfo struct {
					Name    string  `json:"name"`
					Version *string `json:"version"`
				} `json:"serverInfo"`
			} `json:"result"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(message, &response); err != nil {
			parseErr = err
			continue
		}
		var id int
		if err := json.Unmarshal(response.ID, &id); err != nil || id != 1 {
			continue
		}
		if response.JSONRPC != "2.0" || len(response.Error) > 0 || response.Result.ServerInfo.Name == "" || response.Result.ServerInfo.Version == nil {
			return fmt.Errorf("initialize JSON-RPC response is an error or has no valid serverInfo: %s", message)
		}
		return nil
	}
	if parseErr != nil {
		return fmt.Errorf("decode initialize response: %w", parseErr)
	}
	return fmt.Errorf("initialize response has no matching JSON-RPC result (id 1): %s", strconv.Quote(string(body)))
}
