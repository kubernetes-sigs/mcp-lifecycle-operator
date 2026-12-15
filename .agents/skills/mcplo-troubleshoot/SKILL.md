---
name: mcplo-troubleshoot
description: Diagnose a failing MCP Lifecycle Operator installation, MCPServer, or gateway route using read-only Kubernetes checks or supplied status, events, and logs.
---

# Troubleshoot MCP Lifecycle Operator

Start with the reported symptom. Use the affected cluster context, namespace, and
MCPServer name. For artifact-only cases, reuse supplied evidence and give the
next targeted read if information is missing. Do not query another cluster
because the affected cluster is unavailable.

## Establish the version and resource

- Record the actual controller image or source commit and the API version used
  by the client. A chart, bundle, or Kubernetes version alone does not identify
  the controller build. Use the installed release tag or source commit in place
  of `main` in the guide links below when known. When the build is unknown, use
  the installed CRD and observed behavior and qualify any release-sensitive
  conclusion.
- For live checks, use an explicit context and namespace. When authorized to read
  the CRD, list every served MCPServer version:

  ```sh
  kubectl --context "$ctx" get crd mcpservers.mcp.x-k8s.io \
    -o jsonpath='{range .spec.versions[?(@.served==true)]}{.name}{"\n"}{end}'
  ```

- Inspect the server with
  `kubectl --context "$ctx" -n "$ns" get mcpservers.mcp.x-k8s.io "$name" -o json`.
  For conversion or version-specific status, use the client's API version in the
  resource name, such as `mcpservers.v1.mcp.x-k8s.io`. If the CRD read is denied,
  use the targeted version lookup and report that the full list could not be verified.
- Inspect `metadata.generation`, condition `observedGeneration`, reasons and
  messages, workload and Service references, and the published address. Discover
  children from status, spec, owner references, and actual selectors. Scope
  events to the affected resource and logs to the relevant container and time.
  Redact credentials and avoid collecting Secret contents.

## Follow the failing layer

| Symptom | Evidence to check |
| --- | --- |
| API unavailable or request rejected | Distinguish an absent CRD or unserved API version from caller RBAC, schema rejection, and admission or conversion webhook errors. If discovery works but nothing reconciles, find the actual controller and inspect its readiness, arguments, and logs. |
| Server accepted but workload unavailable | Check the current condition reason, workload generation, available replicas, and Pod events. Follow referenced workloads when supported. Check for an intentional scale to zero before diagnosing a rollout or network failure. |
| Workload available but verification fails | Inspect the Service selector, port and target port, EndpointSlices, MCP path, and transport settings. Use the controller-to-Service path to diagnose DNS, policy, timeout, TLS trust or name mismatch, and protocol errors. A healthy Pod or HTTP health response does not establish a successful MCP handshake. |
| Verified but clients fail | Compare the published URL with the URL the client actually uses. Where the version reports `Verified=True` with `AuthSkipped`, the operator received HTTP 401 or 403 and treated the endpoint as reachable. The MCP handshake remains unverified. Test MCP initialization from the failing client's network path with valid credentials. A local port-forward can check the server protocol while bypassing the failing path. |
| Direct Service works but gateway URL fails | Follow the MCPServer gateway condition and binding into the configured provider. For the built-in Gateway API paths, check the intended listener and the HTTPRoute parent conditions. For Kuadrant, also check MCPGatewayExtension and MCPServerRegistration status where supported. Inspect hostname/address readiness separately and test the advertised URL through the actual gateway. |

For a policy question, inspect the policies selecting the destination and the
caller's egress policies. Check the installed controller's posture flag and the
rendered rules. Derived peers for controller verification or gateway traffic are
release- and configuration-dependent. Policies are additive, and a policy
condition records declared posture. Use an actual connection from the intended
source to verify enforcement.

Use read-only Kubernetes operations during triage. If a probe would require a
new Pod or use of an existing container, identify the target and obtain
authorization for that action first.

## Report

State the version if known, failing layer, observed evidence, and smallest
next check or corrective action. Distinguish stale status, denied reads, and
missing evidence. Change the MCPServer or the external resource that owns the
configuration when recommending a correction.

Start with the [quickstart](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/site-src/guides/quickstart.md),
[existing workload guide](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/site-src/guides/byo.md),
[production guide](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/site-src/operating/production.md),
[TLS guide](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/site-src/operating/tls.md), and
[gateway guide](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/site-src/guides/gateway.md).
