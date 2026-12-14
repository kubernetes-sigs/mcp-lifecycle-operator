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
	"io"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/skillcollection"
)

type fakeCollectionResolver struct {
	result *mcpv1alpha1.ResolvedSkillCollection
	err    error
	calls  int
}

func (r *fakeCollectionResolver) Resolve(context.Context, skillcollection.ResolveRequest) (*mcpv1alpha1.ResolvedSkillCollection, error) {
	r.calls++
	return r.result, r.err
}

var _ = Describe("MCPSkillCollection Controller", func() {
	var collection *mcpv1alpha1.MCPSkillCollection
	var reconciler *MCPSkillCollectionReconciler
	var resolver *fakeCollectionResolver
	var request ctrl.Request
	var logError error
	var logOutput string

	BeforeEach(func() {
		namespace := &corev1.Namespace{GenerateName: "skill-collection-"}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, namespace)).To(Succeed()) })

		collection = &mcpv1alpha1.MCPSkillCollection{
			Name: "example", Namespace: namespace.Name,
			Spec: mcpv1alpha1.MCPSkillCollectionSpec{
				Source: mcpv1alpha1.SkillCollectionSource{
					Type:     mcpv1alpha1.SkillCollectionSourceOCIImage,
					OCIImage: &mcpv1alpha1.SkillCollectionOCIImageSource{Ref: "quay.io/example/skills:latest"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, collection)).To(Succeed())
		request = ctrl.Request{NamespacedName: client.ObjectKeyFromObject(collection)}
		resolver = &fakeCollectionResolver{result: skillcollection.ResolvedImage("quay.io/example/skills@sha256:"+strings.Repeat("a", 64), ".")}
		logError = nil
		logOutput = `[{"name":"diagnose-pods","path":"directory-name","description":"Pod troubleshooting"}]`
		reconciler = &MCPSkillCollectionReconciler{
			Client: k8sClient, APIReader: k8sClient, Resolver: resolver, IndexerImage: "quay.io/example/indexer:v1",
			ReadInspectionLogs: func(context.Context, *corev1.Pod) (io.ReadCloser, error) {
				if logError != nil {
					return nil, logError
				}
				return io.NopCloser(strings.NewReader(logOutput)), nil
			},
		}
	})

	It("resolves once per generation and clears previous content on failure", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		jobs, err := reconciler.collectionInspectionJobs(ctx, collection)
		Expect(err).NotTo(HaveOccurred())
		Expect(jobs).To(HaveLen(1))
		Expect(jobs[0].Spec.Template.Spec.Volumes[0].Image.Reference).To(Equal(resolver.result.OCIImage.Ref))
		Expect(jobs[0].Spec.Template.Spec.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
		completeCollectionInspection(&jobs[0], corev1.PodSucceeded, 0)
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, request.NamespacedName, collection)).To(Succeed())
		Expect(collection.Status.ObservedGeneration).To(Equal(collection.Generation))
		Expect(collection.Status.ResolvedContent.Revision).To(Equal(resolver.result.Revision))
		Expect(collection.Status.ResolvedContent.Skills).To(HaveLen(1))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&jobs[0]), &batchv1.Job{})).To(Satisfy(apierrors.IsNotFound))
		Expect(meta.IsStatusConditionTrue(collection.Status.Conditions, ConditionTypeReady)).To(BeTrue())
		version := collection.ResourceVersion

		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(resolver.calls).To(Equal(1))
		jobs, err = reconciler.collectionInspectionJobs(ctx, collection)
		Expect(err).NotTo(HaveOccurred())
		Expect(jobs).To(BeEmpty())
		Expect(k8sClient.Get(ctx, request.NamespacedName, collection)).To(Succeed())
		Expect(collection.ResourceVersion).To(Equal(version))

		collection.Spec.Path = "updated"
		Expect(k8sClient.Update(ctx, collection)).To(Succeed())
		resolver.result = nil
		resolver.err = skillcollection.ErrInvalidContent
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, request.NamespacedName, collection)).To(Succeed())
		Expect(collection.Status.ResolvedContent).To(BeNil())
		Expect(collection.Status.ObservedGeneration).To(Equal(collection.Generation))
		Expect(meta.IsStatusConditionTrue(collection.Status.Conditions, ConditionTypeAccepted)).To(BeTrue())
		Expect(meta.IsStatusConditionFalse(collection.Status.Conditions, ConditionTypeReady)).To(BeTrue())
	})

	It("recovers when a missing pull Secret becomes available", func() {
		collection.Spec.Source.OCIImage.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "private"}}
		Expect(k8sClient.Update(ctx, collection)).To(Succeed())
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(resolver.calls).To(BeZero())
		Expect(k8sClient.Get(ctx, request.NamespacedName, collection)).To(Succeed())
		Expect(meta.IsStatusConditionFalse(collection.Status.Conditions, ConditionTypeAccepted)).To(BeTrue())

		secret := &corev1.Secret{
			Name: "private", Namespace: collection.Namespace,
			Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{}}`)},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(resolver.calls).To(Equal(1))
		jobs, err := reconciler.collectionInspectionJobs(ctx, collection)
		Expect(err).NotTo(HaveOccurred())
		Expect(jobs).To(HaveLen(1))
		completeCollectionInspection(&jobs[0], corev1.PodSucceeded, 0)
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, request.NamespacedName, collection)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(collection.Status.Conditions, ConditionTypeReady)).To(BeTrue())
	})

	It("rejects status computed for an older generation", func() {
		observed := collection.DeepCopy()
		collection.Spec.Path = "new-generation"
		Expect(k8sClient.Update(ctx, collection)).To(Succeed())

		status := collectionStatus(observed.Generation, resolver.result)
		err := reconciler.applyCollectionStatus(ctx, observed, status)
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		Expect(k8sClient.Get(ctx, request.NamespacedName, collection)).To(Succeed())
		Expect(collection.Status.ResolvedContent).To(BeNil())
	})

	It("resumes the pinned Job after a restart and preserves results when reading logs fails", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		jobs, err := reconciler.collectionInspectionJobs(ctx, collection)
		Expect(err).NotTo(HaveOccurred())
		Expect(jobs).To(HaveLen(1))
		pinnedRef := resolver.result.OCIImage.Ref
		resolver.result = skillcollection.ResolvedImage("quay.io/example/skills@sha256:"+strings.Repeat("b", 64), ".")
		completeCollectionInspection(&jobs[0], corev1.PodSucceeded, 0)

		logError = errors.New("temporary log read failure")
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).To(MatchError(logError))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&jobs[0]), &batchv1.Job{})).To(Succeed())
		Expect(k8sClient.Get(ctx, request.NamespacedName, collection)).To(Succeed())
		Expect(collection.Status.ResolvedContent).To(BeNil())

		restarted := *reconciler
		logError = nil
		_, err = restarted.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(resolver.calls).To(Equal(1))
		Expect(k8sClient.Get(ctx, request.NamespacedName, collection)).To(Succeed())
		Expect(collection.Status.ResolvedContent.OCIImage.Ref).To(Equal(pinnedRef))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&jobs[0]), &batchv1.Job{})).To(Satisfy(apierrors.IsNotFound))

		// Simulate a restart after status persistence but before Job deletion.
		leftover, err := reconciler.createInspectionJob(ctx, collection, collection.Status.ResolvedContent)
		Expect(err).NotTo(HaveOccurred())
		_, err = restarted.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(resolver.calls).To(Equal(1))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(leftover), &batchv1.Job{})).To(Satisfy(apierrors.IsNotFound))
	})

	It("replaces a superseded generation's Job", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		jobs, err := reconciler.collectionInspectionJobs(ctx, collection)
		Expect(err).NotTo(HaveOccurred())
		Expect(jobs).To(HaveLen(1))
		oldJob := jobs[0]
		Expect(k8sClient.Get(ctx, request.NamespacedName, collection)).To(Succeed())
		collection.Spec.Path = "updated"
		Expect(k8sClient.Update(ctx, collection)).To(Succeed())
		resolver.result = skillcollection.ResolvedImage(resolver.result.OCIImage.Ref, "updated")
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&oldJob), &batchv1.Job{})).To(Satisfy(apierrors.IsNotFound))
		jobs, err = reconciler.collectionInspectionJobs(ctx, collection)
		Expect(err).NotTo(HaveOccurred())
		Expect(jobs).To(HaveLen(1))
		Expect(jobs[0].UID).NotTo(Equal(oldJob.UID))
		Expect(jobs[0].Spec.Template.Spec.Containers[0].Args).To(ContainElement("--collection-path=updated"))
	})

	It("does not recreate Jobs for invalid content in the same generation", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		jobs, err := reconciler.collectionInspectionJobs(ctx, collection)
		Expect(err).NotTo(HaveOccurred())
		Expect(jobs).To(HaveLen(1))
		completeCollectionInspection(&jobs[0], corev1.PodFailed, skillcollection.InvalidContentExitCode)
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, request.NamespacedName, collection)).To(Succeed())
		Expect(meta.FindStatusCondition(collection.Status.Conditions, ConditionTypeReady).Reason).To(Equal(skillReasonInvalidContent))
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		Expect(resolver.calls).To(Equal(1))
		jobs, err = reconciler.collectionInspectionJobs(ctx, collection)
		Expect(err).NotTo(HaveOccurred())
		Expect(jobs).To(BeEmpty())
	})

	It("retains completed Jobs when their output exceeds the transport limit", func() {
		_, err := reconciler.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		jobs, err := reconciler.collectionInspectionJobs(ctx, collection)
		Expect(err).NotTo(HaveOccurred())
		Expect(jobs).To(HaveLen(1))
		completeCollectionInspection(&jobs[0], corev1.PodSucceeded, 0)
		logOutput = strings.Repeat(" ", skillcollection.MaxInventoryBytes+1)
		_, err = reconciler.Reconcile(ctx, request)
		Expect(err).To(MatchError(ContainSubstring("inspection result exceeds")))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&jobs[0]), &batchv1.Job{})).To(Succeed())
	})
})

func completeCollectionInspection(job *batchv1.Job, phase corev1.PodPhase, exitCode int32) {
	pod := &corev1.Pod{
		GenerateName: job.Name + "-", Namespace: job.Namespace,
		Labels: map[string]string{batchv1.ControllerUidLabel: string(job.UID)},
		Spec:   *job.Spec.Template.Spec.DeepCopy(),
	}
	Expect(controllerutil.SetControllerReference(job, pod, k8sClient.Scheme())).To(Succeed())
	Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	now := metav1.Now()
	pod.Status.Phase = phase
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: inspectionContainer, Image: pod.Spec.Containers[0].Image,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: exitCode, Message: "inspection finished", StartedAt: now, FinishedAt: now,
		}},
	}}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	condition := batchv1.JobComplete
	job.Status.StartTime = &now
	if phase == corev1.PodSucceeded {
		job.Status.Succeeded = 1
		job.Status.CompletionTime = &now
		job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue})
	} else {
		condition = batchv1.JobFailed
		job.Status.Failed = 1
		job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue})
	}
	job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{Type: condition, Status: corev1.ConditionTrue})
	Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
}
