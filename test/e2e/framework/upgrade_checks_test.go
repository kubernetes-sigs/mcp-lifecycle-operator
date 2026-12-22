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
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpcontroller "github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/controller"
)

type sampleClient struct {
	server      mcpv1.MCPServer
	v1          unstructured.Unstructured
	dep         appsv1.Deployment
	svc         corev1.Service
	netpol      networkingv1.NetworkPolicy
	err         error
	failAt      int
	gets        int
	pods        corev1.PodList
	listOptions []metav1.ListOptions
	mcpAPIs     []schema.GroupVersion
}

func (c *sampleClient) Get(_ context.Context, name, namespace string, obj k8s.Object) error {
	c.gets++
	if c.err != nil && (c.failAt == 0 || c.gets == c.failAt) {
		return c.err
	}
	switch out := obj.(type) {
	case *mcpv1.MCPServer:
		c.mcpAPIs = append(c.mcpAPIs, mcpv1.SchemeGroupVersion)
		*out = *c.server.DeepCopy()
	case *unstructured.Unstructured:
		gv := out.GroupVersionKind().GroupVersion()
		c.mcpAPIs = append(c.mcpAPIs, gv)
		if gv.Version == "v1" {
			*out = *c.v1.DeepCopy()
			return nil
		}
		data, err := json.Marshal(c.server)
		if err != nil {
			return err
		}
		return json.Unmarshal(data, &out.Object)
	case *appsv1.Deployment:
		*out = *c.dep.DeepCopy()
	case *corev1.Service:
		*out = *c.svc.DeepCopy()
	case *networkingv1.NetworkPolicy:
		*out = *c.netpol.DeepCopy()
	default:
		return errors.New("unexpected object")
	}
	return nil
}

// Feed literal migration wire fixtures to the typed v1 checker.
type migrationSampleReader struct{ *sampleClient }

func (c migrationSampleReader) Get(ctx context.Context, name, namespace string, obj k8s.Object) error {
	wire := &unstructured.Unstructured{}
	wire.SetGroupVersionKind(schema.FromAPIVersionAndKind("mcp.x-k8s.io/v1", "MCPServer"))
	if err := c.sampleClient.Get(ctx, name, namespace, wire); err != nil {
		return err
	}
	data, err := json.Marshal(wire)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, obj.(*mcpv1.MCPServer))
}

func (c *sampleClient) List(_ context.Context, obj k8s.ObjectList, options ...resources.ListOption) error {
	if out, ok := obj.(*corev1.PodList); ok {
		listOptions := &metav1.ListOptions{}
		for _, option := range options {
			option(listOptions)
		}
		c.listOptions = append(c.listOptions, *listOptions)
		fieldSelector, err := fields.ParseSelector(listOptions.FieldSelector)
		if err != nil {
			return err
		}
		labelSelector, err := labels.Parse(listOptions.LabelSelector)
		if err != nil {
			return err
		}
		out.Items = nil
		for _, pod := range c.pods.Items {
			if fieldSelector.Matches(fields.Set{"metadata.namespace": pod.Namespace}) && labelSelector.Matches(labels.Set(pod.Labels)) {
				out.Items = append(out.Items, *pod.DeepCopy())
			}
		}
		return nil
	}
	return errors.New("unexpected list")
}

func assertPodListSelectors(t *testing.T, options metav1.ListOptions) {
	t.Helper()
	if options.FieldSelector != "metadata.namespace=ns" || options.LabelSelector != "app=server" {
		t.Fatalf("pod list selectors = field %q, label %q", options.FieldSelector, options.LabelSelector)
	}
}

