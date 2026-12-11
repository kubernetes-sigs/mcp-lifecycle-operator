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
	"strings"
	"testing"
)

func TestTransformManagerImage(t *testing.T) {
	input := []byte(`apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: sample.example.test
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: mcp-lifecycle-operator-controller-manager
  namespace: mcp-lifecycle-operator-system
spec:
  template:
    spec:
      containers:
      - name: manager
        image: controller:latest
      - name: sidecar
        image: sidecar:v1
`)
	got, err := transformManagerImage(input, "example.com/operator:upgrade-unique")
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	if !strings.Contains(text, "image: example.com/operator:upgrade-unique") || !strings.Contains(text, "image: sidecar:v1") || !strings.Contains(text, "kind: CustomResourceDefinition") {
		t.Fatalf("rendered manifests lost resources or image transform: %s", text)
	}
	if _, err := transformManagerImage([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n"), "image:v1"); err == nil {
		t.Fatal("missing operator Deployment was accepted")
	}
}
