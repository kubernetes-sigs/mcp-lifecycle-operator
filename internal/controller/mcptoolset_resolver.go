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

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

// Resolved-server failure reasons, surfaced on the MCPToolset ServersResolved
// condition message and used to distinguish transient from terminal states.
const (
	// ResolveReasonNotFound: the referenced MCPServer does not exist in the
	// toolset namespace.
	ResolveReasonNotFound = "NotFound"
	// ResolveReasonDeleting: the referenced MCPServer is being removed.
	ResolveReasonDeleting = "Deleting"
	// ResolveReasonNotReady: the MCPServer exists but has no verified internal endpoint.
	ResolveReasonNotReady = "NotReady"
	// ResolveReasonVerificationStale: verification describes an earlier spec.
	ResolveReasonVerificationStale = "VerificationStale"
	// ResolveReasonCABundleUnavailable: the referenced CA bundle is missing or invalid.
	ResolveReasonCABundleUnavailable = "CABundleUnavailable"
)

// UnresolvedServer records why a referenced server could not be resolved to a
// reachable endpoint.
type UnresolvedServer struct {
	// Server is the toolset-local server name (an MCPServer resource name).
	Server string
	// Reason is a stable machine token.
	Reason string
	// Message is a human-readable explanation.
	Message string
	// caBundle is the current trust material for a temporary outage. A
	// dispatcher can stay up only while its configured bundle matches it.
	caBundle string
	// An approved binding can identify an existing dispatcher during a
	// temporary outage, but never provisions a new endpoint.
	credential    *codemode.BackendCredential
	credentialURL string
}

// backendIdentity is the MCPServer revision whose endpoint was verified.
type backendIdentity struct {
	UID        types.UID `json:"uid"`
	Generation int64     `json:"generation"`
}

// ResolveServers resolves each server name in a toolset to its in-cluster MCP
// endpoint URL by reading the corresponding v1.MCPServer in the same
// namespace.
//
// A server resolves only when its current generation has a verified internal
// endpoint. The returned endpoints preserve the input
// order for the servers that resolved; every server that did not resolve is
// reported in unresolved (also in input order). A non-nil error is returned
// only for unexpected API failures (not for a missing or not-ready server),
// so callers can distinguish "retry later" from "surface to the user".
func ResolveServers(ctx context.Context, c, secretReader client.Reader, namespace string, servers []string) (endpoints []codemode.Endpoint, unresolved []UnresolvedServer, identities map[string]backendIdentity, err error) {
	identities = make(map[string]backendIdentity, len(servers))
	for _, name := range servers {
		var srv mcpv1.MCPServer
		getErr := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &srv)
		if getErr != nil {
			if apierrors.IsNotFound(getErr) {
				unresolved = append(unresolved, UnresolvedServer{
					Server:  name,
					Reason:  ResolveReasonNotFound,
					Message: fmt.Sprintf("MCPServer %q not found in namespace %q", name, namespace),
				})
				continue
			}
			return nil, nil, nil, fmt.Errorf("getting MCPServer %q: %w", name, getErr)
		}

		if !srv.DeletionTimestamp.IsZero() {
			unresolved = append(unresolved, UnresolvedServer{
				Server:  name,
				Reason:  ResolveReasonDeleting,
				Message: fmt.Sprintf("MCPServer %q is being deleted", name),
			})
			continue
		}

		verified := meta.FindStatusCondition(srv.Status.Conditions, ConditionTypeVerified)
		if verified != nil && verified.ObservedGeneration != srv.Generation {
			unresolved = append(unresolved, UnresolvedServer{
				Server:  name,
				Reason:  ResolveReasonVerificationStale,
				Message: fmt.Sprintf("MCPServer %q has not been verified for its current generation", name),
			})
			continue
		}
		bundle, unavailable, err := resolveCABundle(ctx, secretReader, &srv)
		if err != nil {
			return nil, nil, nil, err
		}
		if unavailable != "" {
			unresolved = append(unresolved, UnresolvedServer{
				Server: name, Reason: ResolveReasonCABundleUnavailable, Message: unavailable,
			})
			continue
		}
		identities[name] = backendIdentity{UID: srv.UID, Generation: srv.Generation}
		if verified == nil || verified.Status != metav1.ConditionTrue || srv.Status.VerifiedEndpointURL == "" {
			unresolved = append(unresolved, UnresolvedServer{
				Server:   name,
				Reason:   ResolveReasonNotReady,
				Message:  fmt.Sprintf("MCPServer %q has no verified endpoint yet", name),
				caBundle: bundle,
			})
			continue
		}

		endpoints = append(endpoints, codemode.Endpoint{Server: name, URL: srv.Status.VerifiedEndpointURL, CABundle: bundle})
	}

	return endpoints, unresolved, identities, nil
}

func backendCASecretName(server *mcpv1.MCPServer) string {
	if transport := server.Spec.Transport; transport != nil && transport.TLS != nil &&
		transport.TLS.Enabled && transport.TLS.CABundleSecret != nil {
		return transport.TLS.CABundleSecret.Name
	}
	return ""
}

func resolveCABundle(ctx context.Context, reader client.Reader, server *mcpv1.MCPServer) (bundle, unavailable string, err error) {
	name := backendCASecretName(server)
	if name == "" {
		return "", "", nil
	}
	key := client.ObjectKey{Namespace: server.Namespace, Name: name}
	var secret corev1.Secret
	if err := reader.Get(ctx, key, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			return "", fmt.Sprintf("CA bundle Secret %s is missing", key), nil
		}
		return "", "", fmt.Errorf("reading CA bundle Secret %s: %w", key, err)
	}
	bundle, err = codemode.CertificatePEM(secret.Data[caBundleKey])
	if err != nil {
		return "", fmt.Sprintf("CA bundle Secret %s key %q contains no valid certificates", key, caBundleKey), nil
	}
	return bundle, "", nil
}