func TestReadUpgradeMCPServerUsesExplicitPhase(t *testing.T) {
	for _, tc := range []struct {
		phase UpgradePhase
		api   schema.GroupVersion
	}{{UpgradePhase("mcp.x-k8s.io/v2beta10"), schema.GroupVersion{Group: "mcp.x-k8s.io", Version: "v2beta10"}}, {PostUpgrade, mcpv1.SchemeGroupVersion}} {
		t.Run(tc.api.Version, func(t *testing.T) {
			client := &sampleClient{server: mcpv1.MCPServer{
				Name: "server", Namespace: "ns", UID: "server-uid", Generation: 4,
				Spec:   mcpv1.MCPServerSpec{Runtime: mcpv1.RuntimeConfig{Replicas: new(int32(2))}},
				Status: mcpv1.MCPServerStatus{ObservedGeneration: 4},
			}}
			got, err := ReadUpgradeMCPServer(t.Context(), client, "ns", "server", tc.phase)
			if err != nil {
				t.Fatal(err)
			}
			if len(client.mcpAPIs) != 1 || client.mcpAPIs[0] != tc.api || got.UID != "server-uid" || got.Generation != 4 ||
				got.Spec.Runtime.Replicas == nil || *got.Spec.Runtime.Replicas != 2 || got.Status.ObservedGeneration != 4 {
				t.Fatalf("phase API or common fields lost: APIs=%v got=%+v", client.mcpAPIs, got)
			}
			client.err = errors.New("phase API unavailable")
			if _, err := ReadUpgradeMCPServer(t.Context(), client, "ns", "server", tc.phase); !errors.Is(err, client.err) {
				t.Fatalf("phase API failure hidden: %v", err)
			}
		})
	}
	client := &sampleClient{}
	if _, err := ReadUpgradeMCPServer(t.Context(), client, "ns", "server", UpgradePhase("invalid")); err == nil || client.gets != 0 {
		t.Fatalf("unknown phase must fail without an API request: gets=%d err=%v", client.gets, err)
	}
}

