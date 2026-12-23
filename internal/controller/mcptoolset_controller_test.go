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
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

const (
	toolsetTestNamespace        = "default"
	toolsetDispatcherNS         = "mcplo-codemode-test"
	toolsetOpenShellSecret      = "openshell-gateway"
	toolsetDispImage            = "quay.io/matzew/execute-code:test"
	toolsetReviewServiceAccount = "dispatcher-reviews"
	toolsetDispatcherTLSSecret  = "dispatcher-tls"
	toolsetRunnerImage          = "quay.io/matzew/codemode-runner:test"
	toolsetSecretAddressKey     = "address"
)

// newToolsetReconciler builds a reconciler wired against the envtest client.
func newToolsetReconciler() *MCPToolsetReconciler {
	return &MCPToolsetReconciler{
		Client:                   k8sClient,
		APIReader:                k8sClient,
		Scheme:                   k8sClient.Scheme(),
		DispatcherImage:          toolsetDispImage,
		RunnerImage:              toolsetRunnerImage,
		DispatcherNamespace:      toolsetDispatcherNS,
		DispatcherServiceAccount: toolsetReviewServiceAccount,
		DispatcherTLSSecret:      toolsetDispatcherTLSSecret,
		OpenShellConfigSecret:    toolsetOpenShellSecret,
	}
}

type credentialLookupErrorReader struct {
	client.Reader
}

func (r credentialLookupErrorReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*mcpv1.MCPServer); ok {
		return apierrors.NewTimeoutError("temporary credential lookup failure", 1)
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

// bindingListErrorReader fails every binding List with err, or with a
// temporary error when err is nil.
type bindingListErrorReader struct {
	client.Reader
	err error
}

func (r bindingListErrorReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*mcpv1alpha1.MCPBackendCredentialBindingList); ok {
		if r.err != nil {
			return r.err
		}
		return apierrors.NewTimeoutError("temporary binding list failure", 1)
	}
	return r.Reader.List(ctx, list, opts...)
}

// serverGetErrorReader also fails every live MCPServer read.
type serverGetErrorReader struct {
	bindingListErrorReader
}

func (r serverGetErrorReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*mcpv1.MCPServer); ok {
		return apierrors.NewTimeoutError("temporary server read failure", 1)
	}
	return r.bindingListErrorReader.Get(ctx, key, obj, opts...)
}

// toolsetGetErrorReader also fails every live MCPToolset read.
type toolsetGetErrorReader struct {
	bindingListErrorReader
}

func (r toolsetGetErrorReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*mcpv1alpha1.MCPToolset); ok {
		return apierrors.NewTimeoutError("temporary toolset read failure", 1)
	}
	return r.bindingListErrorReader.Get(ctx, key, obj, opts...)
}

// staleClient serves earlier copies of some objects, like an informer cache
// that has not caught up with their replacement.
type staleClient struct {
	client.Client
	stale map[client.ObjectKey]client.Object
}

func (c staleClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if stale, ok := c.stale[key]; ok && reflect.TypeOf(stale) == reflect.TypeOf(obj) {
		reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(stale.DeepCopyObject()).Elem())
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// bindingStatusErrorClient fails every binding status write.
type bindingStatusErrorClient struct {
	client.Client
}

func (c bindingStatusErrorClient) Status() client.SubResourceWriter {
	return bindingStatusErrorWriter{SubResourceWriter: c.Client.Status()}
}

type bindingStatusErrorWriter struct {
	client.SubResourceWriter
}

func (w bindingStatusErrorWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if _, ok := obj.(*mcpv1alpha1.MCPBackendCredentialBinding); ok {
		return apierrors.NewTimeoutError("temporary binding status failure", 1)
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

// setGatewayAnnotation sets an annotation on the OpenShell gateway Secret, or
// removes it when value is empty, and restores the previous state at cleanup.
func setGatewayAnnotation(ctx context.Context, key, value string) {
	secret := ensureOpenShellConfig(ctx)
	previous, had := secret.Annotations[key]
	update := func(value string, present bool) {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
		if present {
			if secret.Annotations == nil {
				secret.Annotations = map[string]string{}
			}
			secret.Annotations[key] = value
		} else {
			delete(secret.Annotations, key)
		}
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
	}
	update(value, value != "")
	DeferCleanup(func() { update(previous, had) })
}

// markDispatcherAvailable reports a fully rolled out dispatcher, because
// envtest runs no Deployment controller.
func markDispatcherAvailable(ctx context.Context, key client.ObjectKey) *appsv1.Deployment {
	var deploy appsv1.Deployment
	Expect(k8sClient.Get(ctx, key, &deploy)).To(Succeed())
	deploy.Status.ObservedGeneration = deploy.Generation
	deploy.Status.Replicas = 1
	deploy.Status.UpdatedReplicas = 1
	deploy.Status.ReadyReplicas = 1
	deploy.Status.AvailableReplicas = 1
	deploy.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}}
	Expect(k8sClient.Status().Update(ctx, &deploy)).To(Succeed())
	return &deploy
}

// dispatcherService returns the current Service of a dispatcher.
func dispatcherService(ctx context.Context, key client.ObjectKey) *corev1.Service {
	var svc corev1.Service
	Expect(k8sClient.Get(ctx, key, &svc)).To(Succeed())
	return &svc
}

// expectDispatcherRetained checks that the dispatcher was neither replaced nor
// stopped.
func expectDispatcherRetained(ctx context.Context, key client.ObjectKey, deploy *appsv1.Deployment, svc *corev1.Service) {
	var retainedSvc corev1.Service
	Expect(k8sClient.Get(ctx, key, &retainedSvc)).To(Succeed())
	Expect(retainedSvc.UID).To(Equal(svc.UID))
	Expect(retainedSvc.DeletionTimestamp).To(BeNil())
	var retained appsv1.Deployment
	Expect(k8sClient.Get(ctx, key, &retained)).To(Succeed())
	Expect(retained.UID).To(Equal(deploy.UID))
	Expect(retained.Generation).To(Equal(deploy.Generation))
	Expect(retained.DeletionTimestamp).To(BeNil())
}

// dispatcherKey is the key of a toolset's dispatcher resources in the
// dispatcher namespace.
func dispatcherKey(toolset string) types.NamespacedName {
	return types.NamespacedName{Name: dispatcherName(toolsetTestNamespace, toolset), Namespace: toolsetDispatcherNS}
}

// ensureOpenShellConfig creates the dispatcher namespace and the OpenShell
// gateway Secret when they do not exist yet, and returns the Secret.
func ensureOpenShellConfig(ctx context.Context) *corev1.Secret {
	ns := &corev1.Namespace{Name: toolsetDispatcherNS}
	if err := k8sClient.Create(ctx, ns); err != nil {
		Expect(apierrors.IsAlreadyExists(err)).To(BeTrue())
	}
	secret := &corev1.Secret{
		Name: toolsetOpenShellSecret, Namespace: toolsetDispatcherNS,
		Data: map[string][]byte{toolsetSecretAddressKey: []byte("openshell.openshell.svc:8080")},
	}
	if err := k8sClient.Create(ctx, secret); err != nil {
		Expect(apierrors.IsAlreadyExists(err)).To(BeTrue())
	}
	// The operator-provided review identity and serving certificate.
	for _, obj := range []client.Object{
		&corev1.ServiceAccount{Name: toolsetReviewServiceAccount, Namespace: toolsetDispatcherNS},
		&corev1.Secret{
			Name: toolsetDispatcherTLSSecret, Namespace: toolsetDispatcherNS, Type: corev1.SecretTypeTLS,
			Data: map[string][]byte{corev1.TLSCertKey: []byte("cert"), corev1.TLSPrivateKeyKey: []byte("key")},
		},
	} {
		if err := k8sClient.Create(ctx, obj); err != nil {
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue())
		}
	}
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), secret)).To(Succeed())
	return secret
}

// createReadyServer creates an MCPServer and publishes a verified endpoint so the
// resolver treats it as reachable.
func createReadyServer(ctx context.Context, name, url string) {
	server := newTestMCPServer(name)
	Expect(k8sClient.Create(ctx, server)).To(Succeed())

	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: toolsetTestNamespace}, server)).To(Succeed())
	markToolsetBackendVerified(ctx, server, url)
}

func markToolsetBackendVerified(ctx context.Context, server *mcpv1.MCPServer, url string) {
	server.Status.VerifiedEndpointURL = url
	meta.SetStatusCondition(&server.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeVerified,
		Status:             metav1.ConditionTrue,
		Reason:             ReasonVerified,
		Message:            "ready for test",
		ObservedGeneration: server.Generation,
	})
	Expect(k8sClient.Status().Update(ctx, server)).To(Succeed())
}

// deleteToolsetResources removes a toolset and every dispatcher resource it
// created. It drops the finalizer first, because envtest runs no controller
// that would remove it.
func deleteToolsetResources(ctx context.Context, toolset string, servers ...string) {
	key := types.NamespacedName{Name: toolset, Namespace: toolsetTestNamespace}
	existing := &mcpv1alpha1.MCPToolset{}
	if err := k8sClient.Get(ctx, key, existing); err == nil {
		existing.Finalizers = nil
		_ = k8sClient.Update(ctx, existing)
		_ = k8sClient.Delete(ctx, existing)
	}
	disp := dispatcherKey(toolset)
	objMeta := metav1.ObjectMeta{Name: disp.Name, Namespace: disp.Namespace}
	_ = k8sClient.Delete(ctx, &appsv1.Deployment{ObjectMeta: objMeta})
	_ = k8sClient.Delete(ctx, &corev1.Service{ObjectMeta: objMeta})
	_ = k8sClient.Delete(ctx, &corev1.ServiceAccount{ObjectMeta: objMeta})
	_ = k8sClient.Delete(ctx, &batchv1.Job{ObjectMeta: objMeta})
	_ = k8sClient.Delete(ctx, &networkingv1.NetworkPolicy{ObjectMeta: objMeta})
	for _, s := range servers {
		_ = k8sClient.Delete(ctx, &mcpv1.MCPServer{Name: s, Namespace: toolsetTestNamespace})
	}
}

// envtest has no garbage collector. Simulate completion of foreground cleanup.
func finishTestForegroundDeletion(ctx context.Context, key client.ObjectKey, obj client.Object) {
	Expect(k8sClient.Get(ctx, key, obj)).To(Succeed())
	Expect(obj.GetDeletionTimestamp().IsZero()).To(BeFalse())
	obj.SetFinalizers(nil)
	Expect(k8sClient.Update(ctx, obj)).To(Succeed())
	Expect(k8sClient.Get(ctx, key, obj)).To(MatchError(apierrors.IsNotFound, "foreground deletion finished"))
}

// expireCleanupBackoff moves the last recorded cleanup failure into the past.
func expireCleanupBackoff(ctx context.Context, key client.ObjectKey) {
	var account corev1.ServiceAccount
	Expect(k8sClient.Get(ctx, key, &account)).To(Succeed())
	account.Annotations[cleanupLastFailureAnnotation] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	Expect(k8sClient.Update(ctx, &account)).To(Succeed())
}

func TestCleanupBackoff(t *testing.T) {
	tests := map[int]time.Duration{
		1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute, 4: 8 * time.Minute, 5: 15 * time.Minute, 60: 15 * time.Minute,
	}
	for attempts, want := range tests {
		if got := cleanupBackoff(attempts); got != want {
			t.Errorf("cleanupBackoff(%d) = %s, want %s", attempts, got, want)
		}
	}
}

func TestDispatcherName(t *testing.T) {
	long := strings.Repeat("a", 63)
	tests := []struct{ namespace, toolset string }{
		{"default", "ops"},
		{"1-starts-with-digit", "ops"},
		{long, long},
		{strings.Repeat("b", 48), "x"},
	}
	seen := map[string]bool{}
	for _, tc := range tests {
		name := dispatcherName(tc.namespace, tc.toolset)
		if errs := validation.IsDNS1035Label(name); len(errs) > 0 {
			t.Errorf("dispatcherName(%q, %q) = %q is not a valid Service name: %v", tc.namespace, tc.toolset, name, errs)
		}
		if seen[name] {
			t.Errorf("dispatcherName(%q, %q) = %q collides", tc.namespace, tc.toolset, name)
		}
		seen[name] = true
	}
	// The hash keeps names apart that the readable part cannot distinguish.
	if dispatcherName("a-b", "c") == dispatcherName("a", "b-c") {
		t.Error("dispatcherName does not separate a-b/c from a/b-c")
	}
	if got := dispatcherName("default", "ops"); !strings.HasPrefix(got, "cm-default-ops-") {
		t.Errorf("dispatcherName(default, ops) = %q, want a readable cm-default-ops- prefix", got)
	}
}

type dispatcherCacheMissClient struct {
	client.Client
	missing         client.ObjectKey
	onServiceDelete func(context.Context)
}

func (c dispatcherCacheMissClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key == c.missing {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "dispatchers"}, key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c dispatcherCacheMissClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*corev1.Service); ok && c.onServiceDelete != nil {
		c.onServiceDelete(ctx)
	}
	return c.Client.Delete(ctx, obj, opts...)
}

// failJobDeleteClient fails the given number of Job deletions.
type failJobDeleteClient struct {
	client.Client
	failures int
}

func (c *failJobDeleteClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*batchv1.Job); ok && c.failures > 0 {
		c.failures--
		return apierrors.NewServiceUnavailable("injected Job delete failure")
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func TestDispatcherHasCurrentAccessConfig(t *testing.T) {
	r := newToolsetReconcilerForUnitTest()
	current := func() *corev1.PodSpec {
		deploy := &appsv1.Deployment{}
		r.mutateDispatcherDeployment(deploy, &mcpv1alpha1.MCPToolset{Name: "ops", Namespace: "tenant"}, "[]", time.Minute)
		return &deploy.Spec.Template.Spec
	}
	if !r.dispatcherHasCurrentAccessConfig(current()) {
		t.Fatal("the desired dispatcher pod lacks the current access configuration")
	}
	for name, drift := range map[string]func(*corev1.PodSpec){
		"service account":   func(pod *corev1.PodSpec) { pod.ServiceAccountName = "default" },
		"token automount":   func(pod *corev1.PodSpec) { pod.AutomountServiceAccountToken = new(false) },
		"TLS volume":        func(pod *corev1.PodSpec) { pod.Volumes[0].Secret.SecretName = "other" },
		"TLS mount":         func(pod *corev1.PodSpec) { pod.Containers[0].VolumeMounts = nil },
		"TLS mount path":    func(pod *corev1.PodSpec) { pod.Containers[0].VolumeMounts[0].MountPath = "/tmp" },
		"TLS mount subpath": func(pod *corev1.PodSpec) { pod.Containers[0].VolumeMounts[0].SubPath = "tls.crt" },
		"TLS directory env": func(pod *corev1.PodSpec) {
			pod.Containers[0].Env = slices.DeleteFunc(pod.Containers[0].Env, func(env corev1.EnvVar) bool {
				return env.Name == codemode.EnvDispatcherTLSDir
			})
		},
		"HTTP probe":        func(pod *corev1.PodSpec) { pod.Containers[0].ReadinessProbe.HTTPGet.Scheme = corev1.URISchemeHTTP },
		"missing probe":     func(pod *corev1.PodSpec) { pod.Containers[0].ReadinessProbe = nil },
		"renamed container": func(pod *corev1.PodSpec) { pod.Containers[0].Name = "other" },
	} {
		pod := current()
		drift(pod)
		if r.dispatcherHasCurrentAccessConfig(pod) {
			t.Errorf("%s drift was not detected", name)
		}
	}
}

func TestPersistentPolicyError(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("policy: %w", errDispatcherResourceCollision), true},
		{apierrors.NewForbidden(schema.GroupResource{Resource: "networkpolicies"}, "", errors.New("denied")), true},
		{apierrors.NewInvalid(schema.GroupKind{Kind: "NetworkPolicy"}, "", nil), true},
		{apierrors.NewTimeoutError("timeout", 1), false},
		{apierrors.NewConflict(schema.GroupResource{Resource: "networkpolicies"}, "", errors.New("conflict")), false},
	} {
		if got := persistentPolicyError(tc.err); got != tc.want {
			t.Errorf("persistentPolicyError(%v) = %t, want %t", tc.err, got, tc.want)
		}
	}
}

