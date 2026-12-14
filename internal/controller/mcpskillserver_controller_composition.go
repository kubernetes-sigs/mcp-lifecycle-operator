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
	"path"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

type skillComposition struct {
	collections []mcpv1alpha1.MCPSkillCollection
	applied     []mcpv1alpha1.AppliedSkillCollection
	volumes     []corev1.Volume
	mounts      []corev1.VolumeMount
	directories []string
	pullSecrets []corev1.LocalObjectReference
}

type skillCollectionSelection struct {
	collection *mcpv1alpha1.MCPSkillCollection
	skills     []mcpv1alpha1.SkillInventoryEntry
}

type skillCompositionError struct {
	reason           string
	message          string
	invalidReference bool
}

func (e *skillCompositionError) Error() string { return e.message }

// composeSkillServer selects published inventory and plans its workload mounts.
// Collection controllers have already fetched and validated the source content.
func (r *MCPSkillServerReconciler) composeSkillServer(ctx context.Context, server *mcpv1alpha1.MCPSkillServer) (*skillComposition, error) {
	collections, err := r.readPublishedCollections(ctx, server)
	if err != nil {
		return nil, err
	}

	selections, err := selectPublishedSkills(server.Spec.Collections, collections)
	if err != nil {
		return nil, err
	}

	if err := checkSkillNameConflicts(selections); err != nil {
		return nil, err
	}

	return assembleSkillComposition(selections), nil
}

func (r *MCPSkillServerReconciler) readPublishedCollections(ctx context.Context, server *mcpv1alpha1.MCPSkillServer) (map[string]*mcpv1alpha1.MCPSkillCollection, error) {
	collections := make(map[string]*mcpv1alpha1.MCPSkillCollection, len(server.Spec.Collections))

	for _, binding := range server.Spec.Collections {
		collection, err := r.readPublishedCollection(ctx, server.Namespace, binding.Name)
		if err != nil {
			return nil, err
		}

		collections[binding.Name] = collection
	}

	return collections, nil
}

func (r *MCPSkillServerReconciler) readPublishedCollection(ctx context.Context, namespace, name string) (*mcpv1alpha1.MCPSkillCollection, error) {
	collection := &mcpv1alpha1.MCPSkillCollection{}
	key := client.ObjectKey{Namespace: namespace, Name: name}

	if err := r.APIReader.Get(ctx, key, collection); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, &skillCompositionError{
				reason:           "CollectionNotFound",
				message:          fmt.Sprintf("Collection %q does not exist", name),
				invalidReference: true,
			}
		}

		return nil, err
	}

	if !collectionHasCurrentContent(collection) {
		return nil, &skillCompositionError{
			reason:  "CollectionNotReady",
			message: fmt.Sprintf("Collection %q has not resolved its current generation", name),
		}
	}

	if collection.Status.ResolvedContent.OCIImage == nil || collection.Spec.Source.OCIImage == nil {
		return nil, &skillCompositionError{
			reason:  "UnsupportedSource",
			message: fmt.Sprintf("Collection %q has no resolved OCI image", name),
		}
	}

	return collection, nil
}

func collectionHasCurrentContent(collection *mcpv1alpha1.MCPSkillCollection) bool {
	if !collection.DeletionTimestamp.IsZero() {
		return false
	}

	if collection.Status.ObservedGeneration != collection.Generation || collection.Status.ResolvedContent == nil {
		return false
	}

	ready := meta.FindStatusCondition(collection.Status.Conditions, ConditionTypeReady)
	return ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == collection.Generation
}

func selectPublishedSkills(bindings []mcpv1alpha1.SkillCollectionBinding, collections map[string]*mcpv1alpha1.MCPSkillCollection) ([]skillCollectionSelection, error) {
	selections := make([]skillCollectionSelection, 0, len(bindings))

	for _, binding := range bindings {
		collection := collections[binding.Name]
		skills, err := selectCollectionSkills(collection, binding.Include)
		if err != nil {
			return nil, err
		}

		selections = append(selections, skillCollectionSelection{collection: collection, skills: skills})
	}

	// Collection bindings are a map in the API. Their order must not affect mounts or revisions.
	slices.SortFunc(selections, func(a, b skillCollectionSelection) int {
		return strings.Compare(a.collection.Name, b.collection.Name)
	})

	return selections, nil
}