func TestCheckUpgradeSampleContinuesByReturningErrors(t *testing.T) {
	client := &sampleClient{
		server: mcpv1.MCPServer{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "ns", UID: "server-uid"}, Status: mcpv1.MCPServerStatus{Conditions: []metav1.Condition{
			{Type: mcpcontroller.ConditionTypeAvailable, Status: metav1.ConditionTrue},
			{Type: mcpcontroller.ConditionTypeAccepted, Status: metav1.ConditionTrue},
			{Type: "Verified", Status: metav1.ConditionTrue},
		}}},
		v1:  unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "server", "namespace": "ns", "uid": "server-uid"}}},
		dep: appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", UID: "dep-uid"}, Spec: appsv1.DeploymentSpec{Replicas: new(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "server"}}}},
		pods: corev1.PodList{Items: []corev1.Pod{
			//nolint:modernize // Keep keyed fields for external Kubernetes API structs.
			{ObjectMeta: metav1.ObjectMeta{Name: "server-0", Namespace: "ns", UID: "pod-uid", Labels: map[string]string{"app": "server"}}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "server", RestartCount: 0}}}},
			//nolint:modernize // Keep keyed fields for external Kubernetes API structs.
			{ObjectMeta: metav1.ObjectMeta{Name: "server-0", Namespace: "other-ns", UID: "other-pod-uid", Labels: map[string]string{"app": "server"}}},
		}},
		svc:    corev1.Service{ObjectMeta: metav1.ObjectMeta{UID: "svc-uid"}},
		netpol: networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{UID: "netpol-uid"}},
	}
	captured, err := CaptureUpgradeResources(context.Background(), client, "ns", "server", PostUpgrade)
	if err != nil {
		t.Fatal(err)
	}
	ids := captured
	if ids.Namespace != "ns" || ids.Name != "server" || ids.MCPServerUID != "server-uid" || ids.DeploymentUID != "dep-uid" || ids.ServiceUID != "svc-uid" || ids.NetworkPolicyUID != "netpol-uid" || len(ids.Pods) != 1 || ids.Pods["server-0"].UID != "pod-uid" {
		t.Fatalf("captured baseline = %+v", ids)
	}
	assertPodListSelectors(t, client.listOptions[0])
	if err := CheckUpgradeSample(context.Background(), client, ids, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	assertPodListSelectors(t, client.listOptions[1])
	client.server.ResourceVersion = "changed"
	client.server.Status.Replicas = 1
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err != nil {
		t.Fatalf("bookkeeping status update was rejected: %v", err)
	}
	client.pods.Items[0].UID = "replacement"
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err == nil || !strings.Contains(err.Error(), "UID changed") {
		t.Fatalf("stable pod replacement was accepted: %v", err)
	}
	client.pods.Items[0].UID = "pod-uid"
	client.pods.Items[0].Status.ContainerStatuses[0].RestartCount++
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err == nil || !strings.Contains(err.Error(), "restart counts changed") {
		t.Fatalf("stable pod restart was accepted: %v", err)
	}
	client.pods.Items[0].Status.ContainerStatuses[0].RestartCount--
	client.dep.Spec.Template.Labels = map[string]string{"changed": "true"}
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err == nil || !strings.Contains(err.Error(), "template changed") {
		t.Fatalf("stable template change was accepted: %v", err)
	}
	client.dep.Spec.Template.Labels = nil
	client.dep.Spec.Replicas = new(int32(2))
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err == nil || !strings.Contains(err.Error(), "desired replicas changed") {
		t.Fatalf("stable Deployment replica change was accepted: %v", err)
	}
	client.dep.Spec.Replicas = new(int32(1))
	client.server.Generation++
	client.server.Spec.ExtraAnnotations = map[string]string{"changed": "true"}
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err == nil || !strings.Contains(err.Error(), "desired state changed") {
		t.Fatalf("stable desired state change was accepted: %v", err)
	}
	client.server.Generation--
	client.server.Spec.ExtraAnnotations = nil
	probeErr := errors.New("temporarily unavailable")
	calls := 0
	if err := CheckUpgradeSample(context.Background(), client, ids, func(context.Context) error { calls++; return probeErr }); !errors.Is(err, probeErr) {
		t.Fatalf("probe error not returned: %v", err)
	}
	if calls != 1 {
		t.Fatalf("availability probe retried an outage: calls=%d", calls)
	}
	if err := CheckUpgradeV1Read(context.Background(), migrationSampleReader{client}, ids); err != nil {
		t.Fatalf("same object not readable through v1: %v", err)
	}
	client.v1.SetUID("replacement")
	if err := CheckUpgradeV1Read(context.Background(), migrationSampleReader{client}, ids); err == nil {
		t.Fatal("replacement v1 resource was accepted")
	}
	client.err = errors.New("API temporarily unavailable")
	for failAt := 1; failAt <= 4; failAt++ {
		client.gets, client.failAt = 0, failAt
		if _, err := CaptureUpgradeResources(context.Background(), client, "ns", "server", PostUpgrade); !errors.Is(err, client.err) {
			t.Fatalf("baseline capture ignored resource lookup %d failure: %v", failAt, err)
		}
	}
	client.failAt = 0
	if err := CheckUpgradeV1Read(context.Background(), migrationSampleReader{client}, ids); !errors.Is(err, client.err) {
		t.Fatalf("v1 API error not returned: %v", err)
	}
	if err := CheckUpgradeSample(context.Background(), client, ids, nil); err == nil {
		t.Fatal("API error not returned")
	}
}

