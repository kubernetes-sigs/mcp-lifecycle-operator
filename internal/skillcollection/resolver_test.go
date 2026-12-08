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

package skillcollection

import (
	"archive/tar"
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

func TestResolveOCICollection(t *testing.T) {
	content, err := os.ReadFile("../skills/testdata/collection/directory-name/SKILL.md")
	require.NoError(t, err)

	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	require.NoError(t, writer.WriteHeader(&tar.Header{
		Name: "content/directory-name/SKILL.md", Size: int64(len(content)), Mode: 0o600,
	}))
	_, err = writer.Write(content)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(archive.Bytes())), nil
	})
	require.NoError(t, err)
	image, err := mutate.AppendLayers(empty.Image, layer)
	require.NoError(t, err)
	registryHandler := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	requests := make(chan string, 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method + " " + r.URL.Path
		registryHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	tag, err := name.NewTag(strings.TrimPrefix(server.URL, "http://") + "/skills:latest")
	require.NoError(t, err)
	require.NoError(t, remote.Write(tag, image, remote.WithContext(t.Context())))
	for len(requests) > 0 {
		<-requests
	}

	resolved, err := (OCIResolver{}).Resolve(t.Context(), ResolveRequest{
		Spec: mcpv1alpha1.MCPSkillCollectionSpec{
			Path: "content",
			Source: mcpv1alpha1.SkillCollectionSource{
				Type:     mcpv1alpha1.SkillCollectionSourceOCIImage,
				OCIImage: &mcpv1alpha1.SkillCollectionOCIImageSource{Ref: tag.Name()},
			},
		},
	})
	require.NoError(t, err)

	digest, err := image.Digest()
	require.NoError(t, err)
	assert.Equal(t, tag.Context().Digest(digest.String()).Name(), resolved.OCIImage.Ref)
	assert.NotEmpty(t, resolved.Revision)
	assert.Empty(t, resolved.Skills, "content inspection belongs to the Job")
	var recorded []string
	for len(requests) > 0 {
		recorded = append(recorded, <-requests)
	}
	assert.Contains(t, recorded, "HEAD /v2/skills/manifests/latest")
	for _, request := range recorded {
		assert.NotContains(t, request, "/blobs/")
		assert.NotEqual(t, "GET /v2/skills/manifests/latest", request)
	}
}
