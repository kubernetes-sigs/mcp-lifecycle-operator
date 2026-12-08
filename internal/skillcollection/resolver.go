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

// Package skillcollection resolves image metadata and indexes mounted skill content.
package skillcollection

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"path"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	corev1 "k8s.io/api/core/v1"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

const (
	resolutionTimeout = 2 * time.Minute
	// Include the interpretation version and path when identifying a revision.
	revisionFormat = "skill-collection-v1\x00%s\x00%s"
	digestFormat   = "sha256:%x"
)

var (
	// ErrInvalidContent identifies deterministic failures requiring a source change.
	ErrInvalidContent = errors.New("invalid collection content")
	// ErrInvalidCredentials identifies unusable registry credential Secrets.
	ErrInvalidCredentials = errors.New("invalid registry credentials")
)

// ResolveRequest contains the source and namespace-local Secrets read by the controller.
type ResolveRequest struct {
	Spec        mcpv1alpha1.MCPSkillCollectionSpec
	PullSecrets []corev1.Secret
}

// Resolver pins an image without downloading its filesystem. Content validation
// is performed separately by an inspection Job.
type Resolver interface {
	Resolve(context.Context, ResolveRequest) (*mcpv1alpha1.ResolvedSkillCollection, error)
}

// OCIResolver resolves image references using registry manifest headers only.
type OCIResolver struct{}

// Retryable distinguishes transient source failures from errors requiring changed
// content or credentials. Registry authentication failures retry on Secret events.
func Retryable(err error) bool {
	if errors.Is(err, ErrInvalidContent) || errors.Is(err, ErrInvalidCredentials) {
		return false
	}
	if registryErr, ok := errors.AsType[*transport.Error](err); ok {
		return registryErr.StatusCode < http.StatusBadRequest ||
			registryErr.StatusCode >= http.StatusInternalServerError ||
			registryErr.StatusCode == http.StatusRequestTimeout ||
			registryErr.StatusCode == http.StatusTooManyRequests
	}
	return true
}

// Resolve pins a single image manifest without fetching manifests or layers.
func (OCIResolver) Resolve(ctx context.Context, request ResolveRequest) (*mcpv1alpha1.ResolvedSkillCollection, error) {
	ctx, cancel := context.WithTimeout(ctx, resolutionTimeout)
	defer cancel()

	if request.Spec.Source.Type != mcpv1alpha1.SkillCollectionSourceOCIImage || request.Spec.Source.OCIImage == nil {
		return nil, fmt.Errorf("%w: unsupported source type %q", ErrInvalidContent, request.Spec.Source.Type)
	}
	ref, err := name.ParseReference(request.Spec.Source.OCIImage.Ref, name.StrictValidation)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidContent, err)
	}
	credentials, err := pullCredentials(ctx, request.PullSecrets)
	if err != nil {
		return nil, err
	}
	descriptor, err := remote.Head(ref, remote.WithContext(ctx), remote.WithAuthFromKeychain(credentials))
	if err != nil {
		return nil, fmt.Errorf("resolve image: %w", err)
	}
	// A single manifest guarantees inspection and later mounts use the same
	// filesystem, independent of the controller's or workload's architecture.
	if descriptor.MediaType.IsIndex() {
		return nil, fmt.Errorf("%w: image indexes are not supported; reference a single image manifest", ErrInvalidContent)
	}
	immutableRef := ref.Context().Digest(descriptor.Digest.String()).Name()
	return ResolvedImage(immutableRef, request.Spec.Path), nil
}

// ResolvedImage identifies a pinned source and the versioned interpretation of
// its collection path. The inventory is populated only after inspection succeeds.
func ResolvedImage(ref, directory string) *mcpv1alpha1.ResolvedSkillCollection {
	if directory == "" {
		directory = "."
	}
	return &mcpv1alpha1.ResolvedSkillCollection{
		Revision: fmt.Sprintf(digestFormat, sha256.Sum256(fmt.Appendf(nil, revisionFormat, ref, path.Clean(directory)))),
		OCIImage: &mcpv1alpha1.ResolvedSkillCollectionOCIImage{Ref: ref},
	}
}