func TestCheckUpgradeV1ReadPreservesLegacyIntent(t *testing.T) {
	base := NewMCPServer("server", "ns", WithPath("/mcp"), WithReplicas(2),
		WithExtraLabels(map[string]string{"fixture": "legacy"}), WithExtraAnnotations(map[string]string{"fixture": "intent"}))
	data, err := json.Marshal(base.Spec)
	if err != nil {
		t.Fatal(err)
	}
	baseline := &mcpv1.MCPServer{}
	if err := json.Unmarshal(data, &baseline.Spec); err != nil {
		t.Fatal(err)
	}
	baseline.Spec.Source.ContainerImage.Ref = "example.test/server:v1"
	baseline.Spec.Source.ContainerImage.PullPolicy = corev1.PullIfNotPresent
	baseline.Spec.Config.Env = []corev1.EnvVar{{Name: "FIXTURE", Value: "legacy"}}
	ids := UpgradeResources{Name: "server", Namespace: "ns", MCPServerUID: "server-uid", Generation: 2,
		Spec: baseline.Spec, Labels: map[string]string{"fixture": "legacy", "empty-label": ""}, Annotations: map[string]string{"create-token": "own-token", "empty-annotation": ""}}
	// A literal v1 wire fixture, not a conversion of the beta baseline.
	const wire = `{"apiVersion":"mcp.x-k8s.io/v1","kind":"MCPServer","metadata":{"name":"server","namespace":"ns","uid":"server-uid","generation":2,"labels":{"fixture":"legacy","empty-label":"","additional":"allowed"},"annotations":{"create-token":"own-token","empty-annotation":"","additional":"allowed"}},"spec":{"source":{"type":"ContainerImage","containerImage":{"ref":"example.test/server:v1","pullPolicy":"IfNotPresent"}},"config":{"port":8080,"path":"/mcp","arguments":["--port","8080","--read-only"],"env":[{"name":"FIXTURE","value":"legacy"}]},"runtime":{"replicas":2},"extraLabels":{"fixture":"legacy"},"extraAnnotations":{"fixture":"intent"}},"status":{"conditions":[{"type":"Available","status":"True"}]}}`
	client := &sampleClient{}
	if err := json.Unmarshal([]byte(wire), &client.v1); err != nil {
		t.Fatal(err)
	}
	if err := CheckUpgradeV1Read(t.Context(), migrationSampleReader{client}, ids); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		path  []string
		value any
	}{
		{"name", []string{"metadata", "name"}, "other"},
		{"namespace", []string{"metadata", "namespace"}, "other"},
		{"generation", []string{"metadata", "generation"}, int64(3)},
		{"labels", []string{"metadata", "labels"}, map[string]any{"fixture": "changed", "empty-label": ""}},
		{"annotations", []string{"metadata", "annotations"}, map[string]any{"create-token": "changed", "empty-annotation": ""}},
		{"missing-empty-label", []string{"metadata", "labels"}, map[string]any{"fixture": "legacy"}},
		{"missing-empty-annotation", []string{"metadata", "annotations"}, map[string]any{"create-token": "own-token"}},
	} {
		t.Run("changed-"+tc.name, func(t *testing.T) {
			changed := &sampleClient{v1: *client.v1.DeepCopy()}
			if err := unstructured.SetNestedField(changed.v1.Object, tc.value, tc.path...); err != nil {
				t.Fatal(err)
			}
			if err := CheckUpgradeV1Read(t.Context(), migrationSampleReader{changed}, ids); err == nil || changed.gets != 1 {
				t.Fatalf("changed metadata accepted or retried: gets=%d, err=%v", changed.gets, err)
			}
		})
	}
	for _, path := range [][]string{
		{"metadata", "uid"}, {"metadata", "name"}, {"metadata", "namespace"}, {"metadata", "generation"},
		{"metadata", "labels"}, {"metadata", "annotations"},
		{"spec", "source", "type"}, {"spec", "source", "containerImage", "ref"}, {"spec", "source", "containerImage", "pullPolicy"},
		{"spec", "config", "port"}, {"spec", "config", "path"}, {"spec", "config", "arguments"}, {"spec", "config", "env"},
		{"spec", "runtime", "replicas"}, {"spec", "extraLabels"}, {"spec", "extraAnnotations"},
	} {
		t.Run(strings.Join(path, "."), func(t *testing.T) {
			broken := &sampleClient{v1: *client.v1.DeepCopy()}
			unstructured.RemoveNestedField(broken.v1.Object, path...)
			if err := CheckUpgradeV1Read(t.Context(), migrationSampleReader{broken}, ids); err == nil || broken.gets != 1 {
				t.Fatalf("lost migration data accepted or retried: gets=%d, err=%v", broken.gets, err)
			}
		})
	}
	unstructured.RemoveNestedField(client.v1.Object, "status")
	if err := CheckUpgradeV1Read(t.Context(), migrationSampleReader{client}, ids); err != nil {
		t.Fatalf("volatile status must not be compared: %v", err)
	}
}