func checkSkillNameConflicts(selections []skillCollectionSelection) error {
	owners := map[string]string{}

	for _, selection := range selections {
		for _, skill := range selection.skills {
			if previous, exists := owners[skill.Name]; exists {
				return &skillCompositionError{
					reason:  "SkillNameConflict",
					message: fmt.Sprintf("Skill %q is selected from both %q and %q", skill.Name, previous, selection.collection.Name),
				}
			}

			owners[skill.Name] = selection.collection.Name
		}
	}

	return nil
}

func assembleSkillComposition(selections []skillCollectionSelection) *skillComposition {
	composition := &skillComposition{}
	secretNames := map[string]bool{}

	for index, selection := range selections {
		composition.addCollection(selection, index)

		for _, secret := range selection.collection.Spec.Source.OCIImage.ImagePullSecrets {
			secretNames[secret.Name] = true
		}
	}

	for name := range secretNames {
		composition.pullSecrets = append(composition.pullSecrets, corev1.LocalObjectReference{Name: name})
	}

	slices.SortFunc(composition.pullSecrets, func(a, b corev1.LocalObjectReference) int {
		return strings.Compare(a.Name, b.Name)
	})

	return composition
}

func selectCollectionSkills(collection *mcpv1alpha1.MCPSkillCollection, include []string) ([]mcpv1alpha1.SkillInventoryEntry, error) {
	inventory := collection.Status.ResolvedContent.Skills
	selected := slices.Clone(inventory)

	if len(include) > 0 {
		byName := make(map[string]mcpv1alpha1.SkillInventoryEntry, len(inventory))
		for _, skill := range inventory {
			byName[skill.Name] = skill
		}

		selected = make([]mcpv1alpha1.SkillInventoryEntry, 0, len(include))
		for _, name := range include {
			skill, exists := byName[name]
			if !exists {
				return nil, &skillCompositionError{
					reason:  "SkillNotFound",
					message: fmt.Sprintf("Collection %q does not contain skill %q", collection.Name, name),
				}
			}

			selected = append(selected, skill)
		}
	}

	slices.SortFunc(selected, func(a, b mcpv1alpha1.SkillInventoryEntry) int {
		return strings.Compare(a.Name, b.Name)
	})

	return selected, nil
}

func (c *skillComposition) addCollection(selection skillCollectionSelection, index int) {
	collection := selection.collection
	volumeName := fmt.Sprintf("collection-%d", index)
	root := path.Join("/skills", volumeName)

	volume := corev1.Volume{
		Name: volumeName,
		Image: &corev1.ImageVolumeSource{
			Reference:  collection.Status.ResolvedContent.OCIImage.Ref,
			PullPolicy: corev1.PullIfNotPresent,
		},
	}

	applied := mcpv1alpha1.AppliedSkillCollection{
		Name:     collection.Name,
		Revision: collection.Status.ResolvedContent.Revision,
		Skills:   []string{},
	}

	for skillIndex, skill := range selection.skills {
		c.mounts = append(c.mounts, corev1.VolumeMount{
			Name:      volumeName,
			MountPath: path.Join(root, fmt.Sprintf("skill-%d", skillIndex)),
			SubPath:   path.Join(collection.Spec.Path, skill.Path),
			ReadOnly:  true,
		})

		applied.Skills = append(applied.Skills, skill.Name)
	}

	// Empty collections still supply an existing, empty root to the loader.
	if len(selection.skills) == 0 {
		volume.VolumeSource = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
		c.mounts = append(c.mounts, corev1.VolumeMount{Name: volumeName, MountPath: root, ReadOnly: true})
	}

	c.volumes = append(c.volumes, volume)
	c.directories = append(c.directories, root)
	c.collections = append(c.collections, *collection)
	c.applied = append(c.applied, applied)
}
