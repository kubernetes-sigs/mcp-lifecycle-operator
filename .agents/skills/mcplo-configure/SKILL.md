---
name: mcplo-configure
description: Draft or review an MCPServer manifest for a desired deployment, existing workload or Service, network policy, TLS, or gateway integration.
---

# Configure an MCPServer

Identify the target namespace, installed release or build, and served MCPServer
versions. On a live cluster, list every served version from the CRD
when authorized to read it:

```sh
kubectl --context "$ctx" get crd mcpservers.mcp.x-k8s.io \
  -o jsonpath='{range .spec.versions[?(@.served==true)]}{.name}{"\n"}{end}'
```

Use `v1` for new resources when served. Inspect the selected version with
`kubectl --context "$ctx" explain mcpservers.spec --api-version="mcp.x-k8s.io/$version"`.
If the CRD read is denied, use `kubectl explain` to check the candidate version
and report that the full list could not be verified. With no cluster access,
work from the target release's CRD and examples and state the version assumption.
Use the installed release tag or source commit in place of `main` in the
example and guide links below when known.

## Choose ownership and connectivity

- For an operator-managed workload, start with the
  [minimal managed example](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/config/samples/mcp_v1_mcpserver.yaml).
  Confirm the image, the container's actual listening port, and its MCP path.
  Add only needed fields from the
  [complete example](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/config/samples/mcp_v1_mcpserver_complete.yaml).
  Reference existing Secrets for credentials and image pulls.
- For a referenced workload or Service, confirm the installed API supports
  `workloadRef` or `serviceRef` and the objects are in the MCPServer namespace.
  Use the [existing workload guide](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/site-src/guides/byo.md) for field
  restrictions and Service-port selection. With a referenced workload, configure
  its runtime and policy on the external resources. With a managed workload,
  `config.port` describes the container port even when its referenced Service
  listens on a different port.
- Use the installed controller's network defaults and the
  [production guide](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/site-src/operating/production.md) for `spec.network`.
  An explicit ingress peer list must preserve the paths needed by operator
  verification and by the intended clients or gateway. Check the selected pods,
  namespaces, and ports. Configure any required TLS using the
  [TLS guide](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/site-src/operating/tls.md) and the target schema.
- For gateway exposure, start from the
  [gateway guide](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/site-src/guides/gateway.md). Verify the named provider,
  prerequisites, and provider-specific ConfigMap fields against the target
  release. Configure `spec.gateway` on the server and let the operator create
  the binding.

## Deliver and verify

Return the smallest manifest that meets the request, any prerequisite objects
or references, and how to verify the result. For changes to an existing server,
call out ownership or endpoint changes that may affect clients. For example,
replacing a generated Service with a reference can withdraw the previous
Service before verification of the replacement has succeeded.

When target-cluster validation is available and authorized, use
`kubectl apply --dry-run=server -f <manifest>` with the requested context. This
tests schema and admission. Reconciliation and endpoint checks follow an
authorized apply. Use the condition names exposed by the target API, check
workload availability and endpoint verification, and test the published URL
with an MCP client from the intended network path. Check gateway registration
when configured. Keep credentials and unrelated changes out of the manifest.