const conversionRefusal = `conversion webhook for mcp.x-k8s.io/v1beta1, Kind=MCPServer failed: Post "https://mcp-lifecycle-operator-webhook-service.mcp-lifecycle-operator-system.svc:443/convert?timeout=30s": dial tcp 10.96.161.241:443: connect: connection refused`

func TestCheckUpgradeV1ReadRetriesOnlyConversionRefusal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		wantGET int
	}{
		{"cutover refusal", &apierrors.StatusError{ErrStatus: metav1.Status{Code: 500, Reason: metav1.StatusReasonUnknown, Message: conversionRefusal}}, 2},
		{"unsupported kind", &apierrors.StatusError{ErrStatus: metav1.Status{Code: 500, Reason: metav1.StatusReasonUnknown, Message: `conversion webhook for mcp.x-k8s.io/v1beta1, Kind=MCPServer failed: no kind MCPServer is registered for version mcp.x-k8s.io/v1`}}, 1},
		{"other internal error", apierrors.NewInternalError(errors.New("conversion failed")), 1},
		{"untyped refusal", errors.New(conversionRefusal), 1},
		{"wrong status reason", &apierrors.StatusError{ErrStatus: metav1.Status{Code: 500, Reason: metav1.StatusReasonInternalError, Message: conversionRefusal}}, 1},
		{"wrong status code", &apierrors.StatusError{ErrStatus: metav1.Status{Code: 400, Reason: metav1.StatusReasonUnknown, Message: conversionRefusal}}, 1},
		{"unrelated refusal", &apierrors.StatusError{ErrStatus: metav1.Status{Code: 500, Reason: metav1.StatusReasonUnknown, Message: "other service: connect: connection refused"}}, 1},
		{"wrong URL scheme", &apierrors.StatusError{ErrStatus: metav1.Status{Code: 500, Reason: metav1.StatusReasonUnknown, Message: strings.Replace(conversionRefusal, `Post "https://`, `Post "http://`, 1)}}, 1},
		{"wrong URL path", &apierrors.StatusError{ErrStatus: metav1.Status{Code: 500, Reason: metav1.StatusReasonUnknown, Message: strings.Replace(conversionRefusal, `/convert?`, `/other?`, 1)}}, 1},
		{"not POST", &apierrors.StatusError{ErrStatus: metav1.Status{Code: 500, Reason: metav1.StatusReasonUnknown, Message: strings.Replace(conversionRefusal, `Post "https://`, `Get "https://`, 1)}}, 1},
		{"different connection error", &apierrors.StatusError{ErrStatus: metav1.Status{Code: 500, Reason: metav1.StatusReasonUnknown, Message: strings.Replace(conversionRefusal, "connect: connection refused", "connect: network is unreachable", 1)}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &sampleClient{err: tc.err, failAt: 1, v1: unstructured.Unstructured{Object: map[string]any{}}}
			ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
			defer cancel()
			err := CheckUpgradeV1Read(ctx, migrationSampleReader{client}, UpgradeResources{})
			if client.gets != tc.wantGET || (tc.wantGET == 2 && err != nil) || (tc.wantGET == 1 && !errors.Is(err, tc.err)) {
				t.Fatalf("gets=%d, err=%v; want gets=%d and original error unless retried", client.gets, err, tc.wantGET)
			}
		})
	}
}

func TestCheckUpgradeV1ReadRefusalBoundedByContext(t *testing.T) {
	for _, cancelEarly := range []bool{false, true} {
		t.Run(map[bool]string{false: "deadline", true: "cancellation"}[cancelEarly], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
			defer cancel()
			wantContextErr := context.DeadlineExceeded
			if cancelEarly {
				timer := time.AfterFunc(150*time.Millisecond, cancel)
				defer timer.Stop()
				wantContextErr = context.Canceled
			}
			cause := &apierrors.StatusError{ErrStatus: metav1.Status{Code: 500, Reason: metav1.StatusReasonUnknown, Message: conversionRefusal}}
			client := &sampleClient{err: cause}
			start := time.Now()
			err := CheckUpgradeV1Read(ctx, migrationSampleReader{client}, UpgradeResources{})
			if !errors.Is(err, wantContextErr) || !errors.Is(err, cause) || !strings.Contains(err.Error(), conversionRefusal) {
				t.Fatalf("context and last API cause must survive: %v", err)
			}
			if client.gets < 1 || time.Since(start) > time.Second {
				t.Fatalf("unbounded or skipped GET: gets=%d elapsed=%s", client.gets, time.Since(start))
			}
		})
	}
}