// livePolicyReader returns policy, or err, for every live NetworkPolicy read.
type livePolicyReader struct {
	client.Reader
	policy *networkingv1.NetworkPolicy
	err    error
}

func (r livePolicyReader) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	if r.err != nil {
		return r.err
	}
	r.policy.DeepCopyInto(obj.(*networkingv1.NetworkPolicy))
	return nil
}

func TestConfirmPolicyCollision(t *testing.T) {
	toolset := &mcpv1alpha1.MCPToolset{Name: "ops", Namespace: "team"}
	owned := &networkingv1.NetworkPolicy{Spec: networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: dispatcherSelector(toolset.Namespace, toolset.Name)},
	}}
	applyDispatcherMetadata(toolset, owned)
	stripped := owned.DeepCopy()
	stripped.Labels, stripped.Annotations = nil, nil
	foreign := owned.DeepCopy()
	foreign.Annotations[labelToolset] = "other"
	collision := fmt.Errorf("policy: %w", errDispatcherResourceCollision)
	key := client.ObjectKey{Namespace: toolsetDispatcherNS, Name: "dispatcher"}
	for _, tc := range []struct {
		name       string
		reader     livePolicyReader
		persistent bool
	}{
		{"owned live", livePolicyReader{policy: owned}, false},
		{"recoverable live", livePolicyReader{policy: stripped}, false},
		{"foreign live", livePolicyReader{policy: foreign}, true},
		{"live read fails", livePolicyReader{err: apierrors.NewTimeoutError("timeout", 1)}, true},
		{"live policy gone", livePolicyReader{err: apierrors.NewNotFound(schema.GroupResource{Resource: "networkpolicies"}, key.Name)}, true},
	} {
		r := &MCPToolsetReconciler{APIReader: tc.reader}
		err := r.confirmPolicyCollision(t.Context(), toolset, key, collision)
		if err == nil || persistentPolicyError(err) != tc.persistent {
			t.Errorf("%s: confirmPolicyCollision = %v, want persistent %t", tc.name, err, tc.persistent)
		}
	}
}

func newToolsetReconcilerForUnitTest() *MCPToolsetReconciler {
	return &MCPToolsetReconciler{
		DispatcherImage:          toolsetDispImage,
		RunnerImage:              toolsetRunnerImage,
		DispatcherNamespace:      toolsetDispatcherNS,
		DispatcherServiceAccount: toolsetReviewServiceAccount,
		DispatcherTLSSecret:      toolsetDispatcherTLSSecret,
	}
}

func TestUnresolvedMessageStaysWithinConditionLimit(t *testing.T) {
	unresolved := make([]UnresolvedServer, 64)
	for i := range unresolved {
		unresolved[i] = UnresolvedServer{
			Server:  fmt.Sprintf("server-%02d-%s", i, strings.Repeat("a", 243)),
			Reason:  ResolveReasonCABundleUnavailable,
			Message: fmt.Sprintf("CA bundle Secret namespace/%s is missing", strings.Repeat("s", 253)),
		}
	}
	short := unresolvedMessage(unresolved[:1])
	if !strings.Contains(short, unresolved[0].Message) || strings.Contains(short, "more unresolved") {
		t.Fatalf("short message dropped a complete diagnostic: %s", short)
	}
	message := unresolvedMessage(unresolved)
	if len(message) > 32768 || !strings.HasPrefix(message, short) || !strings.HasSuffix(message, "more unresolved server(s)") {
		t.Fatalf("long message did not keep complete diagnostics and an omitted count, length %d", len(message))
	}
}

func TestToolsetLabelValue(t *testing.T) {
	long := strings.Repeat("n", 70)
	got := toolsetLabelValue(long)
	if errs := validation.IsValidLabelValue(got); len(errs) > 0 {
		t.Fatalf("toolsetLabelValue(70 chars) = %q is not a valid label value: %v", got, errs)
	}
	if got == toolsetLabelValue(long+"x") {
		t.Fatal("toolsetLabelValue maps distinct long values to the same label value")
	}
	if toolsetLabelValue("ops") != "ops" {
		t.Fatal("toolsetLabelValue changed a short value")
	}
}

func TestToolsetForDispatcherObject(t *testing.T) {
	r := &MCPToolsetReconciler{DispatcherNamespace: "mcplo-system"}
	toolset := &mcpv1alpha1.MCPToolset{Name: "ops", Namespace: "team-a"}
	owned := &corev1.Service{Name: "x", Namespace: "mcplo-system"}
	if err := setDispatcherMetadata(toolset, owned); err != nil {
		t.Fatalf("setDispatcherMetadata: %v", err)
	}
	want := []reconcile.Request{{Namespace: "team-a", Name: "ops"}}
	if got := r.toolsetForDispatcherObject(context.Background(), owned); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("toolsetForDispatcherObject() = %v, want %v", got, want)
	}
	elsewhere := owned.DeepCopy()
	elsewhere.Namespace = "team-a"
	if got := r.toolsetForDispatcherObject(context.Background(), elsewhere); got != nil {
		t.Fatalf("toolsetForDispatcherObject() mapped an object outside the dispatcher namespace: %v", got)
	}
	unlabelled := &corev1.Service{Name: "x", Namespace: "mcplo-system"}
	if got := r.toolsetForDispatcherObject(context.Background(), unlabelled); got != nil {
		t.Fatalf("toolsetForDispatcherObject() mapped an unmanaged object: %v", got)
	}
}

func markToolsetBackendUnavailable(ctx context.Context, backend *mcpv1.MCPServer) {
	backend.Status.VerifiedEndpointURL = ""
	meta.SetStatusCondition(&backend.Status.Conditions, metav1.Condition{
		Type: ConditionTypeVerified, Status: metav1.ConditionFalse, Reason: "TestOutage",
		ObservedGeneration: backend.Generation,
	})
	Expect(k8sClient.Status().Update(ctx, backend)).To(Succeed())
}

