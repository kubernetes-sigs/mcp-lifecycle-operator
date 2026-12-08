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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

var _ = Describe("MCPSkillServer Controller", func() {
	var server *mcpv1alpha1.MCPSkillServer
	var collection *mcpv1alpha1.MCPSkillCollection
	var reconciler *MCPSkillServerReconciler
	var request ctrl.Request
	var resourceKey client.ObjectKey

	BeforeEach(func() {
		namespace := &corev1.Namespace{GenerateName: "skill-server-"}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })

		collection = &mcpv1alpha1.MCPSkillCollection{
			Name: "operations", Namespace: namespace.Name,
			Spec: mcpv1alpha1.MCPSkillCollectionSpec{
				Path: "content",
				Source: mcpv1alpha1.SkillCollectionSource{
					Type: mcpv1alpha1.SkillCollectionSourceOCIImage,
					OCIImage: &mcpv1alpha1.SkillCollectionOCIImageSource{
						Ref:              "quay.io/example/skills:latest",
						ImagePullSecrets: []corev1.LocalObjectReference{{Name: "registry"}},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, collection)).To(Succeed())
		collection.Status = mcpv1alpha1.MCPSkillCollectionStatus{
			ObservedGeneration: collection.Generation,
			ResolvedContent: &mcpv1alpha1.ResolvedSkillCollection{
				Revision: "revision-one",
				OCIImage: &mcpv1alpha1.ResolvedSkillCollectionOCIImage{Ref: "quay.io/example/skills@sha256:" + strings.Repeat("a", 64)},
				Skills: []mcpv1alpha1.SkillInventoryEntry{
					{Name: "diagnose-pods", Path: "directory-name"},
					{Name: "unselected", Path: "another-directory"},
				},
			},
			Conditions: []metav1.Condition{newCondition(ConditionTypeReady, metav1.ConditionTrue, "Resolved", "Content is ready", collection.Generation)},
		}
		Expect(k8sClient.Status().Update(ctx, collection)).To(Succeed())

		server = &mcpv1alpha1.MCPSkillServer{
			Name: "incident-skills", Namespace: namespace.Name,
			Spec: mcpv1alpha1.MCPSkillServerSpec{
				Collections: []mcpv1alpha1.SkillCollectionBinding{{Name: collection.Name, Include: []string{"diagnose-pods"}}},
			},
		}
		Expect(k8sClient.Create(ctx, server)).To(Succeed())
		request = ctrl.Request{NamespacedName: client.ObjectKeyFromObject(server)}
		resourceKey = request.NamespacedName
		reconciler = &MCPSkillServerReconciler{
			Client: k8sClient, APIReader: k8sClient, Scheme: k8sClient.Scheme(),
			Image:     "quay.io/example/mcp-skills:v1",
			Workloads: &MCPServerReconciler{Client: k8sClient, APIReader: k8sClient, Scheme: k8sClient.Scheme()},
		}
	})

	It("publishes only selected directories through same-named owned BYO resources", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		deployment := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, resourceKey, deployment)).To(Succeed())
		Expect(metav1.IsControlledBy(deployment, server)).To(BeTrue())
		Expect(deployment.Spec.Template.Spec.Volumes).To(HaveLen(1))
		Expect(deployment.Spec.Template.Spec.Volumes[0].Image.Reference).To(Equal(collection.Status.ResolvedContent.OCIImage.Ref))
		Expect(deployment.Spec.Template.Spec.ImagePullSecrets).To(Equal([]corev1.LocalObjectReference{{Name: "registry"}}))

		container := deployment.Spec.Template.Spec.Containers[0]
		Expect(container.VolumeMounts).To(HaveLen(1))
		Expect(container.VolumeMounts[0].SubPath).To(Equal("content/directory-name"))
		Expect(container.VolumeMounts[0].ReadOnly).To(BeTrue())
		Expect(container.Args).To(ContainElements("--name=incident-skills", "--skills-dir=/skills/collection-0"))
		Expect(container.ReadinessProbe.HTTPGet.Path).To(Equal("/readyz"))
		Expect(container.LivenessProbe.HTTPGet.Path).To(Equal("/healthz"))

		child := &mcpv1.MCPServer{}
		Expect(k8sClient.Get(ctx, resourceKey, child)).To(Succeed())
		Expect(metav1.IsControlledBy(child, server)).To(BeTrue())
		Expect(child.Spec.WorkloadRef).To(Equal(&mcpv1.WorkloadReference{Name: server.Name, Kind: mcpv1.WorkloadKindDeployment}))
		Expect(child.Spec.ServiceRef.Name).To(Equal(server.Name))
		Expect(child.Spec.Source.ContainerImage).To(BeNil())
		Expect(child.Spec.Gateway).To(BeNil())

		service := &corev1.Service{}
		Expect(k8sClient.Get(ctx, resourceKey, service)).To(Succeed())
		Expect(metav1.IsControlledBy(service, server)).To(BeTrue())
		Expect(service.Spec.SessionAffinity).To(Equal(corev1.ServiceAffinityNone))

		policy := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, resourceKey, policy)).To(Succeed())
		Expect(metav1.IsControlledBy(policy, server)).To(BeTrue())

		Expect(k8sClient.Get(ctx, resourceKey, server)).To(Succeed())
		Expect(server.Status.DesiredRevision).NotTo(BeEmpty())
		Expect(server.Status.AppliedComposition.Revision).To(Equal(server.Status.DesiredRevision))
		Expect(server.Status.AppliedComposition.Collections[0].Skills).To(Equal([]string{"diagnose-pods"}))
		Expect(meta.IsStatusConditionFalse(server.Status.Conditions, ConditionTypeReady)).To(BeTrue())

		deploymentVersion, serverVersion := deployment.ResourceVersion, server.ResourceVersion
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, resourceKey, deployment)).To(Succeed())
		Expect(k8sClient.Get(ctx, resourceKey, server)).To(Succeed())
		Expect(deployment.ResourceVersion).To(Equal(deploymentVersion))
		Expect(server.ResourceVersion).To(Equal(serverVersion))
	})

	It("preserves the applied composition while a collection update is unresolved, then follows its new revision", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, resourceKey, server)).To(Succeed())
		previousRevision := server.Status.DesiredRevision
		serverGeneration := server.Generation

		collection.Spec.Path = "updated"
		Expect(k8sClient.Update(ctx, collection)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, resourceKey, server)).To(Succeed())
		Expect(server.Status.DesiredRevision).To(BeEmpty())
		Expect(server.Status.AppliedComposition.Revision).To(Equal(previousRevision))
		Expect(meta.IsStatusConditionFalse(server.Status.Conditions, "Resolved")).To(BeTrue())

		collection.Status.ObservedGeneration = collection.Generation
		collection.Status.ResolvedContent.Revision = "revision-two"
		collection.Status.Conditions = []metav1.Condition{newCondition(ConditionTypeReady, metav1.ConditionTrue, "Resolved", "Content is ready", collection.Generation)}
		Expect(k8sClient.Status().Update(ctx, collection)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, resourceKey, server)).To(Succeed())
		Expect(server.Generation).To(Equal(serverGeneration))
		Expect(server.Status.DesiredRevision).NotTo(Equal(previousRevision))
		Expect(server.Status.AppliedComposition.Collections[0].Revision).To(Equal("revision-two"))
	})

	It("rejects missing selected names and cross-collection name conflicts without replacing the applied composition", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, resourceKey, server)).To(Succeed())
		previousRevision := server.Status.AppliedComposition.Revision

		server.Spec.Collections[0].Include = []string{"missing"}
		Expect(k8sClient.Update(ctx, server)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, resourceKey, server)).To(Succeed())
		Expect(meta.FindStatusCondition(server.Status.Conditions, "Resolved").Reason).To(Equal("SkillNotFound"))
		Expect(server.Status.AppliedComposition.Revision).To(Equal(previousRevision))

		other := &mcpv1alpha1.MCPSkillCollection{Name: "other", Namespace: server.Namespace, Spec: *collection.Spec.DeepCopy()}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		other.Status = *collection.Status.DeepCopy()
		Expect(k8sClient.Status().Update(ctx, other)).To(Succeed())
		server.Spec.Collections = []mcpv1alpha1.SkillCollectionBinding{
			{Name: collection.Name, Include: []string{"diagnose-pods"}},
			{Name: other.Name, Include: []string{"diagnose-pods"}},
		}
		Expect(k8sClient.Update(ctx, server)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, resourceKey, server)).To(Succeed())
		Expect(meta.FindStatusCondition(server.Status.Conditions, "Resolved").Reason).To(Equal("SkillNameConflict"))
		Expect(server.Status.AppliedComposition.Revision).To(Equal(previousRevision))
	})

	It("distinguishes available old replicas from a completed and verified rollout", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())

		deployment := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, resourceKey, deployment)).To(Succeed())
		deployment.Status = appsv1.DeploymentStatus{
			ObservedGeneration: deployment.Generation,
			Replicas:           2, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1,
		}
		Expect(k8sClient.Status().Update(ctx, deployment)).To(Succeed())

		child := &mcpv1.MCPServer{}
		Expect(k8sClient.Get(ctx, resourceKey, child)).To(Succeed())
		child.Status.ObservedGeneration = child.Generation
		child.Status.ReadyReplicas = 1
		child.Status.Address = &mcpv1.MCPServerAddress{URL: "http://incident-skills.example.svc:8080/mcp"}
		child.Status.Conditions = []metav1.Condition{
			newCondition(ConditionTypeAvailable, metav1.ConditionTrue, ReasonAvailable, "Serving", child.Generation),
			newCondition(ConditionTypeVerified, metav1.ConditionTrue, ReasonVerified, "Verified", child.Generation),
		}
		Expect(k8sClient.Status().Update(ctx, child)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, resourceKey, server)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(server.Status.Conditions, ConditionTypeAvailable)).To(BeTrue())
		Expect(meta.IsStatusConditionFalse(server.Status.Conditions, ConditionTypeReady)).To(BeTrue())
		Expect(server.Status.Address.URL).To(Equal(child.Status.Address.URL))

		Expect(k8sClient.Get(ctx, resourceKey, deployment)).To(Succeed())
		deployment.Status.Replicas = 1
		Expect(k8sClient.Status().Update(ctx, deployment)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, resourceKey, server)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(server.Status.Conditions, ConditionTypeReady)).To(BeTrue())
	})

	It("does not adopt an unrelated resource with the same name", func() {
		service := &corev1.Service{
			Name: server.Name, Namespace: server.Namespace,
			Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: skillServerPort}}},
		}
		Expect(k8sClient.Create(ctx, service)).To(Succeed())

		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).To(HaveOccurred())
		Expect(k8sClient.Get(ctx, resourceKey, service)).To(Succeed())
		Expect(metav1.GetControllerOf(service)).To(BeNil())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, resourceKey, &appsv1.Deployment{}))).To(BeTrue())
		Expect(k8sClient.Get(ctx, resourceKey, server)).To(Succeed())
		Expect(server.Status.AppliedComposition).To(BeNil())
		Expect(meta.IsStatusConditionFalse(server.Status.Conditions, ConditionTypeReady)).To(BeTrue())
	})

	It("rejects names that cannot be used for the same-named Service", func() {
		server.Name = "not.a.service.name"
		server.ResourceVersion = ""
		server.UID = ""
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, server))).To(BeTrue())
	})
})