// hangingV1Reader fails the first refusals GETs with err, then blocks the next
// hangs GETs until their context ends, like a conversion request stuck on a
// webhook endpoint that is going away.
type hangingV1Reader struct {
	migrationSampleReader
	refusals  int
	err       error
	hangs     int
	calls     int
	deadlines []time.Duration
}

func (r *hangingV1Reader) Get(ctx context.Context, name, namespace string, obj k8s.Object) error {
	r.calls++
	if deadline, ok := ctx.Deadline(); ok {
		r.deadlines = append(r.deadlines, time.Until(deadline))
	}
	if r.calls <= r.refusals {
		return r.err
	}
	if r.calls <= r.refusals+r.hangs {
		<-ctx.Done()
		return ctx.Err()
	}
	return r.migrationSampleReader.Get(ctx, name, namespace, obj)
}

func TestReadUpgradeV1MCPServerRetriesHungAttempt(t *testing.T) {
	const attempt = 50 * time.Millisecond
	reader := &hangingV1Reader{migrationSampleReader: migrationSampleReader{&sampleClient{v1: unstructured.Unstructured{Object: map[string]any{}}}}, hangs: 1}
	if _, err := readUpgradeV1MCPServer(t.Context(), reader, UpgradeResources{}, attempt, 5*time.Second); err != nil {
		t.Fatalf("hung attempt was not retried: %v", err)
	}
	if reader.calls != 2 || len(reader.deadlines) != reader.calls {
		t.Fatalf("calls=%d deadlines=%d, want one hung attempt and one retry, each with a deadline", reader.calls, len(reader.deadlines))
	}
	for _, remaining := range reader.deadlines {
		if remaining > attempt {
			t.Fatalf("attempt deadline %s exceeds per-attempt timeout %s", remaining, attempt)
		}
	}
}

func TestReadUpgradeV1MCPServerHungAttemptsBounded(t *testing.T) {
	refusal := &apierrors.StatusError{ErrStatus: metav1.Status{Code: 500, Reason: metav1.StatusReasonUnknown, Message: conversionRefusal}}
	for _, tc := range []struct {
		name     string
		refusals int
		cancel   bool
		want     error
		attempt  time.Duration
	}{
		{"deadline", 0, false, context.DeadlineExceeded, time.Minute},
		{"cancellation", 0, true, context.Canceled, time.Minute},
		{"refusal then deadline", 1, false, context.DeadlineExceeded, time.Minute},
		{"refusal then cancellation", 1, true, context.Canceled, time.Minute},
		// Attempt deadlines shorter than the caller deadline: later attempt
		// timeouts must not hide the earlier refusal.
		{"refusal then attempt timeouts then deadline", 1, false, context.DeadlineExceeded, 20 * time.Millisecond},
		{"refusal then attempt timeouts then cancellation", 1, true, context.Canceled, 20 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
			defer cancel()
			if tc.cancel {
				timer := time.AfterFunc(250*time.Millisecond, cancel)
				defer timer.Stop()
			}
			reader := &hangingV1Reader{migrationSampleReader: migrationSampleReader{&sampleClient{}}, refusals: tc.refusals, err: refusal, hangs: 1 << 30}
			start := time.Now()
			// A one minute attempt deadline makes the caller context end the
			// read mid-GET; a short one makes GETs time out and retry until
			// the caller context ends the poll.
			_, err := readUpgradeV1MCPServer(ctx, reader, UpgradeResources{}, tc.attempt, time.Minute)
			if !errors.Is(err, tc.want) || time.Since(start) > time.Second {
				t.Fatalf("hung GETs not bounded by the caller context: calls=%d elapsed=%s err=%v", reader.calls, time.Since(start), err)
			}
			if tc.refusals > 0 && (!errors.Is(err, refusal) || !strings.Contains(err.Error(), conversionRefusal)) {
				t.Fatalf("last refusal lost when the caller ended a hung GET: %v", err)
			}
			if tc.attempt < time.Minute && (reader.calls < 2 || !strings.Contains(err.Error(), "attempt deadline")) {
				t.Fatalf("want the refusal followed by repeated attempt timeouts: calls=%d err=%v", reader.calls, err)
			}
		})
	}
}

