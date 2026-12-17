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
	"fmt"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

const (
	toolsetTestNamespace    = "default"
	toolsetDispatcherNS     = "mcplo-codemode-test"
	toolsetOpenShellSecret  = "openshell-gateway"
	toolsetDispImage        = "quay.io/matzew/execute-code:test"
	toolsetRunnerImage      = "quay.io/matzew/codemode-runner:test"
	toolsetSecretAddressKey = "address"
)

// newToolsetReconciler builds a reconciler wired against the envtest client.
func newToolsetReconciler() *MCPToolsetReconciler {
	return &MCPToolsetReconciler{
		Client:                k8sClient,
		APIReader:             k8sClient,
		Scheme:                k8sClient.Scheme(),
		DispatcherImage:       toolsetDispImage,
		RunnerImage:           toolsetRunnerImage,
		DispatcherNamespace:   toolsetDispatcherNS,
		OpenShellConfigSecret: toolsetOpenShellSecret,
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
			Expect(r.toolsetsForOpenShellConfig(ctx, secret)).To(ContainElement(request))
			other := secret.DeepCopy()
			other.Name = "unrelated"
			Expect(r.toolsetsForOpenShellConfig(ctx, other)).To(BeEmpty())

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
			Expect(template.Spec.Containers[0].Resources.Limits).To(BeEmpty())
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
			Expect(deploy.Spec.Template.Spec.Volumes).To(HaveLen(1))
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
			Expect(recorder.Events).To(Receive(ContainSubstring("Warning CleanupJobFailed")))
			finishTestForegroundDeletion(ctx, disp, &batchv1.Job{})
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

		DescribeTable("stops an existing dispatcher when a required image is unset",
			func(name string, unsetImage func(*MCPToolsetReconciler)) {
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

				unsetImage(r)
				_, err = r.Reconcile(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Get(ctx, dispatcher, &corev1.Service{})).To(MatchError(apierrors.IsNotFound, "service removed"))
				Expect(k8sClient.Get(ctx, key, toolset)).To(Succeed())
				ready := meta.FindStatusCondition(toolset.Status.Conditions, ConditionTypeReady)
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(ReasonDispatcherError))
				Expect(toolset.Status.ExecuteEndpoint).To(BeEmpty())
			},
			Entry("runner image", "missing-runner-image", func(r *MCPToolsetReconciler) { r.RunnerImage = "" }),
			Entry("dispatcher image", "missing-dispatcher-image", func(r *MCPToolsetReconciler) { r.DispatcherImage = "" }),
		)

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
			Expect(container.ReadinessProbe).NotTo(BeNil())
			Expect(container.Env).To(ContainElement(corev1.EnvVar{Name: envDispNamespace, Value: toolsetTestNamespace}))
			Expect(deploy.Spec.Template.Spec.ServiceAccountName).To(Equal(dispKey.Name))
			Expect(deploy.Spec.Template.Spec.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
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
			wantEndpoint := fmt.Sprintf("http://%s.%s.svc:%d/mcp", dispKey.Name, toolsetDispatcherNS, dispatcherPort)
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
			_, err := newToolsetReconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).To(HaveOccurred())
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
