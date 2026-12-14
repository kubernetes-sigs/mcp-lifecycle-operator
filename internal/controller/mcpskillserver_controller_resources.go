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
	"fmt"
	"maps"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

const (
	skillServerPort         = 8080
	skillRevisionAnnotation = "mcp.x-k8s.io/skill-composition-revision"
	skillServerFieldManager = "mcpskillserver-controller"
)

type skillServerResources struct {
	deployment *appsv1.Deployment
	service    *corev1.Service
	policy     *networkingv1.NetworkPolicy
	server     *mcpv1.MCPServer
	revision   string
}

func (r *MCPSkillServerReconciler) buildSkillServerResources(ctx context.Context, server *mcpv1alpha1.MCPSkillServer, composition *skillComposition) (*skillServerResources, error) {
	if r.Image == "" {
		return nil, fmt.Errorf("skills-server image is not configured on the operator")
	}

	configuration := skillWorkloadConfiguration(server, r.Image, composition)
	deployment, err := r.Workloads.createDeployment(configuration)
	if err != nil {
		return nil, err
	}
	deployment.Spec.Template.Spec.Volumes = composition.volumes
	deployment.Spec.Template.Spec.Containers[0].VolumeMounts = composition.mounts

	peers := r.Workloads.operatorIngressPeers(ctx, configuration)
	gatewayPeers, err := r.Workloads.gatewayIngressPeers(ctx, configuration)
	if err != nil {
		return nil, err
	}

	resources := &skillServerResources{
		deployment: deployment,
		service:    r.Workloads.createService(configuration, managedWorkloadSelector(configuration.Name)),
		policy:     r.Workloads.createNetworkPolicy(configuration, append(peers, gatewayPeers...)),
		server:     skillMCPServer(server, configuration.Name),
		revision:   skillServerRevision(server, r.Image, composition),
	}
	resources.annotateRevision()

	return resources, nil
}

func skillWorkloadConfiguration(server *mcpv1alpha1.MCPSkillServer, image string, composition *skillComposition) *mcpv1.MCPServer {
	name := server.Spec.MCP.Name
	if name == "" {
		name = server.Name
	}
	arguments := make([]string, 0, 4+len(composition.directories))
	arguments = append(arguments,
		"--listen=:8080",
		"--name="+name,
		"--server-version="+server.Spec.MCP.Version,
		"--instructions="+server.Spec.MCP.Instructions,
	)
	for _, directory := range composition.directories {
		arguments = append(arguments, "--skills-dir="+directory)
	}

	configuration := &mcpv1.MCPServer{
		Name:      server.Name,
		Namespace: server.Namespace,
		Spec: mcpv1.MCPServerSpec{
			Source: mcpv1.Source{
				Type: mcpv1.SourceTypeContainerImage,
				ContainerImage: &mcpv1.ContainerImageSource{
					Ref:              image,
					ImagePullSecrets: composition.pullSecrets,
				},
			},
			Config:  mcpv1.ServerConfig{Port: skillServerPort, Path: DefaultMCPPath, Arguments: arguments},
			Runtime: *server.Spec.Runtime.DeepCopy(),
			Network: server.Spec.Network.DeepCopy(),
			Gateway: server.Spec.Gateway.DeepCopy(),
			MCP:     mcpv1.MCPConfig{Stateless: new(true)},
		},
	}

	if configuration.Spec.Runtime.Health.LivenessProbe == nil {
		configuration.Spec.Runtime.Health.LivenessProbe = skillHTTPProbe("/healthz")
	}
	if configuration.Spec.Runtime.Health.ReadinessProbe == nil {
		configuration.Spec.Runtime.Health.ReadinessProbe = skillHTTPProbe("/readyz")
	}

	return configuration
}

func skillHTTPProbe(path string) *corev1.Probe {
	return &corev1.Probe{
		HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromInt32(skillServerPort)}}
}