func TestReadUpgradeV1MCPServerAttemptTimeoutsExhaustWindow(t *testing.T) {
	reader := &hangingV1Reader{migrationSampleReader: migrationSampleReader{&sampleClient{}}, hangs: 1 << 30}
	_, err := readUpgradeV1MCPServer(t.Context(), reader, UpgradeResources{}, 20*time.Millisecond, 300*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "attempt deadline") || reader.calls < 2 {
		t.Fatalf("attempt timeouts not retried until the window ended: calls=%d err=%v", reader.calls, err)
	}
}

func TestReadUpgradeV1MCPServerTerminalErrorAtAttemptDeadline(t *testing.T) {
	cause := apierrors.NewNotFound(schema.GroupResource{Group: "mcp.x-k8s.io", Resource: "mcpservers"}, "server")
	reader := &slowErrorReader{err: cause, delay: 50 * time.Millisecond}
	_, err := readUpgradeV1MCPServer(t.Context(), reader, UpgradeResources{}, 20*time.Millisecond, 5*time.Second)
	if !errors.Is(err, cause) || reader.calls != 1 {
		t.Fatalf("terminal error returned after the attempt deadline was retried: calls=%d err=%v", reader.calls, err)
	}
}

// slowErrorReader returns err after delay, ignoring its context, like an API
// response that arrives just after the attempt deadline.
type slowErrorReader struct {
	err   error
	delay time.Duration
	calls int
}

func (r *slowErrorReader) Get(context.Context, string, string, k8s.Object) error {
	r.calls++
	time.Sleep(r.delay)
	return r.err
}

func TestCheckMutableReplicaStateRequiresFreshGenerationAndReadyDeployment(t *testing.T) {
	replicas := int32(3)
	client := &sampleClient{
		server: mcpv1.MCPServer{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "ns", UID: "server-uid", Generation: 2}, Spec: mcpv1.MCPServerSpec{Runtime: mcpv1.RuntimeConfig{Replicas: &replicas}}, Status: mcpv1.MCPServerStatus{ObservedGeneration: 2, Conditions: []metav1.Condition{
			{Type: mcpcontroller.ConditionTypeAvailable, Status: metav1.ConditionTrue, ObservedGeneration: 2},
			{Type: mcpcontroller.ConditionTypeAccepted, Status: metav1.ConditionTrue, ObservedGeneration: 2},
		}}},
		dep:    appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{UID: "dep-uid", Generation: 2}, Spec: appsv1.DeploymentSpec{Replicas: &replicas}, Status: appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 3, ReadyReplicas: 3, AvailableReplicas: 3}},
		svc:    corev1.Service{ObjectMeta: metav1.ObjectMeta{UID: "svc-uid"}},
		netpol: networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{UID: "netpol-uid"}},
	}
	ids := UpgradeResources{Namespace: "ns", Name: "server", MCPServerUID: "server-uid", DeploymentUID: "dep-uid", ServiceUID: "svc-uid", NetworkPolicyUID: "netpol-uid"}
	if err := CheckMutableReplicaState(context.Background(), client, ids, 1, 3, PostUpgrade); err != nil {
		t.Fatal(err)
	}
	client.server.Status.ObservedGeneration = 1
	if err := CheckMutableReplicaState(context.Background(), client, ids, 1, 3, PostUpgrade); err == nil {
		t.Fatal("stale MCPServer generation was accepted")
	}
	client.server.Status.ObservedGeneration = 2
	client.dep.Status.ReadyReplicas = 2
	if err := CheckMutableReplicaState(context.Background(), client, ids, 1, 3, PostUpgrade); err == nil {
		t.Fatal("Deployment below desired ready replicas was accepted")
	}
}

