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

package v1alpha1

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var _ = Describe("Skill API validation", func() {
	DescribeTable("collection sources and paths", func(source map[string]any, path string, valid bool) {
		collection := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": GroupVersion.String(),
			"kind":       "MCPSkillCollection",
			"metadata": map[string]any{
				"generateName": "skill-collection-",
				"namespace":    "default",
			},
			"spec": map[string]any{"source": source, "path": path},
		}}
		err := k8sClient.Create(ctx, collection)
		if valid {
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, collection)).To(Succeed()) })
		} else {
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected invalid collection, got %v", err)
		}
	},
		Entry("accepts tagged images", skillImageSource("quay.io/example/skills:v1"), "skills", true),
		Entry("accepts digest-pinned images", skillImageSource("quay.io/example/skills@sha256:"+strings.Repeat("a", 64)), ".", true),
		Entry("accepts registry ports and nested paths", skillImageSource("localhost:5000/example/skills:v1"), "share/project/skills", true),
		Entry("requires the selected source branch", map[string]any{"type": "OCIImage"}, ".", false),
		Entry("rejects unsupported source types", map[string]any{"type": "ConfigMap"}, ".", false),
		Entry("requires a tag or digest", skillImageSource("quay.io/example/skills"), ".", false),
		Entry("rejects absolute paths", skillImageSource("quay.io/example/skills:v1"), "/skills", false),
		Entry("rejects parent traversal", skillImageSource("quay.io/example/skills:v1"), "skills/../other", false),
		Entry("rejects backslash paths", skillImageSource("quay.io/example/skills:v1"), `skills\othere`, false),
	)

	It("defaults the collection path without requiring a server", func() {
		collection := &MCPSkillCollection{
			GenerateName: "skill-collection-", Namespace: "default",
			Spec: MCPSkillCollectionSpec{Source: SkillCollectionSource{
				Type:     SkillCollectionSourceOCIImage,
				OCIImage: &SkillCollectionOCIImageSource{Ref: "quay.io/example/skills:v1"},
			}},
		}
		Expect(k8sClient.Create(ctx, collection)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, collection)).To(Succeed()) })
		Expect(collection.Spec.Path).To(Equal("."))
	})

	DescribeTable("server collection selection", func(bindings []any, valid bool) {
		server := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": GroupVersion.String(),
			"kind":       "MCPSkillServer",
			"metadata": map[string]any{
				"generateName": "skill-server-",
				"namespace":    "default",
			},
			"spec": map[string]any{"collections": bindings},
		}}
		err := k8sClient.Create(ctx, server)
		if valid {
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, server)).To(Succeed()) })
		} else {
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected invalid server, got %v", err)
		}
	},
		Entry("allows whole collections", []any{map[string]any{"name": "kubernetes"}}, true),
		Entry("allows selected skills", []any{map[string]any{"name": "kubernetes", "include": []any{"diagnose-pods"}}}, true),
		Entry("requires at least one collection", []any{}, false),
		Entry("rejects duplicate references", []any{map[string]any{"name": "kubernetes"}, map[string]any{"name": "kubernetes"}}, false),
		Entry("rejects invalid reference names", []any{map[string]any{"name": "Invalid_Name"}}, false),
		Entry("rejects explicitly empty selections", []any{map[string]any{"name": "kubernetes", "include": []any{}}}, false),
		Entry("rejects empty skill names", []any{map[string]any{"name": "kubernetes", "include": []any{""}}}, false),
		Entry("rejects duplicate selected skills", []any{map[string]any{"name": "kubernetes", "include": []any{"diagnose-pods", "diagnose-pods"}}}, false),
	)
})

func skillImageSource(ref string) map[string]any {
	return map[string]any{"type": "OCIImage", "ociImage": map[string]any{"ref": ref}}
}