func skillMCPServer(server *mcpv1alpha1.MCPSkillServer, name string) *mcpv1.MCPServer {
	return &mcpv1.MCPServer{
		Name:      name,
		Namespace: server.Namespace,
		Spec: mcpv1.MCPServerSpec{
			WorkloadRef: &mcpv1.WorkloadReference{Name: name, Kind: mcpv1.WorkloadKindDeployment},
			ServiceRef:  &mcpv1.ServiceReference{Name: name},
			Config:      mcpv1.ServerConfig{Port: skillServerPort, Path: DefaultMCPPath},
			Gateway:     server.Spec.Gateway.DeepCopy(),
		},
	}
}

func (resources *skillServerResources) objects() []client.Object {
	return []client.Object{resources.policy, resources.service, resources.deployment, resources.server}
}

func (resources *skillServerResources) annotateRevision() {
	for _, object := range resources.objects() {
		object.SetAnnotations(map[string]string{skillRevisionAnnotation: resources.revision})
	}
	resources.deployment.Spec.Template.Annotations = map[string]string{skillRevisionAnnotation: resources.revision}
}

func (r *MCPSkillServerReconciler) applySkillServerResources(ctx context.Context, owner *mcpv1alpha1.MCPSkillServer, resources *skillServerResources) error {
	// Check every name before changing any resource, including the workload.
	for _, object := range resources.objects() {
		if err := r.checkSkillResourceOwnership(ctx, owner, object); err != nil {
			return err
		}
	}

	for _, object := range resources.objects() {
		desired := object.DeepCopyObject().(client.Object)
		_, err := controllerutil.CreateOrUpdate(ctx, r.Client, object, func() error {
			if err := controllerutil.SetControllerReference(owner, object, r.Scheme); err != nil {
				return err
			}

			updateSkillResource(object, desired)
			return nil
		})
		if err != nil {
			return fmt.Errorf("reconciling %T %q: %w", object, object.GetName(), err)
		}
	}
	return nil
}

// Update only managed fields, preserving API-assigned Service fields and metadata.
func updateSkillResource(current, desired client.Object) {
	labels := current.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	maps.Copy(labels, desired.GetLabels())
	current.SetLabels(labels)

	annotations := current.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	maps.Copy(annotations, desired.GetAnnotations())
	current.SetAnnotations(annotations)

	switch object := current.(type) {
	case *appsv1.Deployment:
		wanted := desired.(*appsv1.Deployment)
		configuration := &mcpv1.MCPServer{Name: wanted.Name}
		if deploymentNeedsUpdate(configuration, object, wanted, false) {
			object.Spec.Replicas = wanted.Spec.Replicas
			object.Spec.Strategy = wanted.Spec.Strategy
			object.Spec.Template = wanted.Spec.Template
		}
	case *corev1.Service:
		wanted := desired.(*corev1.Service)
		object.Spec.Selector = wanted.Spec.Selector
		object.Spec.Ports = wanted.Spec.Ports
		object.Spec.SessionAffinity = wanted.Spec.SessionAffinity
		object.Spec.SessionAffinityConfig = nil
	case *networkingv1.NetworkPolicy:
		object.Spec = desired.(*networkingv1.NetworkPolicy).Spec
	case *mcpv1.MCPServer:
		object.Spec = desired.(*mcpv1.MCPServer).Spec
	}
}

func (r *MCPSkillServerReconciler) checkSkillResourceOwnership(ctx context.Context, owner *mcpv1alpha1.MCPSkillServer, desired client.Object) error {
	existing := desired.DeepCopyObject().(client.Object)
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(desired), existing); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(existing, owner) {
		return fmt.Errorf("resource %T %q is not owned by this MCPSkillServer", existing, existing.GetName())
	}
	if !existing.GetDeletionTimestamp().IsZero() {
		return apierrors.NewConflict(schema.GroupResource{Group: mcpv1alpha1.GroupVersion.Group, Resource: "mcpskillservers"}, owner.Name,
			fmt.Errorf("resource %q is being deleted", existing.GetName()))
	}

	return nil
}