var _ = Describe("MCPToolset Controller", func() {
	ctx := context.Background()

	BeforeEach(func() {
		ensureOpenShellConfig(ctx)
	})

	DescribeTable("rejects names that are not DNS labels starting with a letter",
		func(name string) {
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{"backend"}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(MatchError(ContainSubstring("must be a DNS label that starts with a letter")))
		},
		Entry("contains a dot", "team.ops"),
		Entry("starts with a digit", "1ops"),
	)

	Context("When reconciling a valid toolset", func() {
		const (
			toolsetName = "ops-toolset"
			serverName  = "kubernetes"
		)
		toolsetKey := types.NamespacedName{Name: toolsetName, Namespace: toolsetTestNamespace}
		dispKey := dispatcherKey(toolsetName)

		AfterEach(func() {
			deleteToolsetResources(ctx, toolsetName, serverName)
		})

		It("stays not ready without an OpenShell gateway configuration", func() {
			const name = "no-openshell-config"
			const backend = "no-openshell-config-backend"
			createReadyServer(ctx, backend, "http://no-openshell-config-backend.default.svc:8080/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			key := client.ObjectKeyFromObject(toolset)

			for _, r := range []*MCPToolsetReconciler{
				func() *MCPToolsetReconciler {
					r := newToolsetReconciler()
					r.OpenShellConfigSecret, r.DispatcherImage, r.RunnerImage = "", "", ""
					return r
				}(),
				func() *MCPToolsetReconciler {
					r := newToolsetReconciler()
					r.OpenShellConfigSecret = "absent"
					return r
				}(),
			} {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Get(ctx, key, toolset)).To(Succeed())
				ready := meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(ReasonOpenShellConfigMissing))
				Expect(meta.IsStatusConditionTrue(toolset.Status.Conditions, ConditionTypeServersResolved)).To(BeTrue())
				Expect(toolset.Status.ExecuteEndpoint).To(BeEmpty())
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, dispatcherKey(name), &appsv1.Deployment{}))).To(BeTrue())
			}
		})

		It("mounts the OpenShell gateway Secret, rolls on rotation, and stops when it is deleted", func() {
			const name = "openshell-config-toolset"
			const backend = "openshell-config-backend"
			createReadyServer(ctx, backend, "http://openshell-config-backend.default.svc:8080/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			key := client.ObjectKeyFromObject(toolset)
			request := reconcile.Request{NamespacedName: key}
			r := newToolsetReconciler()
			recorder := events.NewFakeRecorder(testRecorderBuffer)
			r.Recorder = recorder

			secret := ensureOpenShellConfig(ctx)
			Expect(r.toolsetsForSecret(ctx, secret)).To(ContainElement(request))
			other := secret.DeepCopy()
			other.Name = "unrelated"
			Expect(r.toolsetsForSecret(ctx, other)).To(BeEmpty())

			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			deploy := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, dispatcherKey(name), deploy)).To(Succeed())
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal DispatcherDeployed")))
			initialDeploymentUID := deploy.UID
			svc := &corev1.Service{}
			Expect(k8sClient.Get(ctx, dispatcherKey(name), svc)).To(Succeed())
			initialServiceUID := svc.UID
			template := deploy.Spec.Template
			Expect(template.Spec.Containers[0].Resources.Requests).To(Equal(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10m"),
				corev1.ResourceMemory: resource.MustParse("64Mi"),
			}))
			Expect(template.Spec.Containers[0].Resources.Limits).To(Equal(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			}))
			Expect(template.Spec.Volumes).To(ContainElement(corev1.Volume{
				Name: openShellConfigVolume,
				Secret: &corev1.SecretVolumeSource{
					SecretName: toolsetOpenShellSecret, DefaultMode: new(int32(0644)),
				},
			}))
			Expect(template.Spec.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{
				Name: openShellConfigVolume, MountPath: openShellConfigDir, ReadOnly: true,
			}))
			Expect(template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
				Name: codemode.EnvOpenShellConfigDir, Value: openShellConfigDir,
			}))
			initialGatewayVersion := template.Annotations[openShellConfigVersionAnnotation]
			Expect(initialGatewayVersion).To(HavePrefix("sha256:"))

			By("rolling the dispatcher when the Secret rotates")
			secret.Data[toolsetSecretAddressKey] = []byte("openshell-rotated.openshell.svc:8080")
			Expect(k8sClient.Update(ctx, secret)).To(Succeed())
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, dispatcherKey(name), deploy)).To(Succeed())
			gatewayVersion := deploy.Spec.Template.Annotations[openShellConfigVersionAnnotation]
			Expect(gatewayVersion).To(HavePrefix("sha256:"))
			Expect(gatewayVersion).NotTo(Equal(initialGatewayVersion))
			Expect(deploy.Spec.Template.Spec.Volumes).To(HaveLen(2))
			Expect(deploy.UID).To(Equal(initialDeploymentUID))
			Expect(k8sClient.Get(ctx, dispatcherKey(name), svc)).To(Succeed())
			Expect(svc.UID).To(Equal(initialServiceUID))
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal GatewaySecretChanged")))
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).NotTo(Receive())

			By("stopping the dispatcher when the Secret is deleted")
			Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, toolset)).To(Succeed())
			ready := meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Reason).To(Equal(ReasonOpenShellConfigMissing))
			Expect(ready.Message).To(ContainSubstring(toolsetOpenShellSecret))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, dispatcherKey(name), &corev1.Service{}))).To(BeTrue())
			// envtest has no garbage collector to finish foreground deletion.
			Expect(k8sClient.Get(ctx, dispatcherKey(name), deploy)).To(Succeed())
			Expect(deploy.DeletionTimestamp.IsZero()).To(BeFalse())
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal DispatcherStopping")))
		})

		It("replaces a dispatcher when its backend CA rotates and stops it when the CA disappears", func() {
			const name = "ca-toolset"
			const backend = "ca-backend"
			const secretName = "backend-ca"
			const endpoint = "https://ca-backend.default.svc:8443/mcp"
			server := newTestMCPServer(backend)
			server.Spec.Transport = &mcpv1.TransportConfig{TLS: &mcpv1.TLSClientConfig{
				Enabled: true, CABundleSecret: &mcpv1.SecretReference{Name: secretName},
			}}
			Expect(k8sClient.Create(ctx, server)).To(Succeed())
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			markToolsetBackendVerified(ctx, server, endpoint)

			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			key := client.ObjectKeyFromObject(toolset)
			deployKey := dispatcherKey(name)
			r := newToolsetReconciler()
			reconcileToolset := func() {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
			}
			expectUnresolved := func() {
				Expect(k8sClient.Get(ctx, key, toolset)).To(Succeed())
				Expect(meta.IsStatusConditionFalse(toolset.Status.Conditions, ConditionTypeReady)).To(BeTrue())
				resolved := meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeServersResolved)
				Expect(resolved).NotTo(BeNil())
				Expect(resolved.Message).To(ContainSubstring(ResolveReasonCABundleUnavailable))
				Expect(resolved.Message).To(ContainSubstring(secretName))
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, deployKey, &corev1.Service{}))).To(BeTrue())
			}
			reconcileToolset()
			expectUnresolved()

			bundle := generateSelfSignedCAPEMOnly()
			secret := &corev1.Secret{
				Name: secretName, Namespace: toolsetTestNamespace,
				Data: map[string][]byte{caBundleKey: bundle, "tls.key": []byte("unused-key")},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, secret))).To(Succeed()) })
			expectConfigured := func(pem []byte) *appsv1.Deployment {
				deploy := &appsv1.Deployment{}
				Expect(k8sClient.Get(ctx, deployKey, deploy)).To(Succeed())
				want, err := codemode.MarshalEndpoints([]codemode.Endpoint{{Server: backend, URL: endpoint, CABundle: string(pem)}})
				Expect(err).NotTo(HaveOccurred())
				Expect(deploy.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{Name: envDispEndpoints, Value: want}))
				return deploy
			}
			reconcileToolset()
			deploy := expectConfigured(bundle)

			rotated := generateSelfSignedCAPEMOnly()
			Expect(rotated).NotTo(Equal(bundle))
			secret.Data[caBundleKey] = rotated
			Expect(k8sClient.Update(ctx, secret)).To(Succeed())
			reconcileToolset()
			Expect(k8sClient.Get(ctx, deployKey, deploy)).To(Succeed())
			Expect(deploy.DeletionTimestamp.IsZero()).To(BeFalse())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, deployKey, &corev1.Service{}))).To(BeTrue())
			// envtest has no garbage collector to finish foreground deletion.
			deploy.Finalizers = nil
			Expect(k8sClient.Update(ctx, deploy)).To(Succeed())
			reconcileToolset()
			expectConfigured(rotated)

			Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
			reconcileToolset()
			expectUnresolved()
		})

		It("keeps the finalizer until a sandbox cleanup Job succeeds", func() {
			const name, backend = "finalizer-toolset", "finalizer-backend"
			createReadyServer(ctx, backend, "http://finalizer-backend.default.svc:8080/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			key := client.ObjectKeyFromObject(toolset)
			r := newToolsetReconciler()
			recorder := events.NewFakeRecorder(testRecorderBuffer)
			r.Recorder = recorder
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, toolset)).To(Succeed())
			Expect(toolset.Finalizers).To(ContainElement(mcpToolsetFinalizer))
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal DispatcherDeployed")))
			disp := dispatcherKey(name)
			Expect(k8sClient.Delete(ctx, toolset)).To(Succeed())

			By("stopping the Deployment first and bypassing an informer cache miss")
			r.Client = dispatcherCacheMissClient{Client: r.Client, missing: disp, onServiceDelete: func(ctx context.Context) {
				var latest mcpv1alpha1.MCPToolset
				Expect(k8sClient.Get(ctx, key, &latest)).To(Succeed())
				latest.Annotations = map[string]string{"review.example/test": "updated"}
				Expect(k8sClient.Update(ctx, &latest)).To(Succeed())
			}}
			reconcileDeleting := func() {
				res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
				Expect(res.RequeueAfter).To(Equal(dispatcherRequeueAfter))
				Expect(k8sClient.Get(ctx, key, toolset)).To(Succeed())
				Expect(toolset.Finalizers).To(ContainElement(mcpToolsetFinalizer))
			}
			reconcileDeleting()
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal DispatcherStopping")))
			Expect(k8sClient.Get(ctx, disp, &corev1.Service{})).To(MatchError(apierrors.IsNotFound, "service removed"))
			Expect(k8sClient.Get(ctx, disp, &batchv1.Job{})).To(MatchError(apierrors.IsNotFound, "wait for old pods"))
			finishTestForegroundDeletion(ctx, disp, &appsv1.Deployment{})

			By("using the stored gateway configuration even if the manager flags were removed")
			r.DispatcherImage, r.OpenShellConfigSecret = "", ""
			reconcileDeleting()
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal CleanupJobCreated")))
			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, disp, job)).To(Succeed())
			Expect(job.Spec.Template.Labels[labelComponent]).To(Equal(cleanupComponent))
			pod := job.Spec.Template.Spec
			Expect(pod.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
			Expect(pod.ServiceAccountName).To(Equal(disp.Name))
			Expect(pod.Containers[0].Image).To(Equal(toolsetDispImage))
			Expect(pod.Containers[0].Env).To(ContainElement(corev1.EnvVar{Name: envDispCleanupOnly, Value: "true"}))
			Expect(pod.Volumes[0].Secret.SecretName).To(Equal(toolsetOpenShellSecret))
			resources := pod.Containers[0].Resources
			Expect(resources.Requests.Cpu().String()).To(Equal("10m"))
			Expect(resources.Requests.Memory().String()).To(Equal("64Mi"))
			Expect(resources.Limits.Cpu().String()).To(Equal("100m"))
			Expect(resources.Limits.Memory().String()).To(Equal("128Mi"))
			reconcileDeleting()

			Expect(recorder.Events).NotTo(Receive())

			By("replacing a failed Job while keeping the finalizer")
			job.Status.StartTime = new(metav1.Now())
			job.Status.Conditions = []batchv1.JobCondition{
				{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue},
				{Type: batchv1.JobFailed, Status: corev1.ConditionTrue},
			}
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
			failedID := job.UID
			reconcileDeleting()
			Expect(recorder.Events).To(Receive(ContainSubstring("attempt 1 of 5 failed and will be retried")))
			reconcileDeleting()
			Expect(recorder.Events).NotTo(Receive(), "a failed Job is counted once")
			finishTestForegroundDeletion(ctx, disp, &batchv1.Job{})

			By("waiting for the backoff before creating another Job")
			reconcileDeleting()
			Expect(k8sClient.Get(ctx, disp, &batchv1.Job{})).To(MatchError(apierrors.IsNotFound, "backoff"))
			Expect(meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)).To(HaveField("Reason", ReasonCleanupRetrying))
			expireCleanupBackoff(ctx, disp)
			reconcileDeleting()
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal CleanupJobCreated")))
			job = &batchv1.Job{}
			Expect(k8sClient.Get(ctx, disp, job)).To(Succeed())
			Expect(job.UID).NotTo(Equal(failedID))

			By("removing the resources only after cleanup succeeds")
			now := metav1.Now()
			job.Status.StartTime, job.Status.CompletionTime = &now, &now
			job.Status.Succeeded = 1
			job.Status.Conditions = []batchv1.JobCondition{
				{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue},
				{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
			}
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
			reconcileDeleting()
			Expect(k8sClient.Get(ctx, disp, &corev1.ServiceAccount{})).To(MatchError(apierrors.IsNotFound, "account removed"))
			reconcileDeleting()
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal CleanupJobSucceeded")))
			finishTestForegroundDeletion(ctx, disp, &batchv1.Job{})
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, toolset)).To(MatchError(apierrors.IsNotFound, "toolset removed"))
		})

		// deletedProvisionedToolset deploys a dispatcher for a toolset, deletes
		// the toolset, and lets the dispatcher Deployment stop, so that the
		// next reconcile reaches sandbox cleanup.
		deletedProvisionedToolset := func(name, backend string) (*MCPToolsetReconciler, *events.FakeRecorder, client.ObjectKey) {
			createReadyServer(ctx, backend, fmt.Sprintf("http://%s.default.svc:8080/mcp", backend))
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			key := client.ObjectKeyFromObject(toolset)
			r := newToolsetReconciler()
			recorder := events.NewFakeRecorder(testRecorderBuffer)
			r.Recorder = recorder
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Delete(ctx, toolset)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			finishTestForegroundDeletion(ctx, dispatcherKey(name), &appsv1.Deployment{})
			for len(recorder.Events) > 0 {
				<-recorder.Events
			}
			return r, recorder, key
		}

		readyCondition := func(key client.ObjectKey) *metav1.Condition {
			var toolset mcpv1alpha1.MCPToolset
			Expect(k8sClient.Get(ctx, key, &toolset)).To(Succeed())
			Expect(toolset.Finalizers).To(ContainElement(mcpToolsetFinalizer))
			return meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)
		}

		It("stops creating cleanup Jobs after the attempt cap and reports CleanupFailed", func() {
			const name = "capped-toolset"
			r, recorder, key := deletedProvisionedToolset(name, "capped-backend")
			disp := dispatcherKey(name)
			var account corev1.ServiceAccount
			Expect(k8sClient.Get(ctx, disp, &account)).To(Succeed())
			account.Annotations[cleanupAttemptsAnnotation] = strconv.Itoa(cleanupMaxAttempts - 1)
			account.Annotations[cleanupLastFailureAnnotation] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			Expect(k8sClient.Update(ctx, &account)).To(Succeed())

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal CleanupJobCreated")))
			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, disp, job)).To(Succeed())
			job.Status.StartTime = new(metav1.Now())
			job.Status.Conditions = []batchv1.JobCondition{
				{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue},
				{Type: batchv1.JobFailed, Status: corev1.ConditionTrue},
			}
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("attempt 5 of 5 failed; no further attempts")))
			finishTestForegroundDeletion(ctx, disp, &batchv1.Job{})

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("Warning CleanupFailed")))
			Expect(k8sClient.Get(ctx, disp, &batchv1.Job{})).To(MatchError(apierrors.IsNotFound, "no Job after the cap"))
			condition := readyCondition(key)
			Expect(condition).To(HaveField("Reason", ReasonCleanupFailed))
			Expect(condition.Message).To(ContainSubstring(skipSandboxCleanupAnnotation))

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).NotTo(Receive(), "the condition is reported once")
			Expect(k8sClient.Get(ctx, disp, &batchv1.Job{})).To(MatchError(apierrors.IsNotFound, "still no Job"))
		})

		It("does not create a cleanup Job while the gateway Secret is missing, and releases on the escape hatch", func() {
			const name = "blocked-toolset"
			r, recorder, key := deletedProvisionedToolset(name, "blocked-backend")
			disp := dispatcherKey(name)
			secret := ensureOpenShellConfig(ctx)
			Expect(k8sClient.Delete(ctx, secret)).To(Succeed())

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("Warning CleanupBlocked")))
			Expect(k8sClient.Get(ctx, disp, &batchv1.Job{})).To(MatchError(apierrors.IsNotFound, "no Job without the Secret"))
			Expect(readyCondition(key)).To(HaveField("Reason", ReasonCleanupBlocked))

			By("releasing the toolset without sandbox cleanup")
			var toolset mcpv1alpha1.MCPToolset
			Expect(k8sClient.Get(ctx, key, &toolset)).To(Succeed())
			toolset.Annotations = map[string]string{skipSandboxCleanupAnnotation: "true"}
			Expect(k8sClient.Update(ctx, &toolset)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(And(
				ContainSubstring("Warning SandboxCleanupSkipped"),
				ContainSubstring("app.kubernetes.io/managed-by=mcp-lifecycle-operator,app.kubernetes.io/component=code-mode-execution,"+
					"mcp.x-k8s.io/toolset="+name+",mcp.x-k8s.io/toolset-namespace="+toolsetTestNamespace),
			)))
			Expect(k8sClient.Get(ctx, key, &toolset)).To(MatchError(apierrors.IsNotFound, "toolset released"))
			Expect(k8sClient.Get(ctx, disp, &corev1.ServiceAccount{})).To(MatchError(apierrors.IsNotFound, "account removed"))
		})

		It("honors the escape hatch only after a cleanup attempt failed, and deletes the running Job", func() {
			const name = "skipped-toolset"
			r, recorder, key := deletedProvisionedToolset(name, "skipped-backend")
			disp := dispatcherKey(name)
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal CleanupJobCreated")))
			Expect(readyCondition(key)).To(HaveField("Reason", ReasonCleanupInProgress))

			By("ignoring the annotation while the first attempt runs")
			var toolset mcpv1alpha1.MCPToolset
			Expect(k8sClient.Get(ctx, key, &toolset)).To(Succeed())
			toolset.Annotations = map[string]string{skipSandboxCleanupAnnotation: "true"}
			Expect(k8sClient.Update(ctx, &toolset)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).NotTo(Receive())
			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, disp, job)).To(Succeed())
			Expect(job.DeletionTimestamp.IsZero()).To(BeTrue())

			By("releasing once an earlier attempt has failed")
			var account corev1.ServiceAccount
			Expect(k8sClient.Get(ctx, disp, &account)).To(Succeed())
			account.Annotations[cleanupAttemptsAnnotation] = "1"
			Expect(k8sClient.Update(ctx, &account)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			By("keeping the finalizer and the attempt count until the Job pods stop")
			Expect(recorder.Events).NotTo(Receive())
			Expect(readyCondition(key).Message).To(ContainSubstring("waiting for the pods of cleanup Job"))
			Expect(k8sClient.Get(ctx, disp, job)).To(Succeed())
			Expect(job.DeletionTimestamp.IsZero()).To(BeFalse())
			Expect(job.Finalizers).To(ContainElement(metav1.FinalizerDeleteDependents), "foreground deletion")
			Expect(k8sClient.Get(ctx, disp, &corev1.ServiceAccount{})).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).NotTo(Receive())
			Expect(readyCondition(key)).NotTo(BeNil())

			finishTestForegroundDeletion(ctx, disp, &batchv1.Job{})
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("Warning SandboxCleanupSkipped")))
			Expect(k8sClient.Get(ctx, key, &toolset)).To(MatchError(apierrors.IsNotFound, "toolset released"))
			Expect(k8sClient.Get(ctx, disp, &corev1.ServiceAccount{})).To(MatchError(apierrors.IsNotFound, "account removed"))
		})

		It("does not honor the escape hatch on a stale CleanupBlocked condition", func() {
			const name = "unblocked-toolset"
			r, recorder, key := deletedProvisionedToolset(name, "unblocked-backend")
			disp := dispatcherKey(name)
			Expect(k8sClient.Delete(ctx, ensureOpenShellConfig(ctx))).To(Succeed())
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("Warning CleanupBlocked")))

			ensureOpenShellConfig(ctx)
			var toolset mcpv1alpha1.MCPToolset
			Expect(k8sClient.Get(ctx, key, &toolset)).To(Succeed())
			toolset.Annotations = map[string]string{skipSandboxCleanupAnnotation: "true"}
			Expect(k8sClient.Update(ctx, &toolset)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal CleanupJobCreated")))
			Expect(readyCondition(key)).To(HaveField("Reason", ReasonCleanupInProgress))
			Expect(k8sClient.Get(ctx, disp, &batchv1.Job{})).To(Succeed())
		})

		It("does not honor the escape hatch on a stale CleanupBlocked condition while a Job runs", func() {
			const name = "blocked-running-toolset"
			r, recorder, key := deletedProvisionedToolset(name, "blocked-running-backend")
			disp := dispatcherKey(name)
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal CleanupJobCreated")))
			secret := ensureOpenShellConfig(ctx)
			DeferCleanup(func() { ensureOpenShellConfig(ctx) })
			Expect(k8sClient.Delete(ctx, secret)).To(Succeed())

			var toolset mcpv1alpha1.MCPToolset
			Expect(k8sClient.Get(ctx, key, &toolset)).To(Succeed())
			meta.SetStatusCondition(&toolset.Status.Conditions, metav1.Condition{
				Type: ConditionTypeReady, Status: metav1.ConditionFalse, Reason: ReasonCleanupBlocked, Message: "stale",
			})
			Expect(k8sClient.Status().Update(ctx, &toolset)).To(Succeed())
			Expect(k8sClient.Get(ctx, key, &toolset)).To(Succeed())
			toolset.Annotations = map[string]string{skipSandboxCleanupAnnotation: "true"}
			Expect(k8sClient.Update(ctx, &toolset)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, disp, job)).To(Succeed())
			Expect(job.DeletionTimestamp.IsZero()).To(BeTrue(), "a started Job is not skipped")
			Expect(readyCondition(key)).To(HaveField("Reason", ReasonCleanupInProgress))
		})

		It("does not honor the escape hatch on the attempt count of a foreign ServiceAccount", func() {
			const name = "foreign-account-toolset"
			r, recorder, key := deletedProvisionedToolset(name, "foreign-account-backend")
			disp := dispatcherKey(name)
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal CleanupJobCreated")))

			var account corev1.ServiceAccount
			Expect(k8sClient.Get(ctx, disp, &account)).To(Succeed())
			account.Annotations[labelToolset] = "another-toolset"
			account.Annotations[cleanupAttemptsAnnotation] = "1"
			Expect(k8sClient.Update(ctx, &account)).To(Succeed())
			var toolset mcpv1alpha1.MCPToolset
			Expect(k8sClient.Get(ctx, key, &toolset)).To(Succeed())
			toolset.Annotations = map[string]string{skipSandboxCleanupAnnotation: "true"}
			Expect(k8sClient.Update(ctx, &toolset)).To(Succeed())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).NotTo(Receive())
			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, disp, job)).To(Succeed())
			Expect(job.DeletionTimestamp.IsZero()).To(BeTrue(), "the running Job is not skipped")
			Expect(readyCondition(key)).To(HaveField("Reason", ReasonCleanupInProgress))
		})

		It("repairs the condition of a running Job and reports a late success as cleanup, not a skip", func() {
			const name = "late-success-toolset"
			r, recorder, key := deletedProvisionedToolset(name, "late-success-backend")
			disp := dispatcherKey(name)
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal CleanupJobCreated")))

			By("restoring CleanupInProgress when the status write after creating the Job was lost")
			var toolset mcpv1alpha1.MCPToolset
			Expect(k8sClient.Get(ctx, key, &toolset)).To(Succeed())
			meta.SetStatusCondition(&toolset.Status.Conditions, metav1.Condition{
				Type: ConditionTypeReady, Status: metav1.ConditionFalse, Reason: ReasonCleanupRetrying, Message: "stale",
			})
			Expect(k8sClient.Status().Update(ctx, &toolset)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(readyCondition(key)).To(HaveField("Reason", ReasonCleanupInProgress))

			By("finishing a Job that succeeded after the skip annotation was set")
			var account corev1.ServiceAccount
			Expect(k8sClient.Get(ctx, disp, &account)).To(Succeed())
			account.Annotations[cleanupAttemptsAnnotation] = "1"
			Expect(k8sClient.Update(ctx, &account)).To(Succeed())
			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, disp, job)).To(Succeed())
			now := metav1.Now()
			job.Status.StartTime = &now
			job.Status.Conditions = []batchv1.JobCondition{
				{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue},
			}
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
			Expect(k8sClient.Get(ctx, key, &toolset)).To(Succeed())
			toolset.Annotations = map[string]string{skipSandboxCleanupAnnotation: "true"}
			Expect(k8sClient.Update(ctx, &toolset)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, disp, job)).To(Succeed())
			Expect(job.DeletionTimestamp.IsZero()).To(BeTrue(), "a Job that met its success criteria is not skipped")
			job.Status.CompletionTime = &now
			job.Status.Succeeded = 1
			job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue})
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
			for range 2 {
				_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal CleanupJobSucceeded")))
			finishTestForegroundDeletion(ctx, disp, &batchv1.Job{})
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).NotTo(Receive(), "no SandboxCleanupSkipped event")
			Expect(k8sClient.Get(ctx, key, &toolset)).To(MatchError(apierrors.IsNotFound, "toolset released"))
		})

		It("counts a failed Job once when deleting it fails", func() {
			const name = "dedup-toolset"
			r, recorder, key := deletedProvisionedToolset(name, "dedup-backend")
			disp := dispatcherKey(name)
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("Normal CleanupJobCreated")))
			job := &batchv1.Job{}
			Expect(k8sClient.Get(ctx, disp, job)).To(Succeed())
			job.Status.StartTime = new(metav1.Now())
			job.Status.Conditions = []batchv1.JobCondition{
				{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue},
				{Type: batchv1.JobFailed, Status: corev1.ConditionTrue},
			}
			Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())

			failing := &failJobDeleteClient{Client: r.Client, failures: 1}
			r.Client = failing
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).To(HaveOccurred())
			Expect(recorder.Events).NotTo(Receive())
			Expect(k8sClient.Get(ctx, disp, job)).To(Succeed())
			Expect(job.DeletionTimestamp.IsZero()).To(BeTrue(), "the counted Job is still present")

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("attempt 1 of 5 failed and will be retried")))
			var account corev1.ServiceAccount
			Expect(k8sClient.Get(ctx, disp, &account)).To(Succeed())
			Expect(account.Annotations).To(HaveKeyWithValue(cleanupAttemptsAnnotation, "1"))
		})

		It("deletes the dispatcher NetworkPolicy when the escape hatch releases the toolset", func() {
			const name = "skipped-netpol-toolset"
			r, recorder, key := deletedProvisionedToolset(name, "skipped-netpol-backend")
			disp := dispatcherKey(name)
			Expect(k8sClient.Get(ctx, disp, &networkingv1.NetworkPolicy{})).To(Succeed(), "policy outlives the Deployment")

			var account corev1.ServiceAccount
			Expect(k8sClient.Get(ctx, disp, &account)).To(Succeed())
			account.Annotations[cleanupAttemptsAnnotation] = "1"
			Expect(k8sClient.Update(ctx, &account)).To(Succeed())
			var toolset mcpv1alpha1.MCPToolset
			Expect(k8sClient.Get(ctx, key, &toolset)).To(Succeed())
			toolset.Annotations = map[string]string{skipSandboxCleanupAnnotation: "true"}
			Expect(k8sClient.Update(ctx, &toolset)).To(Succeed())

			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("Warning SandboxCleanupSkipped")))
			Expect(k8sClient.Get(ctx, key, &toolset)).To(MatchError(apierrors.IsNotFound, "toolset released"))
			Expect(k8sClient.Get(ctx, disp, &networkingv1.NetworkPolicy{})).To(MatchError(apierrors.IsNotFound, "no orphaned policy"))
			Expect(k8sClient.Get(ctx, disp, &corev1.ServiceAccount{})).To(MatchError(apierrors.IsNotFound, "account removed"))
		})

		It("does not remove an unrelated Job for a toolset that never provisioned a dispatcher", func() {
			toolset := &mcpv1alpha1.MCPToolset{
				Name: "never-provisioned", Namespace: toolsetTestNamespace,
				Finalizers: []string{mcpToolsetFinalizer},
				Spec:       mcpv1alpha1.MCPToolsetSpec{Servers: []string{"missing-backend"}},
			}
			DeferCleanup(func() { deleteToolsetResources(ctx, toolset.Name) })
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			dispatcher := dispatcherKey(toolset.Name)
			job := newCleanupJob(toolset, dispatcher, toolsetDispImage, toolsetOpenShellSecret)
			job.Annotations[cleanupToolsetUIDAnnotation] = "different-uid"
			Expect(k8sClient.Create(ctx, job)).To(Succeed())
			key := client.ObjectKeyFromObject(toolset)
			Expect(k8sClient.Delete(ctx, toolset)).To(Succeed())
			r := newToolsetReconciler()
			r.DispatcherImage, r.OpenShellConfigSecret = "", ""
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, toolset)).To(MatchError(apierrors.IsNotFound, "toolset removed"))
			Expect(k8sClient.Get(ctx, dispatcher, &batchv1.Job{})).To(Succeed())
		})

		DescribeTable("stops an existing dispatcher when a required setting is missing or its serving identity changes",
			func(name, reason string, change func(*MCPToolsetReconciler)) {
				backend := name + "-backend"
				createReadyServer(ctx, backend, "http://kubernetes.default.svc:8080/mcp")
				DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
				key := client.ObjectKey{Namespace: toolsetTestNamespace, Name: name}
				dispatcher := dispatcherKey(name)
				toolset := &mcpv1alpha1.MCPToolset{
					Name: name, Namespace: toolsetTestNamespace,
					Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
				}
				Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
				r := newToolsetReconciler()
				req := reconcile.Request{NamespacedName: key}
				_, err := r.Reconcile(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Get(ctx, dispatcher, &corev1.Service{})).To(Succeed())

				change(r)
				_, err = r.Reconcile(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Get(ctx, dispatcher, &corev1.Service{})).To(MatchError(apierrors.IsNotFound, "service removed"))
				Expect(k8sClient.Get(ctx, key, toolset)).To(Succeed())
				ready := meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(reason))
				Expect(toolset.Status.ExecuteEndpoint).To(BeEmpty())
			},
			Entry("runner image", "missing-runner-image", ReasonDispatcherError, func(r *MCPToolsetReconciler) { r.RunnerImage = "" }),
			Entry("dispatcher image", "missing-dispatcher-image", ReasonDispatcherError, func(r *MCPToolsetReconciler) { r.DispatcherImage = "" }),
			Entry("review account", "missing-review-account", ReasonDispatcherError, func(r *MCPToolsetReconciler) { r.DispatcherServiceAccount = "" }),
			Entry("dispatcher TLS", "missing-dispatcher-tls", ReasonDispatcherError, func(r *MCPToolsetReconciler) { r.DispatcherTLSSecret = "" }),
			Entry("dispatcher TLS Secret changed", "changed-dispatcher-tls", ReasonDispatcherProgressing, func(r *MCPToolsetReconciler) {
				replacement := &corev1.Secret{Name: "replacement-tls", Namespace: toolsetDispatcherNS, Type: corev1.SecretTypeTLS,
					Data: map[string][]byte{corev1.TLSCertKey: []byte("cert"), corev1.TLSPrivateKeyKey: []byte("key")}}
				if err := k8sClient.Create(ctx, replacement); err != nil {
					Expect(apierrors.IsAlreadyExists(err)).To(BeTrue())
				}
				r.DispatcherTLSSecret = replacement.Name
			}),
			Entry("review account does not exist", "absent-review-account", ReasonDispatcherPrerequisiteMissing, func(r *MCPToolsetReconciler) { r.DispatcherServiceAccount = "absent-reviews" }),
			Entry("dispatcher TLS Secret does not exist", "absent-dispatcher-tls", ReasonDispatcherPrerequisiteMissing, func(r *MCPToolsetReconciler) { r.DispatcherTLSSecret = "absent-tls" }),
		)

		It("names the missing dispatcher prerequisite and re-reconciles when it appears", func() {
			const name, backend = "prerequisite-toolset", "prerequisite-backend"
			createReadyServer(ctx, backend, "http://prerequisite-backend.default.svc:8080/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			key := client.ObjectKeyFromObject(toolset)
			r := newToolsetReconciler()
			r.DispatcherServiceAccount, r.DispatcherTLSSecret = "late-reviews", "late-tls"

			for _, missing := range []string{"ServiceAccount " + toolsetDispatcherNS + "/late-reviews", "TLS Secret " + toolsetDispatcherNS + "/late-tls"} {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Get(ctx, key, toolset)).To(Succeed())
				Expect(meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)).To(SatisfyAll(
					HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonDispatcherPrerequisiteMissing),
					HaveField("Message", ContainSubstring(missing))))
				Expect(k8sClient.Get(ctx, dispatcherKey(name), &appsv1.Deployment{})).To(MatchError(apierrors.IsNotFound, "no dispatcher"))
				if strings.HasPrefix(missing, "ServiceAccount") {
					account := &corev1.ServiceAccount{Name: "late-reviews", Namespace: toolsetDispatcherNS}
					Expect(r.toolsetsForServiceAccount(ctx, account)).To(ContainElement(reconcile.Request{NamespacedName: key}))
					Expect(k8sClient.Create(ctx, account)).To(Succeed())
					DeferCleanup(func() { _ = k8sClient.Delete(ctx, account) })
				}
			}
			secret := &corev1.Secret{Name: "late-tls", Namespace: toolsetDispatcherNS}
			Expect(r.toolsetsForSecret(ctx, secret)).To(ContainElement(reconcile.Request{NamespacedName: key}))
			Expect(r.toolsetsForServiceAccount(ctx, &corev1.ServiceAccount{Name: "late-reviews", Namespace: "elsewhere"})).To(BeEmpty())
		})

		DescribeTable("pins a declarative credential binding and withdraws obsolete approval", func(change string) {
			name := "declarative-binding-" + change
			backendName := name + "-backend"
			endpointURL := fmt.Sprintf("https://%s.default.svc:8443/mcp", backendName)
			binding := &mcpv1alpha1.MCPBackendCredentialBinding{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPBackendCredentialBindingSpec{
					Toolset: name, Server: backendName, URL: endpointURL,
					Provider: "backend-dev", TokenEnv: "MCPLO_TOOL_BACKEND",
				},
				Status: mcpv1alpha1.MCPBackendCredentialBindingStatus{
					Approval: &mcpv1alpha1.MCPBackendCredentialBindingApproval{ToolsetUID: "untrusted", ServerUID: "untrusted"},
				},
			}
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, binding) })
			bindingKey := client.ObjectKeyFromObject(binding)
			Expect(binding.Status.Approval).To(BeNil())
			setGatewayAnnotation(ctx, providerNamespacesAnnotation, `{"backend-dev":["`+toolsetTestNamespace+`"]}`)

			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backendName}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backendName) })
			toolsetKey := client.ObjectKeyFromObject(toolset)
			r := newToolsetReconciler()
			req := reconcile.Request{Namespace: toolsetKey.Namespace, Name: toolsetKey.Name}
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, bindingKey, binding)).To(Succeed())
			Expect(binding.Status.Approval).To(BeNil())

			createReadyServer(ctx, backendName, endpointURL)
			var backend mcpv1.MCPServer
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: toolsetTestNamespace, Name: backendName}, &backend)).To(Succeed())
			_, err = r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, bindingKey, binding)).To(Succeed())
			wantApproval := &mcpv1alpha1.MCPBackendCredentialBindingApproval{ToolsetUID: toolset.UID, ServerUID: backend.UID}
			Expect(binding.Status.Approval).To(Equal(wantApproval))
			Expect(meta.IsStatusConditionTrue(binding.Status.Conditions, ConditionTypeApproved)).To(BeTrue())
			deployment := &appsv1.Deployment{}
			dispatcher := dispatcherKey(name)
			Expect(k8sClient.Get(ctx, dispatcher, deployment)).To(Succeed())
			Expect(deployment.Spec.Template.Spec.Containers[0].Env).To(ContainElement(SatisfyAll(
				HaveField("Name", envDispEndpoints), HaveField("Value", ContainSubstring(`"provider":"backend-dev"`)),
			)))
			edited := binding.DeepCopy()
			edited.Spec.Provider = "other-provider"
			Expect(k8sClient.Update(ctx, edited)).To(MatchError(apierrors.IsInvalid, "immutable binding"))

			switch change {
			case "backend":
				Expect(k8sClient.Delete(ctx, &backend)).To(Succeed())
				createReadyServer(ctx, backendName, endpointURL)
			case "toolset":
				Expect(k8sClient.Get(ctx, toolsetKey, toolset)).To(Succeed())
				toolset.Finalizers = nil
				Expect(k8sClient.Update(ctx, toolset)).To(Succeed())
				Expect(k8sClient.Delete(ctx, toolset)).To(Succeed())
				replacement := &mcpv1alpha1.MCPToolset{Name: name, Namespace: toolsetTestNamespace, Spec: toolset.Spec}
				Expect(k8sClient.Create(ctx, replacement)).To(Succeed())
			case "revoke":
				Expect(k8sClient.Delete(ctx, binding)).To(Succeed())
			case "duplicate":
				duplicate := &mcpv1alpha1.MCPBackendCredentialBinding{
					Name: name + "-other", Namespace: toolsetTestNamespace, Spec: binding.Spec,
				}
				Expect(k8sClient.Create(ctx, duplicate)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, duplicate) })
			case "undelegate":
				setGatewayAnnotation(ctx, providerNamespacesAnnotation, `{"backend-dev":["other-namespace"]}`)
			case "url":
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&backend), &backend)).To(Succeed())
				markToolsetBackendVerified(ctx, &backend, strings.Replace(endpointURL, ":8443", ":9443", 1))
			case "ca-bundle":
				// The URL stays the same, but provider authentication cannot
				// carry a backend CA bundle.
				secret := &corev1.Secret{
					Name: name, Namespace: toolsetTestNamespace,
					Data: map[string][]byte{caBundleKey: generateSelfSignedCAPEMOnly()},
				}
				Expect(k8sClient.Create(ctx, secret)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, secret) })
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&backend), &backend)).To(Succeed())
				backend.Spec.Transport = &mcpv1.TransportConfig{TLS: &mcpv1.TLSClientConfig{
					Enabled: true, CABundleSecret: &mcpv1.SecretReference{Name: name},
				}}
				Expect(k8sClient.Update(ctx, &backend)).To(Succeed())
				markToolsetBackendVerified(ctx, &backend, endpointURL)
			case "unreferenced", "unreferenced-after-denial":
				if change == "unreferenced-after-denial" {
					// An earlier denial is replaced as well.
					setGatewayAnnotation(ctx, providerNamespacesAnnotation, `{"backend-dev":["other-namespace"]}`)
					_, err = r.Reconcile(ctx, req)
					Expect(err).NotTo(HaveOccurred())
					Expect(k8sClient.Get(ctx, bindingKey, binding)).To(Succeed())
					Expect(meta.FindStatusCondition(binding.Status.Conditions, ConditionTypeApproved)).To(
						HaveField("Reason", ReasonProviderNotDelegated))
				}
				Expect(k8sClient.Get(ctx, toolsetKey, toolset)).To(Succeed())
				toolset.Spec.Servers = []string{name + "-other-backend"}
				Expect(k8sClient.Update(ctx, toolset)).To(Succeed())
			}
			_, err = r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, dispatcher, &corev1.Service{})).To(MatchError(apierrors.IsNotFound, "service removed"))
			if change != "revoke" {
				Expect(k8sClient.Get(ctx, bindingKey, binding)).To(Succeed())
				Expect(binding.Status.Approval).To(Equal(wantApproval))
			}
			if change == "backend" || change == "toolset" {
				Expect(meta.FindStatusCondition(binding.Status.Conditions, ConditionTypeApproved)).To(SatisfyAll(
					HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonBackendCredentialStale)))
			}
			// The pin is kept, but the binding no longer reports approval.
			if change == "url" || change == "ca-bundle" {
				Expect(meta.FindStatusCondition(binding.Status.Conditions, ConditionTypeApproved)).To(SatisfyAll(
					HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonBackendCredentialInvalid)))
			}
			if change == "unreferenced" || change == "unreferenced-after-denial" {
				Expect(meta.FindStatusCondition(binding.Status.Conditions, ConditionTypeApproved)).To(SatisfyAll(
					HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonBackendCredentialPending)))
			}
			if change == "duplicate" {
				for _, key := range []client.ObjectKey{bindingKey, {Namespace: toolsetTestNamespace, Name: name + "-other"}} {
					var conflicting mcpv1alpha1.MCPBackendCredentialBinding
					Expect(k8sClient.Get(ctx, key, &conflicting)).To(Succeed())
					Expect(meta.FindStatusCondition(conflicting.Status.Conditions, ConditionTypeApproved)).To(SatisfyAll(
						HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonBackendCredentialConflict)))
				}
			}
			if change == "undelegate" {
				approved := meta.FindStatusCondition(binding.Status.Conditions, ConditionTypeApproved)
				Expect(approved).To(HaveField("Status", metav1.ConditionFalse))
				Expect(approved).To(HaveField("Reason", ReasonProviderNotDelegated))
				Expect(k8sClient.Get(ctx, toolsetKey, toolset)).To(Succeed())
				Expect(meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)).To(
					HaveField("Reason", ReasonInvalidBackendCredentials))
			}
			finishTestForegroundDeletion(ctx, dispatcher, &appsv1.Deployment{})
			if change == "revoke" {
				_, err = r.Reconcile(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Get(ctx, dispatcher, deployment)).To(Succeed())
				Expect(deployment.Spec.Template.Spec.Containers[0].Env).To(ContainElement(SatisfyAll(
					HaveField("Name", envDispEndpoints), HaveField("Value", Not(ContainSubstring(`"credential"`))),
				)))
			}
		},
			Entry("when the backend is recreated", "backend"),
			Entry("when the toolset is recreated", "toolset"),
			Entry("when the binding is deleted", "revoke"),
			Entry("when a conflicting binding is added", "duplicate"),
			Entry("when the provider delegation is removed", "undelegate"),
			Entry("when the server verifies a different endpoint", "url"),
			Entry("when the server verifies a CA bundle for the same endpoint", "ca-bundle"),
			Entry("when the toolset no longer references the server", "unreferenced"),
			Entry("when the toolset no longer references the server of a denied binding", "unreferenced-after-denial"),
		)

		It("reports a binding for a server the toolset never referenced as pending", func() {
			const name = "never-referenced-binding"
			backendName := name + "-backend"
			createReadyServer(ctx, backendName, fmt.Sprintf("http://%s.default.svc:8080/mcp", backendName))
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backendName}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backendName) })
			binding := &mcpv1alpha1.MCPBackendCredentialBinding{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPBackendCredentialBindingSpec{
					Toolset: name, Server: name + "-other-backend", URL: "https://elsewhere.default.svc:8443/mcp",
					Provider: "backend-dev", TokenEnv: "MCPLO_TOOL_BACKEND",
				},
			}
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, binding) })
			_, err := newToolsetReconciler().Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(binding), binding)).To(Succeed())
			Expect(binding.Status.Approval).To(BeNil())
			Expect(meta.FindStatusCondition(binding.Status.Conditions, ConditionTypeApproved)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonBackendCredentialPending)))
		})

		DescribeTable("denies a declarative binding whose provider is not delegated to its namespace", func(name, delegation, reason string) {
			backendName := name + "-backend"
			endpointURL := fmt.Sprintf("https://%s.default.svc:8443/mcp", backendName)
			setGatewayAnnotation(ctx, providerNamespacesAnnotation, delegation)
			createReadyServer(ctx, backendName, endpointURL)
			binding := &mcpv1alpha1.MCPBackendCredentialBinding{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPBackendCredentialBindingSpec{
					Toolset: name, Server: backendName, URL: endpointURL,
					Provider: "other-tenant-provider", TokenEnv: "MCPLO_TOOL_BACKEND",
				},
			}
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, binding) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backendName}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backendName) })

			_, err := newToolsetReconciler().Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, dispatcherKey(name), &appsv1.Deployment{})).To(MatchError(apierrors.IsNotFound, "no dispatcher"))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(toolset), toolset)).To(Succeed())
			ready := meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)
			Expect(ready).To(HaveField("Status", metav1.ConditionFalse))
			Expect(ready).To(HaveField("Reason", ReasonInvalidBackendCredentials))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(binding), binding)).To(Succeed())
			Expect(binding.Status.Approval).To(BeNil())
			approved := meta.FindStatusCondition(binding.Status.Conditions, ConditionTypeApproved)
			Expect(approved).To(HaveField("Status", metav1.ConditionFalse))
			Expect(approved).To(HaveField("Reason", reason))
			if reason == ReasonInvalidProviderDelegation {
				Expect(approved).To(HaveField("Message", invalidProviderDelegationMessage))
			}
			// Status is tenant-visible: it never names delegations of others.
			for _, message := range []string{approved.Message, ready.Message} {
				for _, foreign := range []string{"tenant-m", "secret-tenant-provider", "Secret_Tenant"} {
					Expect(message).NotTo(ContainSubstring(foreign))
				}
			}
		},
			Entry("without a delegation", "undelegated-binding", "", ReasonProviderNotDelegated),
			Entry("when delegated to another namespace", "foreign-binding", `{"other-tenant-provider":["tenant-m"]}`, ReasonProviderNotDelegated),
			Entry("when the delegation is malformed", "malformed-binding", `["other-tenant-provider"]`, ReasonInvalidProviderDelegation),
			Entry("when another tenant's delegation is invalid", "invalid-foreign-binding",
				`{"other-tenant-provider":["tenant-m"],"secret-tenant-provider":["Secret_Tenant"]}`, ReasonInvalidProviderDelegation),
		)

		It("keeps unbound and annotation-bound toolsets serving when the delegation is malformed", func() {
			const unbound, legacy = "malformed-unbound", "malformed-legacy"
			const unboundBackend, legacyBackend = unbound + "-backend", legacy + "-backend"
			legacyURL := fmt.Sprintf("https://%s.default.svc:8443/mcp", legacyBackend)
			createReadyServer(ctx, unboundBackend, "http://malformed-unbound-backend.default.svc:8080/mcp")
			createReadyServer(ctx, legacyBackend, legacyURL)
			DeferCleanup(func() { deleteToolsetResources(ctx, unbound, unboundBackend) })
			DeferCleanup(func() { deleteToolsetResources(ctx, legacy, legacyBackend) })
			r := newToolsetReconciler()
			toolsets := make([]*mcpv1alpha1.MCPToolset, 0, 2)
			for name, backend := range map[string]string{unbound: unboundBackend, legacy: legacyBackend} {
				toolset := &mcpv1alpha1.MCPToolset{
					Name: name, Namespace: toolsetTestNamespace,
					Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
				}
				Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
				toolsets = append(toolsets, toolset)
			}
			var backend mcpv1.MCPServer
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: toolsetTestNamespace, Name: legacyBackend}, &backend)).To(Succeed())
			legacyToolset := toolsets[slices.IndexFunc(toolsets, func(t *mcpv1alpha1.MCPToolset) bool { return t.Name == legacy })]
			annotation, err := json.Marshal([]backendCredentialBinding{{
				Namespace: toolsetTestNamespace, Toolset: legacy, ToolsetUID: legacyToolset.UID,
				Server: legacyBackend, ServerUID: backend.UID, URL: legacyURL,
				Provider: "legacy-provider", TokenEnv: "MCPLO_TOOL_LEGACY",
			}})
			Expect(err).NotTo(HaveOccurred())
			setGatewayAnnotation(ctx, backendCredentialsAnnotation, string(annotation))

			deployments := map[string]*appsv1.Deployment{}
			services := map[string]*corev1.Service{}
			for _, toolset := range toolsets {
				req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
				_, err := r.Reconcile(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				deployments[toolset.Name] = markDispatcherAvailable(ctx, dispatcherKey(toolset.Name))
				_, err = r.Reconcile(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				services[toolset.Name] = dispatcherService(ctx, dispatcherKey(toolset.Name))
			}

			setGatewayAnnotation(ctx, providerNamespacesAnnotation, "{not json")
			for _, toolset := range toolsets {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)})
				Expect(err).NotTo(HaveOccurred())
				expectDispatcherRetained(ctx, dispatcherKey(toolset.Name), deployments[toolset.Name], services[toolset.Name])
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(toolset), toolset)).To(Succeed())
				Expect(meta.IsStatusConditionTrue(toolset.Status.Conditions, ConditionTypeReady)).To(BeTrue())
			}
		})

		DescribeTable("keeps a credentialed dispatcher when listing bindings fails temporarily", func(declarative bool, change string) {
			name := "binding-list-retry-annotation"
			if declarative {
				name = "binding-list-retry-declarative"
			}
			if change != "" {
				name += "-" + change
			}
			backendName := name + "-backend"
			endpointURL := fmt.Sprintf("https://%s.default.svc:8443/mcp", backendName)
			createReadyServer(ctx, backendName, endpointURL)
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backendName}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backendName) })
			credential := codemode.BackendCredential{Provider: "backend-dev", TokenEnv: "MCPLO_TOOL_BACKEND"}
			if declarative {
				setGatewayAnnotation(ctx, providerNamespacesAnnotation, `{"backend-dev":["`+toolsetTestNamespace+`"]}`)
				binding := &mcpv1alpha1.MCPBackendCredentialBinding{
					Name: name, Namespace: toolsetTestNamespace,
					Spec: mcpv1alpha1.MCPBackendCredentialBindingSpec{
						Toolset: name, Server: backendName, URL: endpointURL,
						Provider: credential.Provider, TokenEnv: credential.TokenEnv,
					},
				}
				Expect(k8sClient.Create(ctx, binding)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, binding) })
			} else {
				var backend mcpv1.MCPServer
				Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: toolsetTestNamespace, Name: backendName}, &backend)).To(Succeed())
				annotation, err := json.Marshal([]backendCredentialBinding{{
					Namespace: toolsetTestNamespace, Toolset: name, ToolsetUID: toolset.UID,
					Server: backendName, ServerUID: backend.UID, URL: endpointURL, BackendCredential: credential,
				}})
				Expect(err).NotTo(HaveOccurred())
				setGatewayAnnotation(ctx, backendCredentialsAnnotation, string(annotation))
			}

			r := newToolsetReconciler()
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			deploy := markDispatcherAvailable(ctx, dispatcherKey(name))
			Expect(deploy.Spec.Template.Spec.Containers[0].Env).To(ContainElement(SatisfyAll(
				HaveField("Name", envDispEndpoints), HaveField("Value", ContainSubstring(`"provider":"backend-dev"`)),
			)))
			if declarative {
				Expect(deploy.Spec.Template.Annotations).To(HaveKeyWithValue(declarativeCredentialsAnnotation,
					`{"toolsetUID":"`+string(toolset.UID)+`","servers":["`+backendName+`"]}`))
			} else {
				Expect(deploy.Spec.Template.Annotations).NotTo(HaveKey(declarativeCredentialsAnnotation))
			}
			_, err = r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			svc := dispatcherService(ctx, dispatcherKey(name))

			switch change {
			case "undelegated":
				// The delegation is read with the gateway Secret, so its
				// removal applies even though the bindings cannot be read.
				setGatewayAnnotation(ctx, providerNamespacesAnnotation, `{"backend-dev":["other-namespace"]}`)
			case "annotation-removed":
				// The gateway annotation is read even while bindings cannot
				// be, so a removed entry is withdrawn. The provider stays
				// delegated, which must not retain the credential.
				setGatewayAnnotation(ctx, providerNamespacesAnnotation, `{"backend-dev":["`+toolsetTestNamespace+`"]}`)
				setGatewayAnnotation(ctx, backendCredentialsAnnotation, "")
			case "server-recreated":
				// The cache still shows the old server, so only the live read
				// reveals the replacement, which was never approved.
				var old mcpv1.MCPServer
				serverKey := client.ObjectKey{Namespace: toolsetTestNamespace, Name: backendName}
				Expect(k8sClient.Get(ctx, serverKey, &old)).To(Succeed())
				Expect(k8sClient.Delete(ctx, &old)).To(Succeed())
				createReadyServer(ctx, backendName, endpointURL)
				r.Client = staleClient{Client: k8sClient, stale: map[client.ObjectKey]client.Object{serverKey: &old}}
			case "toolset-recreated":
				var old mcpv1alpha1.MCPToolset
				Expect(k8sClient.Get(ctx, req.NamespacedName, &old)).To(Succeed())
				stripped := old.DeepCopy()
				stripped.Finalizers = nil
				Expect(k8sClient.Update(ctx, stripped)).To(Succeed())
				Expect(k8sClient.Delete(ctx, stripped)).To(Succeed())
				replacement := &mcpv1alpha1.MCPToolset{Name: name, Namespace: toolsetTestNamespace, Spec: old.Spec}
				Expect(k8sClient.Create(ctx, replacement)).To(Succeed())
				r.Client = staleClient{Client: k8sClient, stale: map[client.ObjectKey]client.Object{req.NamespacedName: &old}}
			}
			if change == "" {
				// An outdated outcome that the retry must replace.
				var outdated mcpv1alpha1.MCPToolset
				Expect(k8sClient.Get(ctx, req.NamespacedName, &outdated)).To(Succeed())
				meta.SetStatusCondition(&outdated.Status.Conditions, metav1.Condition{
					Type: ConditionTypeReady, Status: metav1.ConditionFalse, Reason: ReasonDispatcherProgressing, Message: "outdated",
				})
				Expect(k8sClient.Status().Update(ctx, &outdated)).To(Succeed())
			}
			r.APIReader = bindingListErrorReader{Reader: k8sClient}
			switch change {
			case "server-unreadable":
				r.APIReader = serverGetErrorReader{bindingListErrorReader{Reader: k8sClient}}
			case "toolset-unreadable":
				r.APIReader = toolsetGetErrorReader{bindingListErrorReader{Reader: k8sClient}}
			}
			_, err = r.Reconcile(ctx, req)
			if change == "toolset-recreated" {
				// The stale toolset cannot record its status.
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).To(MatchError(errRetryBackendCredentialLookup))
			}
			if change != "" {
				Expect(k8sClient.Get(ctx, dispatcherKey(name), &corev1.Service{})).To(MatchError(apierrors.IsNotFound, "service removed"))
				finishTestForegroundDeletion(ctx, dispatcherKey(name), &appsv1.Deployment{})
				return
			}
			expectDispatcherRetained(ctx, dispatcherKey(name), deploy, svc)
			var got mcpv1alpha1.MCPToolset
			Expect(k8sClient.Get(ctx, req.NamespacedName, &got)).To(Succeed())
			Expect(meta.FindStatusCondition(got.Status.Conditions, ConditionTypeReady)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionTrue), HaveField("Reason", ReasonDispatcherAvailable)))
			Expect(got.Status.ExecuteEndpoint).NotTo(BeEmpty())
		},
			Entry("for a gateway annotation binding", false, ""),
			Entry("for a declarative binding", true, ""),
			Entry("unless the declarative provider is no longer delegated", true, "undelegated"),
			Entry("unless the gateway annotation entry was removed", false, "annotation-removed"),
			Entry("unless the server was recreated", true, "server-recreated"),
			Entry("unless the toolset was recreated", true, "toolset-recreated"),
			Entry("unless the server cannot be read either", true, "server-unreadable"),
			Entry("unless the toolset cannot be read either", true, "toolset-unreadable"),
		)

		DescribeTable("re-checks a toolset whose bindings cannot be read", func(name string, listErr error) {
			backendName := name + "-backend"
			createReadyServer(ctx, backendName, fmt.Sprintf("http://%s.default.svc:8080/mcp", backendName))
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backendName}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backendName) })
			r := newToolsetReconciler()
			r.APIReader = bindingListErrorReader{Reader: k8sClient, err: listErr}
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(credentialLookupRequeueAfter))
			Expect(k8sClient.Get(ctx, dispatcherKey(name), &appsv1.Deployment{})).To(MatchError(apierrors.IsNotFound, "no dispatcher"))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(toolset), toolset)).To(Succeed())
			Expect(meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonInvalidBackendCredentials)))
		},
			Entry("without access", "binding-list-forbidden",
				apierrors.NewForbidden(schema.GroupResource{Group: "mcp.x-k8s.io", Resource: "mcpbackendcredentialbindings"}, "", errors.New("denied"))),
			Entry("after the CRD was removed", "binding-list-not-found",
				apierrors.NewNotFound(schema.GroupResource{Group: "mcp.x-k8s.io", Resource: "mcpbackendcredentialbindings"}, "")),
		)

		It("keeps other servers serving while a binding waits for its server", func() {
			const name = "pending-binding"
			const ready, waiting = name + "-ready", name + "-waiting"
			readyURL := fmt.Sprintf("https://%s.default.svc:8443/mcp", ready)
			waitingURL := fmt.Sprintf("https://%s.default.svc:8443/mcp", waiting)
			createReadyServer(ctx, ready, readyURL)
			createReadyServer(ctx, waiting, waitingURL)
			setGatewayAnnotation(ctx, providerNamespacesAnnotation, `{"backend-dev":["`+toolsetTestNamespace+`"]}`)
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{ready, waiting}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			DeferCleanup(func() { deleteToolsetResources(ctx, name, ready, waiting) })
			r := newToolsetReconciler()
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			deploy := markDispatcherAvailable(ctx, dispatcherKey(name))
			_, err = r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			svc := dispatcherService(ctx, dispatcherKey(name))

			// The waiting server has an outage, and a binding for it is
			// created before it recovers.
			var backend mcpv1.MCPServer
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: toolsetTestNamespace, Name: waiting}, &backend)).To(Succeed())
			markToolsetBackendUnavailable(ctx, &backend)
			binding := &mcpv1alpha1.MCPBackendCredentialBinding{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPBackendCredentialBindingSpec{
					Toolset: name, Server: waiting, URL: waitingURL,
					Provider: "backend-dev", TokenEnv: "MCPLO_TOOL_BACKEND",
				},
			}
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, binding) })
			_, err = r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			expectDispatcherRetained(ctx, dispatcherKey(name), deploy, svc)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(binding), binding)).To(Succeed())
			Expect(binding.Status.Approval).To(BeNil())
			Expect(meta.FindStatusCondition(binding.Status.Conditions, ConditionTypeApproved)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonBackendCredentialPending)))
			Expect(k8sClient.Get(ctx, req.NamespacedName, toolset)).To(Succeed())
			Expect(toolset.Status.ExecuteEndpoint).To(BeEmpty())
			Expect(meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonServersNotResolved),
				HaveField("Message", ContainSubstring(waiting))))

			// Once verified, the server is served only with its credential:
			// the dispatcher is replaced before it serves the new endpoint.
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: toolsetTestNamespace, Name: waiting}, &backend)).To(Succeed())
			markToolsetBackendVerified(ctx, &backend, waitingURL)
			_, err = r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, dispatcherKey(name), &corev1.Service{})).To(MatchError(apierrors.IsNotFound, "service removed"))
			finishTestForegroundDeletion(ctx, dispatcherKey(name), &appsv1.Deployment{})
			_, err = r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			var replacement appsv1.Deployment
			Expect(k8sClient.Get(ctx, dispatcherKey(name), &replacement)).To(Succeed())
			endpoints, err := codemode.UnmarshalEndpoints(replacement.Spec.Template.Spec.Containers[0].Env[slices.IndexFunc(
				replacement.Spec.Template.Spec.Containers[0].Env, func(env corev1.EnvVar) bool { return env.Name == envDispEndpoints })].Value)
			Expect(err).NotTo(HaveOccurred())
			Expect(endpoints).To(ContainElement(SatisfyAll(
				HaveField("Server", waiting), HaveField("Credential", Not(BeNil())))))
			Expect(replacement.Spec.Template.Annotations).To(HaveKeyWithValue(declarativeCredentialsAnnotation,
				`{"toolsetUID":"`+string(toolset.UID)+`","servers":["`+waiting+`"]}`))
		})

		It("retries a failed binding status write without relaxing the denial", func() {
			const name = "binding-status-retry"
			backendName := name + "-backend"
			endpointURL := fmt.Sprintf("https://%s.default.svc:8443/mcp", backendName)
			createReadyServer(ctx, backendName, endpointURL)
			setGatewayAnnotation(ctx, providerNamespacesAnnotation, `{"backend-dev":["other-namespace"]}`)
			binding := &mcpv1alpha1.MCPBackendCredentialBinding{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPBackendCredentialBindingSpec{
					Toolset: name, Server: backendName, URL: endpointURL,
					Provider: "backend-dev", TokenEnv: "MCPLO_TOOL_BACKEND",
				},
			}
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, binding) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backendName}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backendName) })
			r := newToolsetReconciler()
			r.Client = bindingStatusErrorClient{Client: k8sClient}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
			_, err := r.Reconcile(ctx, req)
			Expect(err).To(MatchError(ContainSubstring("temporary binding status failure")))
			Expect(err).NotTo(MatchError(errRetryBackendCredentialLookup))
			Expect(k8sClient.Get(ctx, dispatcherKey(name), &appsv1.Deployment{})).To(MatchError(apierrors.IsNotFound, "no dispatcher"))
			Expect(k8sClient.Get(ctx, req.NamespacedName, toolset)).To(Succeed())
			Expect(meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonInvalidBackendCredentials)))

			// The retry records the denial once the write succeeds.
			_, err = newToolsetReconciler().Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(binding), binding)).To(Succeed())
			Expect(meta.FindStatusCondition(binding.Status.Conditions, ConditionTypeApproved)).To(
				HaveField("Reason", ReasonProviderNotDelegated))
		})

		It("withdraws the toolset when a binding does not match a verified endpoint", func() {
			const name = "mismatched-binding"
			backendName := name + "-backend"
			createReadyServer(ctx, backendName, fmt.Sprintf("https://%s.default.svc:8443/mcp", backendName))
			setGatewayAnnotation(ctx, providerNamespacesAnnotation, `{"backend-dev":["`+toolsetTestNamespace+`"]}`)
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backendName}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backendName) })
			r := newToolsetReconciler()
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			markDispatcherAvailable(ctx, dispatcherKey(name))
			binding := &mcpv1alpha1.MCPBackendCredentialBinding{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPBackendCredentialBindingSpec{
					Toolset: name, Server: backendName, URL: "https://elsewhere.default.svc:8443/mcp",
					Provider: "backend-dev", TokenEnv: "MCPLO_TOOL_BACKEND",
				},
			}
			Expect(k8sClient.Create(ctx, binding)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, binding) })
			_, err = r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, dispatcherKey(name), &corev1.Service{})).To(MatchError(apierrors.IsNotFound, "service removed"))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(binding), binding)).To(Succeed())
			Expect(meta.FindStatusCondition(binding.Status.Conditions, ConditionTypeApproved)).To(SatisfyAll(
				HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonBackendCredentialInvalid)))
			Expect(k8sClient.Get(ctx, req.NamespacedName, toolset)).To(Succeed())
			Expect(meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)).To(
				HaveField("Reason", ReasonInvalidBackendCredentials))
			finishTestForegroundDeletion(ctx, dispatcherKey(name), &appsv1.Deployment{})
		})

		DescribeTable("retains a credentialed dispatcher only while its configuration stays current", func(change string) {
			name := "outage-bound-toolset-" + change
			const backendName = "outage-bound-backend"
			const otherBackendName = "outage-other-backend"
			const endpointURL = "https://outage-bound-backend.default.svc.cluster.local:8443/mcp"

			secret := ensureOpenShellConfig(ctx)
			secretKey := client.ObjectKeyFromObject(secret)
			gatewayAddress := secret.Data[toolsetSecretAddressKey]
			DeferCleanup(func() {
				Expect(k8sClient.Get(ctx, secretKey, secret)).To(Succeed())
				delete(secret.Annotations, backendCredentialsAnnotation)
				secret.Data[toolsetSecretAddressKey] = gatewayAddress
				Expect(k8sClient.Update(ctx, secret)).To(Succeed())
			})
			createReadyServer(ctx, backendName, endpointURL)
			createReadyServer(ctx, otherBackendName, "http://outage-other-backend.default.svc:8443/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backendName, otherBackendName) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backendName, otherBackendName}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			var backend mcpv1.MCPServer
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: toolsetTestNamespace, Name: backendName}, &backend)).To(Succeed())
			credential := codemode.BackendCredential{Provider: "backend-dev", TokenEnv: "MCPLO_TOOL_BACKEND"}
			binding := backendCredentialBinding{
				Namespace: toolset.Namespace, Toolset: name, ToolsetUID: toolset.UID,
				Server: backendName, ServerUID: backend.UID, URL: endpointURL,
				BackendCredential: credential,
			}
			annotation, err := json.Marshal([]backendCredentialBinding{binding})
			Expect(err).NotTo(HaveOccurred())
			secret.Annotations = map[string]string{backendCredentialsAnnotation: string(annotation)}
			Expect(k8sClient.Update(ctx, secret)).To(Succeed())

			r := newToolsetReconciler()
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
			_, err = r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			dispatcher := dispatcherKey(name)
			var deploy appsv1.Deployment
			Expect(k8sClient.Get(ctx, dispatcher, &deploy)).To(Succeed())
			deploy.Status.ObservedGeneration = deploy.Generation
			deploy.Status.Replicas = 1
			deploy.Status.UpdatedReplicas = 1
			deploy.Status.ReadyReplicas = 1
			deploy.Status.AvailableReplicas = 1
			deploy.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, &deploy)).To(Succeed())

			_, err = r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, req.NamespacedName, toolset)).To(Succeed())
			Expect(toolset.Status.ExecuteEndpoint).NotTo(BeEmpty())

			lookupRetry := change == "allow-list" || change == "gateway"
			if !lookupRetry {
				markToolsetBackendUnavailable(ctx, &backend)
			} else {
				r.APIReader = credentialLookupErrorReader{Reader: k8sClient}
			}
			_, err = r.Reconcile(ctx, req)
			if lookupRetry {
				Expect(err).To(MatchError(errRetryBackendCredentialLookup))
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(k8sClient.Get(ctx, dispatcher, &corev1.Service{})).To(Succeed())

			Expect(k8sClient.Get(ctx, req.NamespacedName, toolset)).To(Succeed())
			switch change {
			case "timeout":
				toolset.Spec.TimeoutSeconds = new(int32(30))
				Expect(k8sClient.Update(ctx, toolset)).To(Succeed())
			case "allow-list":
				toolset.Spec.Servers = []string{backendName}
				Expect(k8sClient.Update(ctx, toolset)).To(Succeed())
			case "gateway":
				secret.Data[toolsetSecretAddressKey] = []byte("new-gateway.openshell.svc:8080")
				Expect(k8sClient.Update(ctx, secret)).To(Succeed())
			case "unrelated-binding":
				other := binding
				other.Toolset = "another-toolset"
				other.ToolsetUID = "another-toolset-uid"
				annotation, err := json.Marshal([]backendCredentialBinding{binding, other})
				Expect(err).NotTo(HaveOccurred())
				secret.Annotations[backendCredentialsAnnotation] = string(annotation)
				Expect(k8sClient.Update(ctx, secret)).To(Succeed())
			case "own-binding":
				binding.Provider = "replacement-provider"
				annotation, err := json.Marshal([]backendCredentialBinding{binding})
				Expect(err).NotTo(HaveOccurred())
				secret.Annotations[backendCredentialsAnnotation] = string(annotation)
				Expect(k8sClient.Update(ctx, secret)).To(Succeed())
			}
			_, err = r.Reconcile(ctx, req)
			if lookupRetry {
				Expect(err).To(MatchError(errRetryBackendCredentialLookup))
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			if change == "unrelated-binding" {
				Expect(k8sClient.Get(ctx, dispatcher, &corev1.Service{})).To(Succeed())
				var retained appsv1.Deployment
				Expect(k8sClient.Get(ctx, dispatcher, &retained)).To(Succeed())
				Expect(retained.UID).To(Equal(deploy.UID))
				Expect(retained.Generation).To(Equal(deploy.Generation))
				Expect(retained.DeletionTimestamp).To(BeNil())
				return
			}
			Expect(k8sClient.Get(ctx, dispatcher, &corev1.Service{})).To(MatchError(apierrors.IsNotFound, "service removed after configuration change"))
			Expect(k8sClient.Get(ctx, req.NamespacedName, toolset)).To(Succeed())
			Expect(toolset.Status.ExecuteEndpoint).To(BeEmpty())
		},
			Entry("timeout change during backend outage", "timeout"),
			Entry("allow-list change during a credential retry", "allow-list"),
			Entry("gateway rotation during a credential retry", "gateway"),
			Entry("unrelated binding added during a backend outage", "unrelated-binding"),
			Entry("credential binding changed during a backend outage", "own-binding"),
		)

		DescribeTable("stops a retained dispatcher when its configuration changes around a backend outage",
			func(name string, change func(context.Context, *MCPToolsetReconciler, reconcile.Request, *mcpv1.MCPServer, *corev1.Secret)) {
				backendName := name + "-backend"
				secret := ensureOpenShellConfig(ctx)
				createReadyServer(ctx, backendName, "http://kubernetes.default.svc:8080/mcp")
				DeferCleanup(func() { deleteToolsetResources(ctx, name, backendName) })
				toolset := &mcpv1alpha1.MCPToolset{
					Name: name, Namespace: toolsetTestNamespace,
					Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backendName}},
				}
				Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
				r := newToolsetReconciler()
				req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
				_, err := r.Reconcile(ctx, req)
				Expect(err).NotTo(HaveOccurred())

				dispatcher := dispatcherKey(name)
				var deploy appsv1.Deployment
				Expect(k8sClient.Get(ctx, dispatcher, &deploy)).To(Succeed())
				deploy.Status.ObservedGeneration = deploy.Generation
				deploy.Status.Replicas = 1
				deploy.Status.UpdatedReplicas = 1
				deploy.Status.ReadyReplicas = 1
				deploy.Status.AvailableReplicas = 1
				deploy.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}}
				Expect(k8sClient.Status().Update(ctx, &deploy)).To(Succeed())

				var backend mcpv1.MCPServer
				Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: toolsetTestNamespace, Name: backendName}, &backend)).To(Succeed())
				change(ctx, r, req, &backend, secret)
				_, err = r.Reconcile(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Get(ctx, dispatcher, &corev1.Service{})).To(MatchError(apierrors.IsNotFound, "service removed"))
				Expect(k8sClient.Get(ctx, req.NamespacedName, toolset)).To(Succeed())
				ready := meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(ReasonServersNotResolved))
				Expect(toolset.Status.ExecuteEndpoint).To(BeEmpty())
			},
			Entry("gateway rotation during outage", "outage-rotation",
				func(ctx context.Context, r *MCPToolsetReconciler, req reconcile.Request, backend *mcpv1.MCPServer, secret *corev1.Secret) {
					markToolsetBackendUnavailable(ctx, backend)
					_, err := r.Reconcile(ctx, req)
					Expect(err).NotTo(HaveOccurred())
					Expect(k8sClient.Get(ctx, dispatcherKey(req.Name), &corev1.Service{})).To(Succeed())
					secret.Data[toolsetSecretAddressKey] = []byte("rotated.openshell.svc:8080")
					Expect(k8sClient.Update(ctx, secret)).To(Succeed())
				}),
			Entry("outage during gateway rollout", "outage-during-rollout",
				func(ctx context.Context, r *MCPToolsetReconciler, req reconcile.Request, backend *mcpv1.MCPServer, secret *corev1.Secret) {
					secret.Data[toolsetSecretAddressKey] = []byte("rotated-during-rollout.openshell.svc:8080")
					Expect(k8sClient.Update(ctx, secret)).To(Succeed())
					_, err := r.Reconcile(ctx, req)
					Expect(err).NotTo(HaveOccurred())
					Expect(k8sClient.Get(ctx, dispatcherKey(req.Name), &corev1.Service{})).To(Succeed())
					markToolsetBackendUnavailable(ctx, backend)
				}),
			Entry("backend spec change with a failed handshake", "outage-backend-replaced",
				func(ctx context.Context, _ *MCPToolsetReconciler, _ reconcile.Request, backend *mcpv1.MCPServer, _ *corev1.Secret) {
					backend.Spec.Config.Port++
					Expect(k8sClient.Update(ctx, backend)).To(Succeed())
					markToolsetBackendUnavailable(ctx, backend)
				}),
		)

		It("reaches Ready=True, publishes the endpoint, and deploys the dispatcher", func() {
			createReadyServer(ctx, serverName, "http://kubernetes.default.svc:8080/mcp")

			toolset := &mcpv1alpha1.MCPToolset{
				Name: toolsetName, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{
					Servers: []string{serverName},
				},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())

			By("deploying the dispatcher but staying out of Ready until it is available")
			r := newToolsetReconciler()
			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: toolsetKey})
			Expect(err).NotTo(HaveOccurred())
			// envtest has no Deployment controller, so the dispatcher never reports
			// Available on its own: readiness must be withheld (gated on availability).
			Expect(res.RequeueAfter).To(BeNumerically(">", 0))

			got := &mcpv1alpha1.MCPToolset{}
			Expect(k8sClient.Get(ctx, toolsetKey, got)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(got.Status.Conditions, ConditionTypeServersResolved)).To(BeTrue())
			progressing := meta.FindStatusCondition(got.Status.Conditions, ConditionTypeReady)
			Expect(progressing).NotTo(BeNil())
			Expect(progressing.Status).To(Equal(metav1.ConditionFalse))
			Expect(progressing.Reason).To(Equal(ReasonDispatcherProgressing))
			Expect(got.Status.ExecuteEndpoint).To(BeEmpty())

			By("creating the dispatcher Deployment with the dispatcher image and runner-image env")
			deploy := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, dispKey, deploy)).To(Succeed())
			container := deploy.Spec.Template.Spec.Containers[0]
			Expect(container.Image).To(Equal(toolsetDispImage))
			Expect(container.Env).To(ContainElement(corev1.EnvVar{Name: envDispRunnerImage, Value: toolsetRunnerImage}))
			Expect(container.ReadinessProbe.HTTPGet.Scheme).To(Equal(corev1.URISchemeHTTPS))
			Expect(container.Env).To(ContainElement(corev1.EnvVar{Name: codemode.EnvDispatcherTLSDir, Value: dispatcherTLSDir}))
			Expect(container.VolumeMounts).To(ContainElement(corev1.VolumeMount{
				Name: dispatcherTLSVolume, MountPath: dispatcherTLSDir, ReadOnly: true,
			}))
			Expect(container.Env).To(ContainElement(corev1.EnvVar{Name: envDispNamespace, Value: toolsetTestNamespace}))
			Expect(deploy.Spec.Template.Spec.ServiceAccountName).To(Equal(toolsetReviewServiceAccount))
			Expect(deploy.Spec.Template.Spec.AutomountServiceAccountToken).To(HaveValue(BeTrue()))
			Expect(deploy.Spec.Template.Spec.TerminationGracePeriodSeconds).To(HaveValue(BeEquivalentTo(dispatcherTerminationGracePeriodSeconds)))
			Expect(container.Resources.Limits.Cpu().String()).To(Equal("500m"))
			Expect(container.Resources.Limits.Memory().String()).To(Equal("256Mi"))
			Expect(deploy.OwnerReferences).To(BeEmpty())
			Expect(deploy.Labels).To(HaveKeyWithValue(labelToolset, toolsetName))
			Expect(deploy.Labels).To(HaveKeyWithValue(labelToolsetNamespace, toolsetTestNamespace))
			Expect(deploy.Annotations).To(HaveKeyWithValue(labelToolset, toolsetName))
			Expect(deploy.Spec.Template.Labels).To(HaveKeyWithValue(labelComponent, dispatcherComponent))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx,
				types.NamespacedName{Name: dispKey.Name, Namespace: toolsetTestNamespace}, &appsv1.Deployment{}))).To(BeTrue(),
				"no dispatcher resource may be created in the toolset namespace")

			By("leaving the defaulted Deployment unchanged on a repeated reconcile")
			resourceVersion := deploy.ResourceVersion
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: toolsetKey})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, dispKey, deploy)).To(Succeed())
			Expect(deploy.ResourceVersion).To(Equal(resourceVersion))

			By("withholding readiness while only an old replica is available")
			deploy.Status.ObservedGeneration = deploy.Generation
			deploy.Status.Replicas = 1
			deploy.Status.AvailableReplicas = 1
			deploy.Status.ReadyReplicas = 1
			deploy.Status.Conditions = []appsv1.DeploymentCondition{{
				Type:    appsv1.DeploymentAvailable,
				Status:  corev1.ConditionTrue,
				Reason:  "MinimumReplicasAvailable",
				Message: "available for test",
			}}
			Expect(k8sClient.Status().Update(ctx, deploy)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: toolsetKey})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, toolsetKey, got)).To(Succeed())
			Expect(meta.IsStatusConditionFalse(got.Status.Conditions, ConditionTypeReady)).To(BeTrue())
			Expect(got.Status.ExecuteEndpoint).To(BeEmpty())

			By("becoming Ready once the updated replica is available")
			Expect(k8sClient.Get(ctx, dispKey, deploy)).To(Succeed())
			deploy.Status.UpdatedReplicas = 1
			Expect(k8sClient.Status().Update(ctx, deploy)).To(Succeed())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: toolsetKey})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, toolsetKey, got)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(got.Status.Conditions, ConditionTypeReady)).To(BeTrue())
			Expect(got.Status.ResolvedServers).To(ConsistOf(serverName))
			Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
			wantEndpoint := fmt.Sprintf("https://%s.%s.svc:%d/mcp", dispKey.Name, toolsetDispatcherNS, dispatcherPort)
			Expect(got.Status.ExecuteEndpoint).To(Equal(wantEndpoint))

			By("creating the dispatcher Service on the execute port")
			svc := &corev1.Service{}
			Expect(k8sClient.Get(ctx, dispKey, svc)).To(Succeed())
			Expect(svc.Spec.Ports).To(HaveLen(1))
			Expect(svc.Spec.Ports[0].Port).To(Equal(int32(dispatcherPort)))

			By("creating the dispatcher ServiceAccount")
			Expect(k8sClient.Get(ctx, dispKey, &corev1.ServiceAccount{})).To(Succeed())

			By("keeping the existing dispatcher during a backend outage")
			server := &mcpv1.MCPServer{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: toolsetTestNamespace, Name: serverName}, server)).To(Succeed())
			server.Status.VerifiedEndpointURL = ""
			Expect(k8sClient.Status().Update(ctx, server)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: toolsetKey})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, dispKey, deploy)).To(Succeed())
			Expect(deploy.DeletionTimestamp.IsZero()).To(BeTrue())
			Expect(k8sClient.Get(ctx, dispKey, svc)).To(Succeed())
			Expect(svc.DeletionTimestamp.IsZero()).To(BeTrue())

			By("stopping that dispatcher when the configured backend is replaced by an unresolved one")
			Expect(k8sClient.Get(ctx, toolsetKey, got)).To(Succeed())
			got.Spec.Servers = []string{"missing-replacement"}
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: toolsetKey})
			Expect(err).NotTo(HaveOccurred())
			// envtest has no garbage collector to finish foreground deletion.
			Expect(k8sClient.Get(ctx, dispKey, deploy)).To(Succeed())
			Expect(deploy.DeletionTimestamp.IsZero()).To(BeFalse())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, dispKey, svc))).To(BeTrue())
			Expect(k8sClient.Get(ctx, toolsetKey, got)).To(Succeed())
			Expect(got.Status.ExecuteEndpoint).To(BeEmpty())
		})

		It("owns an ingress-only dispatcher NetworkPolicy that follows the posture and the toolset lifecycle", func() {
			const name, backend = "netpol-toolset", "netpol-backend"
			createReadyServer(ctx, backend, "http://netpol-backend.default.svc:8080/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			key := client.ObjectKeyFromObject(toolset)
			disp := dispatcherKey(name)
			r := newToolsetReconciler()
			r.NetworkPolicyDefaultPosture = PostureRestricted
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			port := intstr.FromInt32(dispatcherPort)
			tcp := corev1.ProtocolTCP
			wantPorts := []networkingv1.NetworkPolicyPort{{Port: &port, Protocol: &tcp}}

			By("admitting only the toolset namespace on the dispatcher port")
			netpol := &networkingv1.NetworkPolicy{}
			Expect(k8sClient.Get(ctx, disp, netpol)).To(Succeed())
			Expect(netpol.OwnerReferences).To(BeEmpty())
			Expect(netpol.Labels).To(HaveKeyWithValue(labelComponent, dispatcherComponent))
			Expect(netpol.Annotations).To(HaveKeyWithValue(labelToolset, name))
			Expect(netpol.Spec.PodSelector.MatchLabels).To(Equal(dispatcherSelector(toolsetTestNamespace, name)))
			Expect(netpol.Spec.PolicyTypes).To(Equal([]networkingv1.PolicyType{networkingv1.PolicyTypeIngress}))
			Expect(netpol.Spec.Egress).To(BeEmpty())
			Expect(netpol.Spec.Ingress).To(HaveLen(1))
			Expect(netpol.Spec.Ingress[0].Ports).To(Equal(wantPorts))
			Expect(netpol.Spec.Ingress[0].From).To(Equal([]networkingv1.NetworkPolicyPeer{NamespaceNamePeer(toolsetTestNamespace)}))

			By("leaving an unchanged policy alone")
			resourceVersion := netpol.ResourceVersion
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, disp, netpol)).To(Succeed())
			Expect(netpol.ResourceVersion).To(Equal(resourceVersion))

			By("restoring the policy after drift")
			netpol.Spec.Ingress[0].From = nil
			netpol.Spec.PolicyTypes = append(netpol.Spec.PolicyTypes, networkingv1.PolicyTypeEgress)
			Expect(k8sClient.Update(ctx, netpol)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, disp, netpol)).To(Succeed())
			Expect(netpol.Spec.PolicyTypes).To(Equal([]networkingv1.PolicyType{networkingv1.PolicyTypeIngress}))
			Expect(netpol.Spec.Ingress[0].From).To(Equal([]networkingv1.NetworkPolicyPeer{NamespaceNamePeer(toolsetTestNamespace)}))

			By("admitting any source on the dispatcher port under the open posture")
			r.NetworkPolicyDefaultPosture = PostureOpen
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, disp, netpol)).To(Succeed())
			Expect(netpol.Spec.Ingress).To(HaveLen(1))
			Expect(netpol.Spec.Ingress[0].Ports).To(Equal(wantPorts))
			Expect(netpol.Spec.Ingress[0].From).To(BeEmpty())

			By("keeping the policy until the dispatcher pods are gone, then deleting it")
			Expect(k8sClient.Get(ctx, key, toolset)).To(Succeed())
			Expect(k8sClient.Delete(ctx, toolset)).To(Succeed())
			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(Equal(dispatcherRequeueAfter))
			Expect(k8sClient.Get(ctx, disp, netpol)).To(Succeed())
			finishTestForegroundDeletion(ctx, disp, &appsv1.Deployment{})
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, disp, &networkingv1.NetworkPolicy{})).To(MatchError(apierrors.IsNotFound, "policy removed"))
		})

		It("stops an obsolete dispatcher and creates no replacement while the NetworkPolicy fails", func() {
			const name, kept, removed = "netpol-failure-toolset", "netpol-failure-kept", "netpol-failure-removed"
			createReadyServer(ctx, kept, "http://netpol-failure-kept.default.svc:8080/mcp")
			createReadyServer(ctx, removed, "http://netpol-failure-removed.default.svc:8080/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, kept, removed) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{kept, removed}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
			disp := dispatcherKey(name)
			_, err := newToolsetReconciler().Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, disp, &corev1.Service{})).To(Succeed())

			wrapped, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			failing := newToolsetReconciler()
			failing.Client = interceptor.NewClient(wrapped, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*networkingv1.NetworkPolicy); ok {
						return apierrors.NewTimeoutError("simulated NetworkPolicy failure", 1)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			By("keeping a current dispatcher during a transient policy error")
			_, err = failing.Reconcile(ctx, request)
			Expect(err).To(MatchError(ContainSubstring("simulated NetworkPolicy failure")))
			deploy := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, disp, deploy)).To(Succeed())
			Expect(deploy.DeletionTimestamp.IsZero()).To(BeTrue())
			Expect(k8sClient.Get(ctx, disp, &corev1.Service{})).To(Succeed())

			By("stopping the dispatcher whose allow-list still contains a removed backend")
			Expect(k8sClient.Get(ctx, request.NamespacedName, toolset)).To(Succeed())
			toolset.Spec.Servers = []string{kept}
			Expect(k8sClient.Update(ctx, toolset)).To(Succeed())
			_, err = failing.Reconcile(ctx, request)
			Expect(err).To(MatchError(ContainSubstring("simulated NetworkPolicy failure")))
			Expect(k8sClient.Get(ctx, disp, deploy)).To(Succeed())
			Expect(deploy.DeletionTimestamp.IsZero()).To(BeFalse())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, disp, &corev1.Service{}))).To(BeTrue())

			By("creating no replacement until the policy is in place")
			finishTestForegroundDeletion(ctx, disp, &appsv1.Deployment{})
			_, err = failing.Reconcile(ctx, request)
			Expect(err).To(MatchError(ContainSubstring("simulated NetworkPolicy failure")))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, disp, &appsv1.Deployment{}))).To(BeTrue())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, disp, &corev1.Service{}))).To(BeTrue())
		})

		It("stops a dispatcher without current access configuration while backend reads fail", func() {
			const name, backend = "legacy-access-toolset", "legacy-access-backend"
			createReadyServer(ctx, backend, "http://legacy-access-backend.default.svc:8080/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
			disp := dispatcherKey(name)
			_, err := newToolsetReconciler().Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			By("turning the dispatcher into one from before caller authentication")
			deploy := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, disp, deploy)).To(Succeed())
			deploy.Spec.Template.Spec.ServiceAccountName = "default"
			deploy.Spec.Template.Spec.AutomountServiceAccountToken = new(false)
			Expect(k8sClient.Update(ctx, deploy)).To(Succeed())

			wrapped, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			failing := newToolsetReconciler()
			failing.Client = interceptor.NewClient(wrapped, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*mcpv1.MCPServer); ok {
						return apierrors.NewTimeoutError("simulated MCPServer outage", 1)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			By("stopping it although the backend read returns early")
			_, err = failing.Reconcile(ctx, request)
			Expect(err).To(MatchError(ContainSubstring("simulated MCPServer outage")))
			Expect(k8sClient.Get(ctx, disp, deploy)).To(Succeed())
			Expect(deploy.DeletionTimestamp.IsZero()).To(BeFalse())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, disp, &corev1.Service{}))).To(BeTrue())

			By("retrying the Service delete while the Deployment terminates")
			leftover := &corev1.Service{
				Name: disp.Name, Namespace: disp.Namespace,
				Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: dispatcherPort}}},
			}
			Expect(setDispatcherMetadata(toolset, leftover)).To(Succeed())
			Expect(k8sClient.Create(ctx, leftover)).To(Succeed())
			_, err = failing.Reconcile(ctx, request)
			Expect(err).To(MatchError(ContainSubstring("simulated MCPServer outage")))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, disp, &corev1.Service{}))).To(BeTrue())

			By("creating no replacement while the backend read fails")
			finishTestForegroundDeletion(ctx, disp, &appsv1.Deployment{})
			_, err = failing.Reconcile(ctx, request)
			Expect(err).To(MatchError(ContainSubstring("simulated MCPServer outage")))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, disp, &appsv1.Deployment{}))).To(BeTrue())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, disp, &corev1.Service{}))).To(BeTrue())
		})

		It("keeps a current dispatcher in the preflight when the cache still shows it without access configuration", func() {
			const name, backend = "stale-cache-toolset", "stale-cache-backend"
			createReadyServer(ctx, backend, "http://stale-cache-backend.default.svc:8080/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
			disp := dispatcherKey(name)
			_, err := newToolsetReconciler().Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			wrapped, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			stale := newToolsetReconciler()
			stale.Client = interceptor.NewClient(wrapped, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if deploy, ok := obj.(*appsv1.Deployment); ok && key == disp {
						deploy.Spec.Template.Spec.ServiceAccountName = "default"
					}
					return nil
				},
			})
			// The later current-configuration check reads the same cache, so
			// exercise the preflight on its own.
			Expect(k8sClient.Get(ctx, request.NamespacedName, toolset)).To(Succeed())
			Expect(stale.stopDispatcherWithoutCurrentAccess(ctx, toolset)).To(Succeed())
			deploy := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, disp, deploy)).To(Succeed())
			Expect(deploy.DeletionTimestamp.IsZero()).To(BeTrue())
			Expect(k8sClient.Get(ctx, disp, &corev1.Service{})).To(Succeed())
		})

		It("restores stripped ownership metadata of its dispatcher NetworkPolicy", func() {
			const name, backend = "netpol-adopt-toolset", "netpol-adopt-backend"
			createReadyServer(ctx, backend, "http://netpol-adopt-backend.default.svc:8080/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
			disp := dispatcherKey(name)
			r := newToolsetReconciler()
			r.NetworkPolicyDefaultPosture = PostureRestricted
			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			netpol := &networkingv1.NetworkPolicy{}
			Expect(k8sClient.Get(ctx, disp, netpol)).To(Succeed())
			netpol.Labels = nil
			netpol.Annotations = nil
			netpol.Spec.Ingress[0].From = nil
			Expect(k8sClient.Update(ctx, netpol)).To(Succeed())

			recorder := events.NewFakeRecorder(testRecorderBuffer)
			r.Recorder = recorder
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(recorder.Events).To(Receive(ContainSubstring("NetworkPolicyAdopted")))
			Expect(k8sClient.Get(ctx, disp, netpol)).To(Succeed())
			Expect(dispatcherOwnedBy(netpol, toolset)).To(BeTrue())
			Expect(netpol.Labels).To(HaveKeyWithValue(labelManagedBy, managedByValue))
			Expect(netpol.Spec.Ingress[0].From).To(Equal([]networkingv1.NetworkPolicyPeer{NamespaceNamePeer(toolsetTestNamespace)}))
		})

		It("keeps a current dispatcher when the cache still shows an obsolete allow-list", func() {
			const name, backend = "stale-endpoints-toolset", "stale-endpoints-backend"
			createReadyServer(ctx, backend, "http://stale-endpoints-backend.default.svc:8080/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
			disp := dispatcherKey(name)
			_, err := newToolsetReconciler().Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			deploy := markDispatcherAvailable(ctx, disp)
			svc := dispatcherService(ctx, disp)

			wrapped, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			stale := newToolsetReconciler()
			stale.Client = interceptor.NewClient(wrapped, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if cached, ok := obj.(*appsv1.Deployment); ok && key == disp {
						// An earlier dispatcher with a different allow-list.
						for i, env := range cached.Spec.Template.Spec.Containers[0].Env {
							if env.Name == envDispEndpoints {
								cached.Spec.Template.Spec.Containers[0].Env[i].Value = "[]"
							}
						}
					}
					return nil
				},
			})
			_, err = stale.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			expectDispatcherRetained(ctx, disp, deploy, svc)
		})

		It("repairs the NetworkPolicy of a serving dispatcher while backend reads fail", func() {
			const name, backend = "netpol-outage-toolset", "netpol-outage-backend"
			createReadyServer(ctx, backend, "http://netpol-outage-backend.default.svc:8080/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
			disp := dispatcherKey(name)
			r := newToolsetReconciler()
			r.NetworkPolicyDefaultPosture = PostureRestricted
			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			deploy := markDispatcherAvailable(ctx, disp)
			svc := dispatcherService(ctx, disp)

			netpol := &networkingv1.NetworkPolicy{}
			Expect(k8sClient.Get(ctx, disp, netpol)).To(Succeed())
			netpol.Spec.Ingress[0].From = nil
			Expect(k8sClient.Update(ctx, netpol)).To(Succeed())

			wrapped, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			failing := newToolsetReconciler()
			failing.NetworkPolicyDefaultPosture = PostureRestricted
			failing.Client = interceptor.NewClient(wrapped, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*mcpv1.MCPServer); ok {
						return apierrors.NewTimeoutError("simulated MCPServer outage", 1)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			_, err = failing.Reconcile(ctx, request)
			Expect(err).To(MatchError(ContainSubstring("simulated MCPServer outage")))
			Expect(k8sClient.Get(ctx, disp, netpol)).To(Succeed())
			Expect(netpol.Spec.Ingress[0].From).To(Equal([]networkingv1.NetworkPolicyPeer{NamespaceNamePeer(toolsetTestNamespace)}))
			expectDispatcherRetained(ctx, disp, deploy, svc)
		})

		It("applies a repaired NetworkPolicy once when the cache has not seen the repair", func() {
			const name, backend = "netpol-lagging-toolset", "netpol-lagging-backend"
			createReadyServer(ctx, backend, "http://netpol-lagging-backend.default.svc:8080/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
			disp := dispatcherKey(name)
			r := newToolsetReconciler()
			r.NetworkPolicyDefaultPosture = PostureRestricted
			_, err := r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			markDispatcherAvailable(ctx, disp)

			drifted := &networkingv1.NetworkPolicy{}
			Expect(k8sClient.Get(ctx, disp, drifted)).To(Succeed())
			drifted.Spec.Ingress[0].From = nil
			Expect(k8sClient.Update(ctx, drifted)).To(Succeed())

			// The cache keeps serving the drifted policy after the repair.
			r.Client = staleClient{Client: k8sClient, stale: map[client.ObjectKey]client.Object{disp: drifted.DeepCopy()}}
			_, err = r.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, disp, drifted)).To(Succeed())
			Expect(drifted.Spec.Ingress[0].From).To(Equal([]networkingv1.NetworkPolicyPeer{NamespaceNamePeer(toolsetTestNamespace)}))
			Expect(k8sClient.Get(ctx, request.NamespacedName, toolset)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(toolset.Status.Conditions, ConditionTypeReady)).To(BeTrue())
		})

		DescribeTable("handles a NetworkPolicy write error on a current dispatcher by its persistence",
			func(name string, writeErr error, withdrawn bool) {
				backend := name + "-backend"
				createReadyServer(ctx, backend, fmt.Sprintf("http://%s.default.svc:8080/mcp", backend))
				DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
				toolset := &mcpv1alpha1.MCPToolset{
					Name: name, Namespace: toolsetTestNamespace,
					Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
				}
				Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
				request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
				disp := dispatcherKey(name)
				r := newToolsetReconciler()
				r.NetworkPolicyDefaultPosture = PostureRestricted
				_, err := r.Reconcile(ctx, request)
				Expect(err).NotTo(HaveOccurred())
				deploy := markDispatcherAvailable(ctx, disp)
				svc := dispatcherService(ctx, disp)

				// Strip the ownership metadata, so the repair also adopts the policy.
				netpol := &networkingv1.NetworkPolicy{}
				Expect(k8sClient.Get(ctx, disp, netpol)).To(Succeed())
				netpol.Labels, netpol.Annotations = nil, nil
				netpol.Spec.Ingress[0].From = nil
				Expect(k8sClient.Update(ctx, netpol)).To(Succeed())

				wrapped, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
				Expect(err).NotTo(HaveOccurred())
				failing := newToolsetReconciler()
				failing.NetworkPolicyDefaultPosture = PostureRestricted
				recorder := events.NewFakeRecorder(testRecorderBuffer)
				failing.Recorder = recorder
				failing.Client = interceptor.NewClient(wrapped, interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						if _, ok := obj.(*networkingv1.NetworkPolicy); ok {
							return writeErr
						}
						return c.Update(ctx, obj, opts...)
					},
				})
				_, err = failing.Reconcile(ctx, request)
				Expect(err).To(MatchError(writeErr))
				for len(recorder.Events) > 0 {
					Expect(<-recorder.Events).NotTo(ContainSubstring("NetworkPolicyAdopted"), "the policy was not adopted")
				}
				Expect(k8sClient.Get(ctx, request.NamespacedName, toolset)).To(Succeed())
				Expect(meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)).To(SatisfyAll(
					HaveField("Status", metav1.ConditionFalse), HaveField("Reason", ReasonDispatcherError)))
				if !withdrawn {
					expectDispatcherRetained(ctx, disp, deploy, svc)
					return
				}
				Expect(k8sClient.Get(ctx, disp, &corev1.Service{})).To(MatchError(apierrors.IsNotFound, "service removed"))
				Expect(k8sClient.Get(ctx, disp, deploy)).To(Succeed())
				Expect(deploy.DeletionTimestamp.IsZero()).To(BeFalse())
				Expect(toolset.Status.ExecuteEndpoint).To(BeEmpty())
			},
			Entry("keeps serving after a transient error", "netpol-transient", apierrors.NewTimeoutError("simulated policy timeout", 1), false),
			Entry("withdraws after a denied write", "netpol-forbidden",
				apierrors.NewForbidden(schema.GroupResource{Group: "networking.k8s.io", Resource: "networkpolicies"}, "", errors.New("denied by admission")), true),
			Entry("withdraws after an invalid write", "netpol-invalid",
				apierrors.NewInvalid(schema.GroupKind{Group: "networking.k8s.io", Kind: "NetworkPolicy"}, "", nil), true),
		)

		DescribeTable("refuses a same-name NetworkPolicy that is not its dispatcher policy",
			func(name string, mutate func(*networkingv1.NetworkPolicy)) {
				createReadyServer(ctx, serverName, "http://backend.default.svc:8080/mcp")
				DeferCleanup(func() { deleteToolsetResources(ctx, name) })
				disp := dispatcherKey(name)
				port := intstr.FromInt32(dispatcherPort)
				foreign := &networkingv1.NetworkPolicy{
					Name: disp.Name, Namespace: disp.Namespace,
					Spec: networkingv1.NetworkPolicySpec{
						PodSelector: metav1.LabelSelector{MatchLabels: dispatcherSelector(toolsetTestNamespace, name)},
						PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
						Ingress:     []networkingv1.NetworkPolicyIngressRule{{Ports: []networkingv1.NetworkPolicyPort{{Port: &port}}}},
					},
				}
				mutate(foreign)
				Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
				Expect(k8sClient.Get(ctx, disp, foreign)).To(Succeed())
				toolset := &mcpv1alpha1.MCPToolset{
					Name: name, Namespace: toolsetTestNamespace,
					Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{serverName}},
				}
				Expect(k8sClient.Create(ctx, toolset)).To(Succeed())

				_, err := newToolsetReconciler().Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)})
				Expect(err).To(MatchError(ContainSubstring("is not managed by MCPToolset")))
				got := &networkingv1.NetworkPolicy{}
				Expect(k8sClient.Get(ctx, disp, got)).To(Succeed())
				Expect(got.ResourceVersion).To(Equal(foreign.ResourceVersion))
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, disp, &appsv1.Deployment{}))).To(BeTrue())
			},
			Entry("owned by another toolset", "netpol-other-owner", func(np *networkingv1.NetworkPolicy) {
				np.Annotations = map[string]string{labelToolset: "other", labelToolsetNamespace: toolsetTestNamespace}
			}),
			Entry("labelled as another component", "netpol-other-component", func(np *networkingv1.NetworkPolicy) {
				np.Labels = map[string]string{labelComponent: "something-else"}
			}),
			Entry("selecting other pods", "netpol-other-pods", func(np *networkingv1.NetworkPolicy) {
				np.Spec.PodSelector.MatchLabels = map[string]string{"app": "other"}
			}),
			Entry("managed by another tool", "netpol-other-manager", func(np *networkingv1.NetworkPolicy) {
				np.Labels = map[string]string{labelManagedBy: "argocd"}
			}),
			Entry("owned through an owner reference", "netpol-owner-ref", func(np *networkingv1.NetworkPolicy) {
				np.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "owner", UID: "0b1c2d3e"}}
			}),
		)

		It("rejects an existing unmanaged ServiceAccount before creating the dispatcher", func() {
			const name = "toolset-account-collision"
			key := dispatcherKey(name)
			DeferCleanup(func() { deleteToolsetResources(ctx, name) })
			createReadyServer(ctx, serverName, "http://backend.default.svc:8080/mcp")
			account := &corev1.ServiceAccount{Name: key.Name, Namespace: key.Namespace}
			Expect(k8sClient.Create(ctx, account)).To(Succeed())
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{serverName}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())

			r := newToolsetReconciler()
			recorder := events.NewFakeRecorder(testRecorderBuffer)
			r.Recorder = recorder
			request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
			_, err := r.Reconcile(ctx, request)
			Expect(err).To(MatchError(ContainSubstring("is not managed by MCPToolset")))
			Expect(recorder.Events).To(Receive(ContainSubstring("Warning ResourceCollision")))
			_, err = r.Reconcile(ctx, request)
			Expect(recorder.Events).NotTo(Receive())
			Expect(err).To(MatchError(ContainSubstring("is not managed by MCPToolset")))
			Expect(k8sClient.Get(ctx, key, account)).To(Succeed())
			Expect(account.Annotations).To(BeEmpty())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.Deployment{}))).To(BeTrue())
		})

		It("keeps a toolset not ready while a credential retry meets an unmanaged Deployment with its dispatcher name", func() {
			const name, backend = "deploy-collision-retry-toolset", "deploy-collision-retry-backend"
			createReadyServer(ctx, backend, "http://deploy-collision-retry-backend.default.svc:8080/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			key := dispatcherKey(name)
			labels := map[string]string{"app": "unmanaged"}
			foreign := &appsv1.Deployment{
				Name: key.Name, Namespace: key.Namespace,
				Spec: appsv1.DeploymentSpec{
					Selector: &metav1.LabelSelector{MatchLabels: labels},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: labels},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "example.com/unmanaged:1"}}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())

			r := newToolsetReconciler()
			r.APIReader = bindingListErrorReader{Reader: k8sClient}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)})
			Expect(err).To(MatchError(errRetryBackendCredentialLookup))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(toolset), toolset)).To(Succeed())
			Expect(meta.IsStatusConditionTrue(toolset.Status.Conditions, ConditionTypeReady)).To(BeFalse())
			Expect(toolset.Status.ExecuteEndpoint).To(BeEmpty())
			var kept appsv1.Deployment
			Expect(k8sClient.Get(ctx, key, &kept)).To(Succeed())
			Expect(kept.UID).To(Equal(foreign.UID))
			Expect(kept.DeletionTimestamp).To(BeNil())
		})

		It("keeps a serving dispatcher when only the cache shows another owner of its NetworkPolicy", func() {
			const name, backend = "netpol-stale-owner-toolset", "netpol-stale-owner-backend"
			createReadyServer(ctx, backend, "http://netpol-stale-owner-backend.default.svc:8080/mcp")
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(toolset)}
			disp := dispatcherKey(name)
			_, err := newToolsetReconciler().Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			deploy := markDispatcherAvailable(ctx, disp)
			svc := dispatcherService(ctx, disp)

			// The cache still shows the policy as another toolset's, while the
			// live policy is the dispatcher policy of this toolset.
			var cached networkingv1.NetworkPolicy
			Expect(k8sClient.Get(ctx, disp, &cached)).To(Succeed())
			cached.Annotations[labelToolset] = "other-toolset"
			stale := newToolsetReconciler()
			stale.Client = staleClient{Client: k8sClient, stale: map[client.ObjectKey]client.Object{disp: &cached}}
			_, err = stale.Reconcile(ctx, request)
			Expect(err).To(MatchError(ContainSubstring("outdated owner")))
			Expect(err).NotTo(MatchError(errDispatcherResourceCollision))
			expectDispatcherRetained(ctx, disp, deploy, svc)

			// A collision that the live read confirms still withdraws the dispatcher.
			var live networkingv1.NetworkPolicy
			Expect(k8sClient.Get(ctx, disp, &live)).To(Succeed())
			live.Annotations[labelToolset] = "other-toolset"
			Expect(k8sClient.Update(ctx, &live)).To(Succeed())
			_, err = newToolsetReconciler().Reconcile(ctx, request)
			Expect(err).To(MatchError(errDispatcherResourceCollision))
			Expect(k8sClient.Get(ctx, disp, &corev1.Service{})).To(MatchError(apierrors.IsNotFound, "service removed"))
			finishTestForegroundDeletion(ctx, disp, &appsv1.Deployment{})
		})
	})

	Context("When a toolset cannot become ready", func() {
		// reconcileToolset creates a toolset, reconciles it once, and returns the
		// refreshed object. It registers cleanup for the toolset and any dispatcher
		// resources it might own.
		reconcileToolset := func(name string, spec mcpv1alpha1.MCPToolsetSpec) *mcpv1alpha1.MCPToolset {
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: spec,
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			DeferCleanup(func() { deleteToolsetResources(ctx, name) })

			_, err := newToolsetReconciler().Reconcile(ctx, reconcile.Request{
				Name: name, Namespace: toolsetTestNamespace,
			})
			Expect(err).NotTo(HaveOccurred())

			got := &mcpv1alpha1.MCPToolset{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: toolsetTestNamespace}, got)).To(Succeed())
			return got
		}

		expectNoDispatcher := func(toolset string) {
			key := dispatcherKey(toolset)
			err := k8sClient.Get(ctx, key, &appsv1.Deployment{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no dispatcher must be deployed for a not-ready toolset")
		}

		It("reports ServersResolved=False and Ready=False naming a missing server", func() {
			const name = "toolset-missing-server"
			got := reconcileToolset(name, mcpv1alpha1.MCPToolsetSpec{
				Servers: []string{"ghost-server"},
			})

			resolved := meta.FindStatusCondition(got.Status.Conditions, ConditionTypeServersResolved)
			Expect(resolved).NotTo(BeNil())
			Expect(resolved.Status).To(Equal(metav1.ConditionFalse))
			Expect(resolved.Reason).To(Equal(ReasonServersMissing))
			Expect(resolved.Message).To(ContainSubstring("ghost-server"))

			ready := meta.FindStatusCondition(got.Status.Conditions, ConditionTypeReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(ReasonServersNotResolved))

			Expect(got.Status.ExecuteEndpoint).To(BeEmpty())
			expectNoDispatcher(name)
		})

		It("reports InvalidEndpoints when OpenShell cannot build a sandbox policy", func() {
			const name = "toolset-invalid-endpoint"
			const backend = "ip-backend"
			DeferCleanup(func() { deleteToolsetResources(ctx, name, backend) })
			createReadyServer(ctx, backend, "http://10.0.0.1:8080/mcp")
			toolset := &mcpv1alpha1.MCPToolset{
				Name: name, Namespace: toolsetTestNamespace,
				Spec: mcpv1alpha1.MCPToolsetSpec{Servers: []string{backend}},
			}
			Expect(k8sClient.Create(ctx, toolset)).To(Succeed())
			key := client.ObjectKeyFromObject(toolset)
			// Retrying the same endpoints cannot succeed, so the MCPServer
			// watch drives the next reconcile.
			_, err := newToolsetReconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, toolset)).To(Succeed())
			ready := meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(ReasonInvalidEndpoints))
			Expect(toolset.Status.ExecuteEndpoint).To(BeEmpty())
			expectNoDispatcher(name)
		})
	})
})
