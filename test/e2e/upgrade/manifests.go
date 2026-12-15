//go:build e2e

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

package upgrade

import (
	"bytes"
	"fmt"
	"io"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

// transformManagerImage changes the rendered manager Deployment without editing
// config/default or requiring kubectl's local scheme to know every CRD kind.
func transformManagerImage(manifests []byte, image string) ([]byte, error) {
	decoder := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifests), 4096)
	var output bytes.Buffer
	found := false
	for {
		object := map[string]any{}
		if err := decoder.Decode(&object); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("decode rendered manifest: %w", err)
		}
		if len(object) == 0 {
			continue
		}
		u := &unstructured.Unstructured{Object: object}
		if u.GetKind() == "Deployment" && u.GetName() == operatorDeployment && u.GetNamespace() == operatorNamespace {
			containers, ok, err := unstructured.NestedSlice(object, "spec", "template", "spec", "containers")
			if err != nil || !ok {
				return nil, fmt.Errorf("manager Deployment has no containers: %v", err)
			}
			managerFound := false
			for _, item := range containers {
				container, ok := item.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("invalid Deployment container: %T", item)
				}
				if container["name"] == operatorContainer {
					container["image"] = image
					managerFound = true
				}
			}
			if !managerFound {
				return nil, fmt.Errorf("manager container not found in rendered Deployment")
			}
			if err := unstructured.SetNestedSlice(object, containers, "spec", "template", "spec", "containers"); err != nil {
				return nil, err
			}
			found = true
		}
		encoded, err := yaml.Marshal(object)
		if err != nil {
			return nil, fmt.Errorf("encode rendered manifest: %w", err)
		}
		output.WriteString("---\n")
		output.Write(encoded)
	}
	if !found {
		return nil, fmt.Errorf("manager Deployment %s/%s not found in rendered manifests", operatorNamespace, operatorDeployment)
	}
	return output.Bytes(), nil
}