func TestMCPServerReadyAtGeneration(t *testing.T) {
	server := &mcpv1.MCPServer{Generation: 3, Status: mcpv1.MCPServerStatus{
		ObservedGeneration: 3,
		Conditions: []metav1.Condition{
			{Type: mcpcontroller.ConditionTypeAvailable, Status: metav1.ConditionTrue, ObservedGeneration: 3},
			{Type: mcpcontroller.ConditionTypeAccepted, Status: metav1.ConditionTrue, ObservedGeneration: 3},
			{Type: "Verified", Status: metav1.ConditionTrue, ObservedGeneration: 3},
		},
	}}
	if !MCPServerReadyAtGeneration(server) {
		t.Fatal("current True conditions were rejected")
	}
	server.Status.ObservedGeneration = 2
	if MCPServerReadyAtGeneration(server) {
		t.Fatal("stale observed generation was accepted")
	}
	server.Status.ObservedGeneration = 3
	server.Status.Conditions[0].ObservedGeneration = 2
	if MCPServerReadyAtGeneration(server) {
		t.Fatal("stale condition generation was accepted")
	}
}

func TestValidateMCPInitializeResponse(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body string
		wantErr                 bool
	}{
		{"json", "application/json", `{"jsonrpc":"2.0","id":1,"result":{"serverInfo":{"name":"server","version":"1"}}}`, false},
		{"sse", "text/event-stream", `event: message
data: {"jsonrpc":"2.0","id":1,"result":{"serverInfo":{"name":"server","version":"1"}}}

`, false},
		{"empty version", "application/json", `{"jsonrpc":"2.0","id":1,"result":{"serverInfo":{"name":"server","version":""}}}`, false},
		{"missing version", "application/json", `{"jsonrpc":"2.0","id":1,"result":{"serverInfo":{"name":"server"}}}`, true},
		{"wrong id", "application/json", `{"jsonrpc":"2.0","id":2,"result":{"serverInfo":{"name":"server","version":"1"}}}`, true},
		{"error result", "application/json", `{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"failed"}}`, true},
		{"malformed", "application/json", `{"result":{"serverInfo":`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateMCPInitializeResponse(tc.contentType, []byte(tc.body)); (err != nil) != tc.wantErr {
				t.Fatalf("ValidateMCPInitializeResponse() error = %v", err)
			}
		})
	}
}

func TestCheckUpgradeSampleRejectsLostConditionAndChangedUID(t *testing.T) {
	client := &sampleClient{
		server: mcpv1.MCPServer{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "ns", UID: "replacement"}, Status: mcpv1.MCPServerStatus{Conditions: []metav1.Condition{{Type: mcpcontroller.ConditionTypeAccepted, Status: metav1.ConditionTrue}}}},
		dep:    appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{UID: "dep-uid"}},
		svc:    corev1.Service{ObjectMeta: metav1.ObjectMeta{UID: "svc-uid"}},
		netpol: networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{UID: "replacement"}},
	}
	ids := UpgradeResources{Namespace: "ns", Name: "server", MCPServerUID: "server-uid", DeploymentUID: "dep-uid", ServiceUID: "svc-uid", NetworkPolicyUID: "netpol-uid"}
	probed := false
	err := CheckUpgradeSample(context.Background(), client, ids, func(context.Context) error { probed = true; return nil })
	if err == nil || !strings.Contains(err.Error(), "UID changed") || !strings.Contains(err.Error(), "Available") || !strings.Contains(err.Error(), "NetworkPolicy") || !probed {
		t.Fatalf("expected collected status/identity failures and endpoint probe, got %v (probed=%v)", err, probed)
	}
}
