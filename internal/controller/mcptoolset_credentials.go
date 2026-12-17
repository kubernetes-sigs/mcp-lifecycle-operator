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
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

// Only administrators of the gateway namespace can authorize a credential.
const backendCredentialsAnnotation = "mcp.x-k8s.io/code-mode-backend-credentials"

type backendCredentialBinding struct {
	Namespace  string    `json:"namespace"`
	Toolset    string    `json:"toolset"`
	ToolsetUID types.UID `json:"toolsetUID"`
	Server     string    `json:"server"`
	ServerUID  types.UID `json:"serverUID"`
	URL        string    `json:"url"`
	codemode.BackendCredential
}

func backendCredentialBindings(annotation string) ([]backendCredentialBinding, error) {
	if annotation == "" {
		return nil, nil
	}
	decoder := json.NewDecoder(strings.NewReader(annotation))
	decoder.DisallowUnknownFields()
	var bindings []backendCredentialBinding
	if err := decoder.Decode(&bindings); err != nil || bindings == nil {
		return nil, fmt.Errorf("%s must be a JSON array of credential bindings", backendCredentialsAnnotation)
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s must contain a single JSON array", backendCredentialsAnnotation)
	}
	for i, binding := range bindings {
		if binding.Namespace == "" || binding.Toolset == "" || binding.ToolsetUID == "" ||
			binding.Server == "" || binding.ServerUID == "" || binding.URL == "" {
			return nil, fmt.Errorf("backend credential binding %d must specify its namespace, toolset, server, UIDs and URL", i+1)
		}
		if err := binding.Validate(); err != nil {
			return nil, fmt.Errorf("invalid backend credential binding %d: %w", i+1, err)
		}
	}
	return bindings, nil
}

func (r *MCPToolsetReconciler) bindBackendCredentials(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, endpoints []codemode.Endpoint, annotation string,
) error {
	bindings, err := backendCredentialBindings(annotation)
	if err != nil {
		return err
	}
	for _, binding := range bindings {
		if binding.Namespace != toolset.Namespace || binding.Toolset != toolset.Name ||
			!slices.Contains(toolset.Spec.Servers, binding.Server) {
			continue
		}
		if binding.ToolsetUID != toolset.UID {
			return errors.New("backend credential binding does not match the current MCPToolset UID")
		}
		index := slices.IndexFunc(endpoints, func(ep codemode.Endpoint) bool { return ep.Server == binding.Server })
		if index < 0 || endpoints[index].URL != binding.URL {
			return fmt.Errorf("backend credential binding for MCPServer %q does not match its verified endpoint", binding.Server)
		}
		if endpoints[index].Credential != nil {
			return fmt.Errorf("more than one credential binding for MCPServer %q", binding.Server)
		}
		var server mcpv1.MCPServer
		key := client.ObjectKey{Namespace: toolset.Namespace, Name: binding.Server}
		if err := r.APIReader.Get(ctx, key, &server); err != nil {
			return fmt.Errorf("verifying MCPServer %q for its credential binding: %w", binding.Server, err)
		}
		verified := meta.FindStatusCondition(server.Status.Conditions, ConditionTypeVerified)
		if !server.DeletionTimestamp.IsZero() || server.UID != binding.ServerUID || server.Status.VerifiedEndpointURL != binding.URL ||
			verified == nil || verified.Status != metav1.ConditionTrue || verified.ObservedGeneration != server.Generation {
			return fmt.Errorf("backend credential binding does not match the current MCPServer %q", binding.Server)
		}
		endpoints[index].Credential = &binding.BackendCredential
	}
	return nil
}

func equalBackendCredential(a, b *codemode.BackendCredential) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
