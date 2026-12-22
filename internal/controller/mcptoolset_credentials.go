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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
		if binding.Namespace == "" || binding.Toolset == "" {
			return nil, fmt.Errorf("backend credential binding %d must specify its namespace and toolset", i+1)
		}
	}
	return bindings, nil
}

var (
	errRetryBackendCredentialLookup     = errors.New("retry backend credential lookup")
	errBackendCredentialRevisionChanged = errors.New("backend credential revision changed")
)

func (r *MCPToolsetReconciler) bindBackendCredentials(
	ctx context.Context, toolset *mcpv1alpha1.MCPToolset, endpoints []codemode.Endpoint,
	unresolved []UnresolvedServer, identities map[string]backendIdentity, annotation string,
) error {
	bindings, err := backendCredentialBindings(annotation)
	if err != nil {
		return err
	}
	var retryErr error
	for i, binding := range bindings {
		if binding.Namespace != toolset.Namespace || binding.Toolset != toolset.Name {
			continue
		}
		if binding.Server == "" || binding.ToolsetUID == "" || binding.ServerUID == "" || binding.URL == "" {
			return fmt.Errorf("backend credential binding %d must specify its server, UIDs and URL", i+1)
		}
		if !slices.Contains(toolset.Spec.Servers, binding.Server) {
			continue
		}
		if err := binding.Validate(); err != nil {
			return fmt.Errorf("invalid backend credential binding %d: %w", i+1, err)
		}
		if binding.ToolsetUID != toolset.UID {
			return errors.New("backend credential binding does not match the current MCPToolset UID")
		}

		identity := identities[binding.Server]
		if identity.UID != binding.ServerUID {
			return fmt.Errorf("backend credential binding does not match the current MCPServer %q", binding.Server)
		}
		index := slices.IndexFunc(endpoints, func(ep codemode.Endpoint) bool { return ep.Server == binding.Server })
		outage := slices.IndexFunc(unresolved, func(server UnresolvedServer) bool {
			return server.Server == binding.Server && server.Reason == ResolveReasonNotReady
		})
		if (index < 0 && outage < 0) || (index >= 0 && endpoints[index].URL != binding.URL) {
			return fmt.Errorf("backend credential binding for MCPServer %q does not match its verified endpoint", binding.Server)
		}
		if (index >= 0 && endpoints[index].Credential != nil) || (outage >= 0 && unresolved[outage].credential != nil) {
			return fmt.Errorf("more than one credential binding for MCPServer %q", binding.Server)
		}
		if err := r.verifyBackendCredentialRevision(ctx, toolset.Namespace, binding, identity, outage >= 0); err != nil {
			if !errors.Is(err, errRetryBackendCredentialLookup) {
				return err
			}
			// Finish building the expected configuration for the retention
			// check. A lookup failure prevents provisioning a new dispatcher.
			retryErr = errors.Join(retryErr, err)
		}

		if index >= 0 {
			endpoints[index].Credential = &binding.BackendCredential
		} else {
			// This reference is used only to compare an existing dispatcher's
			// configuration. Unverified endpoints never provision a dispatcher.
			unresolved[outage].credential = &binding.BackendCredential
			unresolved[outage].credentialURL = binding.URL
		}
	}
	return retryErr
}

func (r *MCPToolsetReconciler) verifyBackendCredentialRevision(
	ctx context.Context, namespace string, binding backendCredentialBinding, identity backendIdentity, outage bool,
) error {
	var server mcpv1.MCPServer
	key := client.ObjectKey{Namespace: namespace, Name: binding.Server}
	err := r.APIReader.Get(ctx, key, &server)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: verifying MCPServer %q: %w", errRetryBackendCredentialLookup, binding.Server, err)
	}
	mismatch := fmt.Errorf("backend credential binding does not match the current MCPServer %q", binding.Server)
	if apierrors.IsNotFound(err) || !server.DeletionTimestamp.IsZero() || server.UID != binding.ServerUID {
		return mismatch
	}
	if server.Generation != identity.Generation {
		return fmt.Errorf("MCPServer %q changed since endpoint resolution: %w", binding.Server, errBackendCredentialRevisionChanged)
	}
	verified := meta.FindStatusCondition(server.Status.Conditions, ConditionTypeVerified)
	if verified == nil || verified.ObservedGeneration != server.Generation {
		return mismatch
	}
	switch server.Status.VerifiedEndpointURL {
	case binding.URL:
		if verified.Status == metav1.ConditionTrue || outage {
			return nil
		}
	case "":
		if outage && verified.Status != metav1.ConditionTrue {
			return nil
		}
	}
	return mismatch
}

func equalBackendCredential(a, b *codemode.BackendCredential) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
