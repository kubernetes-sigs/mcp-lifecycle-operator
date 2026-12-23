# OpenShell Code Mode executor

The OpenShell executor runs the Code Mode runner through the OpenShell gateway API. It uses OpenShell Go SDK v0.1.11 and was tested with OpenShell 0.1.10 and 0.1.11 gateways.

## Runner and gateway setup

Build the binary locally with `make build-runner`. To use it with OpenShell, build and publish the matching image to a registry reachable from the sandbox workload namespace.

```sh
make docker-build-runner docker-push-runner RUNNER_IMG=example.com/mcplo-runner:dev
```

`make docker-buildx-runner RUNNER_IMG=example.com/mcplo-runner:dev` builds and pushes a multi-platform image. Set `PLATFORMS` to select the target architectures. With Podman, pass `CONTAINER_TOOL=podman` to the image targets. The dispatcher image has the matching `docker-build-dispatcher`, `docker-push-dispatcher`, and `docker-buildx-dispatcher` targets, which use `DISPATCHER_IMG`.

Place the gateway configuration in one directory. The `address` file contains the gateway `host:port`, `ca.crt` verifies the gateway, and `tls.crt` and `tls.key` are the mTLS client pair. An optional `workspace` file selects an OpenShell workspace. The default is `default`. Use a gateway identity authorized to create, run, and delete execution sandboxes in that workspace.

For the opt-in live test on OpenShift, point `MCPCODEMODE_OPENSHELL_CONFIG` at that directory and `MCPCODEMODE_OPENSHELL_IMAGE` at the runner image. The test expects the `allowed` and `other` MCP services in `codemode-os`.

```sh
go test ./internal/codemode/openshell -run '^TestOpenShellExecution$' -count=1 -v
```

## Execution behavior

The executor builds a default-deny network policy from the resolved MCP endpoints and ties access to `/usr/local/bin/runner`. The sandbox requires Landlock at startup. Only configure a trusted gateway.

Scripts call tools synchronously and must return a synchronous value. A JavaScript Promise, Map, or cycle anywhere in the returned value, or nesting deeper than 9000 levels, produces a `ScriptError`. The runner converts the returned value after the script has finished, so the script cannot catch this error.

Tool arguments must be an object, or a Proxy of one, and must be JSON-serializable. Proxies nested anywhere in the arguments are sent with their enumerable properties. Arguments that are not an object, or that contain `NaN`, `Infinity`, a function, a Promise, a Map, a cycle, or nesting deeper than 9000 levels, raise a `ScriptError` that the script can catch. The runner copies the arguments before sending them and does not modify the script's objects. `tools.<server>` serializes to an empty object, also when nested in another value. On it, the property names `then`, `toJSON`, `constructor`, `valueOf`, `toString`, and `toLocaleString` read as `undefined` instead of creating a tool function. Call a backend tool with one of these names through `tools.call(server, name, args)`.

A tool call returns MCP `structuredContent` when present. Otherwise the runner joins text blocks in order without a separator and parses the joined text as JSON when possible. For example, text blocks containing `1` and `2` produce the number `12`. Other text is returned as a string. Non-text blocks, including images and audio, are ignored. A result with no text or structured content becomes `null`. A structured number outside the float64 range is returned as its JSON text in a string.

An MCP tool result with `isError: true` ends the execution with a `ScriptError`, even if the script catches the JavaScript exception. A `ToolUnavailable` exception can be caught so a script can choose a fallback or explicitly retry. Containment failures, execution timeouts, and backend protocol failures end the execution.

The gateway limits each exec argument to 32 KiB, the assembled exec command to 256 KiB, and the whole request to 1 MiB. The gateway joins the environment and arguments of an exec call into one command string, and the sandbox runs that string with `sh -c`. Linux limits a single process argument to 128 KiB, so that string must stay below 128 KiB. The executor therefore delivers the script in a single exec call: it base64-encodes the script, splits the encoding into arguments of at most 30000 bytes, and runs a fixed `/bin/sh` program that decodes them with `base64 -d` into `/tmp/codemode/code`. The program then starts the runner in file-input mode with `--input-dir /tmp/codemode`. The runner image must therefore provide `/bin/sh`, `base64`, and `sleep`. The SDK's `Files().Upload` has no file transport, so the executor does not use it. The executor rejects scripts above 64 KiB before encoding or creating a sandbox. Base64 grows the script by a third. The executor also computes the length of the assembled command string and rejects a longer one with an `InvalidRequest` error before it creates a sandbox, for example when a toolset lists many servers. Delivery switches to stdin once the SDK exposes `ExecOptions.Stdin`.

Sandbox creation and readiness have their own budget of 2 minutes, so a cold start does not consume `timeoutSeconds`. The execution timeout applies to the code execution, plus 30 seconds to write the inputs and return the result.

The executor reads runner output as a stream. The complete JSON envelope on stdout has a 1 MiB limit. Exceeding it ends the execution with a `BackendError`. The executor retains only the last 2 KiB of stderr for failed exits.

Every sandbox container gets a CPU limit of `500m` and a memory limit of `512Mi`. The runner's JavaScript engine has no heap limit of its own, so the memory limit is what stops a script that allocates without bound: the kernel kills the process in the sandbox and the execution fails with a `BackendError` that names the memory limit, instead of exhausting node memory. The runner runs with `GOMEMLIMIT=384MiB`, so the garbage collector reclaims memory before the heap reaches the container limit. The CPU limit keeps a busy loop from starving other workloads until the execution timeout stops it. The executor sets limits only. The OpenShell Kubernetes driver uses them as the requests, so each running execution reserves 500m CPU and 512Mi memory on its node. Size the sandbox namespace quota for the dispatcher concurrency limit accordingly. The limits are fixed in this release. Per-toolset sandbox policy, including resources, is tracked in [issue 609](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/issues/609).

The executor deletes the sandbox after execution or timeout. The sandbox process also has a bounded lifetime. The executor labels every sandbox with `app.kubernetes.io/managed-by=mcp-lifecycle-operator`, `app.kubernetes.io/component=code-mode-execution`, `mcp.x-k8s.io/toolset`, `mcp.x-k8s.io/toolset-namespace`, and `mcp.x-k8s.io/timeout-seconds`. A toolset name longer than 63 characters is truncated and suffixed with a hash.

For HTTPS backends, dispatcher discovery and the sandbox runner both use the MCPServer's `spec.transport.tls.caBundleSecret` when configured. The operator reads the certificates from `ca.crt` in the MCPServer namespace and distributes them for that endpoint. Each client verifies the backend hostname. Endpoints without a configured CA use the client's default trust store. The operator reconciles the dispatcher when the CA rotates and reports the server as unresolved if its configured bundle is missing or invalid.

Discovery and tool calls for endpoints without a credential binding use unauthenticated MCP. A bound endpoint uses OpenShell for authenticated discovery and invocation.

## Experimental backend credentials

An operator can approve a pre-provisioned OpenShell provider for an HTTPS MCP backend by setting the `mcp.x-k8s.io/code-mode-backend-credentials` annotation on the operator-controlled OpenShell gateway Secret. The annotation is a JSON array of references. For example:

```json
[
  {
    "namespace": "codemode",
    "toolset": "ops-toolset",
    "toolsetUID": "<MCPToolset metadata.uid>",
    "server": "auth-backend",
    "serverUID": "<MCPServer metadata.uid>",
    "url": "https://auth-backend.codemode.svc.cluster.local:8443/mcp",
    "provider": "auth-backend",
    "tokenEnv": "MCPLO_TOOL_AUTH"
  }
]
```

Use the exact `MCPServer.status.verifiedEndpointURL`. It must be HTTPS with a canonical literal path, without a query, fragment, or trailing slash (except for the root path `/`). If it does not qualify, update the MCPServer endpoint and wait for verification before copying the URL into the binding. Restrict access to the gateway Secret and OpenShell provider configuration to operators who can approve that backend. Approving a binding means trusting the administrators of the MCPServer namespace with the credential: they control the backend Service and its serving TLS Secret, and therefore which workload receives the authenticated requests. Create the provider with one static bearer credential whose environment variable starts with `MCPLO_TOOL_`. Its endpointless profile declares that same variable in the `Authorization` header and has no profile-defined endpoints or files, and the provider has no additional configuration. OpenShell combines this with the executor's explicit policy, which binds the provider to the configured endpoint and admits the runner binary only.

The operator validates each entry, including the URL shape, when it reads the annotation. An invalid entry withdraws only the toolsets it may apply to: the toolset it names, every toolset in its namespace if it names no toolset, every toolset with its name if it names no namespace, and every toolset if it names neither or the annotation is not a single JSON array. Field names match case-insensitively, as for a valid entry. A `namespace` or `toolset` field whose value is not a string, or that is repeated with different values (including spellings that differ only in case), counts as not named, and an entry that is not a JSON object names neither. An entry that names exactly one toolset reports its error on that toolset. Otherwise tenants see a generic message, and the details are logged by the operator once per annotation change. A toolset that both kinds of entry apply to sees the generic message followed by the details of the entries that name it, and stays denied until all of them are fixed. Fixing the entry restores the affected toolsets. Entries for one toolset that share an OpenShell provider or token environment variable also deny that toolset until one of them is changed. A valid entry whose server is missing, being deleted, or not verified for its current spec grants no credential and counts as unresolved, like a `Pending` binding below.

The runner sees a placeholder. The supervisor resolves it for requests to the approved endpoint. The runner verifies the OpenShell proxy certificate against the sandbox trust store. The supervisor verifies the backend's certificate and hostname against its upstream trust store. An endpoint using an MCPServer-specific `caBundleSecret` is rejected for provider authentication until OpenShell can apply that CA to the inspected upstream connection with endpoint scope. Choose a backend whose certificate the supervisor already trusts.

For bound endpoints, `list_toolsets` and `describe_tool` use a fixed discovery operation inside a sandbox. Discovery and execution share the sandbox concurrency limit. This path adds a cold start to authenticated discovery. Listing returns tool names and descriptions. Describing a tool returns only the selected definition. The runner output limit still applies to each response.

Changing or removing a binding replaces the affected dispatcher before it serves the new endpoint configuration. Revoke a backend token at its source when immediate revocation is needed. Every dispatcher request, including discovery, requires a caller authorized to execute the toolset, as described in the [Code Mode setup](../../../README.md#code-mode-experimental). [Backend credentials](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/issues/588) · [Caller authorization](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/issues/612)

### Declarative backend credential bindings

Declarative bindings use two levels of approval. The cluster operator first delegates each OpenShell provider to the namespaces that may use it. A namespace-level approver then binds a delegated provider to one backend of one toolset with an `MCPBackendCredentialBinding`.

The delegation is the `mcp.x-k8s.io/code-mode-provider-namespaces` annotation on the operator-controlled OpenShell gateway Secret. It is a JSON object that maps a provider name to the list of namespaces that may reference it. For example:

```json
{
  "auth-backend": ["codemode"],
  "shared-search": ["team-a", "team-b"]
}
```

A provider without an entry is not delegated to any namespace. If the annotation is not a valid JSON object of provider names and namespace lists, the operator denies every declarative binding until it is fixed and logs the details once per annotation change. Toolsets without a declarative binding and entries in the `mcp.x-k8s.io/code-mode-backend-credentials` annotation are not affected, because the operator approved those directly. Changing either annotation does not restart dispatchers that it does not affect. Removing a delegation withdraws every dispatcher that uses a binding for that provider in the namespace.

With the provider delegated, an approver can apply an `MCPBackendCredentialBinding` alongside the toolset and backend. All three resources must be in the same namespace. The binding contains the expected HTTPS URL and the OpenShell provider reference.

```yaml
apiVersion: mcp.x-k8s.io/v1alpha1
kind: MCPBackendCredentialBinding
metadata:
  namespace: codemode
  name: ops-auth-backend
spec:
  toolset: ops-toolset
  server: auth-backend
  url: https://auth-backend.codemode.svc.cluster.local:8443/mcp
  provider: auth-backend
  tokenEnv: MCPLO_TOOL_AUTH
```

Grant binding management only to credential approvers. The default installation provides the `mcp-lifecycle-operator-mcpbackendcredentialbinding-editor-role` ClusterRole. Delegate it with a RoleBinding in the toolset namespace. The operator alone writes binding status. The role cannot widen the set of providers that the cluster operator delegated to the namespace.

When the provider is delegated, both resources exist, and the endpoint is verified, the operator records their UIDs in `status.approval` before configuring the dispatcher. The `Approved` condition reports the outcome.

`Pending` means that the binding waits for its server to be available with a verified endpoint. It affects only that server, which counts as unresolved: the binding grants no credential, the toolset `Ready` message names the server, and no new dispatcher is deployed until it is verified, as for any server that is not ready. A dispatcher deployed earlier keeps serving under the existing rules for unresolved servers, with the configuration it already had. Once the server is verified, the operator approves the binding and replaces the dispatcher, so the server is never newly served without its credential. A race or a failed write while recording the approval is retried in the same way. A binding whose server the toolset no longer references, or whose toolset does not exist, also reports `Pending`; it keeps its approval in case the server is added back. A recreated toolset reports it as `ApprovalStale`.

`Deleting` means that the binding is being deleted, for example while another controller's finalizer still holds it. It is treated as already deleted: only its server loses the credential, also while a replacement binding for that server cannot be verified yet, and the replacement does not conflict with it.

`ProviderNotDelegated`, `InvalidProviderDelegation` (the delegation annotation is malformed; tenants see a generic message and the details are only in the operator log), `InvalidBinding` (the URL does not match the verified endpoint, also after approval, or the credential cannot be used with it), `ApprovalStale` (a target was recreated), and `Conflict` (more than one binding for a server, or bindings that share an OpenShell provider or token environment variable, also with a gateway Secret annotation entry) mean that no credential is granted. In each of these cases the whole toolset is not ready and serves no executions, because they indicate a revoked approval or a misconfiguration that must be visible rather than silently narrowing the toolset. A conflict between bindings is denied even while the toolset cannot be read. The toolset is also not ready, with reason `InvalidBackendCredentials`, if OpenShell cannot combine a bound credential with the other verified endpoints, for example because another endpoint uses the same host and port.

The spec is immutable. If either target is recreated, the original approval stops matching. Review the replacement and delete and recreate the binding to approve it. Deleting the binding removes its provider reference from the dispatcher on reconciliation. A temporary failure to read bindings keeps the current dispatcher and the credentials it received from bindings until the lookup succeeds, unless the delegation of a deployed provider to the namespace was removed in the meantime or a binding of that server is being deleted. In that case the server keeps only a credential that another of its bindings has a recorded approval for, pinned to the current toolset and server. A server without a resolved identity, for example one that is being deleted, keeps none. During such a failure the operator still reads the toolset and each server with a retained credential directly from the API server: if either was recreated, the server no longer verifies the deployed URL, or either read fails, the dispatcher is withdrawn. Credentials from the gateway Secret annotation always follow the current annotation, so removing an entry withdraws its credential even during such a failure.

This retention covers a failure to read bindings while the API server otherwise answers. It does not describe a full API server outage: the operator then cannot reconcile at all, so dispatchers keep running unchanged and a revocation takes effect once the API server answers again. Revoke the backend token at its source if that delay matters. Retention also favors revocation over availability: a partial outage that fails the live reads of the toolset or a server withdraws the dispatcher until they succeed.

If the operator loses access to bindings, it cannot tell which toolsets have bindings, so every toolset is not ready and is re-checked every minute. The same applies while the API server reports bindings as not found after their CRD was removed. Removing the CRD deletes every binding, so once the operator observes that the resource type no longer exists, their credentials are withdrawn like those of deleted bindings. If the CRD is not installed when the operator starts, toolsets without bindings are unaffected; once the CRD is installed, restart the operator so that it watches bindings, because a toolset with a binding stays not ready until then.

Existing gateway Secret annotations remain supported. Remove an annotation entry before switching that server to a binding resource. If both entries are present, the controller withdraws the dispatcher until the conflict is resolved.

## Dispatcher and manager integration

Set `--dispatcher-image` and `--runner-image` to the corresponding images. Point `--openshell-config-secret` at a Secret in the code-mode namespace. That namespace defaults to the operator namespace and can be set with `--code-mode-namespace`. Configure the dispatcher's HTTPS Secret and review ServiceAccount as described in the [Code Mode setup](../../../README.md#code-mode-experimental).

For example, prepare the gateway Secret from the same directory used by the live test.

```sh
kubectl -n "$CODE_MODE_NAMESPACE" create secret generic openshell-gateway \
  --from-file=address=./address \
  --from-file=ca.crt=./ca.crt \
  --from-file=tls.crt=./tls.crt \
  --from-file=tls.key=./tls.key
```

Add `--from-file=workspace=./workspace` to select a workspace. The gateway identity can create sandboxes with any policy and run commands in every sandbox of its workspace. Keep it in the operator-controlled code-mode namespace. The controller runs dispatchers in that namespace and rolls them when the Secret rotates, so each toolset reports `Ready=False` for a short time during a rotation. A dispatcher is named `cm-<namespace>-<toolset>-<hash>`, truncated to 63 characters, and carries the labels `app.kubernetes.io/component=code-mode-dispatcher`, `mcp.x-k8s.io/toolset`, and `mcp.x-k8s.io/toolset-namespace`. A finalizer on the MCPToolset deletes the dispatcher resources because owner references cannot cross namespaces.

Each dispatcher has an ingress-only NetworkPolicy with its name in the code-mode namespace. It admits connections to the dispatcher port and, under the restricted posture, only from pods in the toolset's namespace. Egress stays open for the gateway, the MCP servers, and the Kubernetes API access reviews. The cleanup Job pods are not selected by that policy.

Under a restricted NetworkPolicy posture, an MCPServer listed in an MCPToolset admits dispatcher pods for discovery and OpenShell supervisor pods for tool calls. The supervisor enforces the sandbox network policy and opens the allowed connections. OpenShell denies direct egress from the workload Pod. The policy peers select per-sandbox supervisors by `openshell.ai/boundary-role=supervisor` and shared supervisors by `app.kubernetes.io/name=openshell-supervisor` and `app.kubernetes.io/component=supervisor`. Set `--openshell-sandbox-namespace` to the namespace where the OpenShell Kubernetes driver creates sandbox pods. The default is `openshell`. Shared supervisor topology requires that namespace to match the OpenShell Helm release namespace. Dedicate that namespace to OpenShell sandboxes: the peers match generic OpenShell labels, not a single toolset. An MCPServer that sets `spec.network.ingressFrom` gets none of these automatic peers and must list them itself.

At startup and every five minutes, the dispatcher sweeps expired sandboxes for its toolset. The cutoff includes the readiness budget, execution timeout, 30 seconds of execution slack, and a five-minute grace period. A sandbox without a valid creation time is never swept as expired, because its age is unknown. The cleanup Job still removes it when the toolset is deleted. During toolset deletion a cleanup Job in the code-mode namespace removes any remaining sandboxes after the dispatcher workload has stopped. Keep the gateway and its Secret accessible until the toolset finalizer completes. If you restrict access to the gateway with a NetworkPolicy, admit the `app.kubernetes.io/component=code-mode-cleanup` Job pods as well as the dispatcher pods.

A toolset that stays in deletion, and a tenant namespace stuck in `Terminating`, usually means sandbox cleanup cannot finish. Check the `Ready` condition of the MCPToolset. `CleanupInProgress` means a cleanup Job is running. `CleanupRetrying` means a cleanup Job failed and another one starts after a backoff that doubles from one minute. `CleanupBlocked` means the OpenShell gateway Secret or the cleanup configuration is missing, so no Job is created until it is restored. `CleanupFailed` means five cleanup Jobs failed and the controller stopped creating new ones. The per-toolset ServiceAccount in the code-mode namespace, which has the same name as the dispatcher Deployment and the cleanup Job and is not the shared review ServiceAccount, counts the failed attempts in the `mcp.x-k8s.io/code-mode-cleanup-attempts` annotation. The `CleanupFailed` message names it. After you fix the cause, for example the gateway or a ResourceQuota, remove that annotation to start a new round of attempts. The finalizer never releases a toolset on its own while sandboxes may still exist. To release it without sandbox cleanup, set the annotation `mcp.x-k8s.io/skip-sandbox-cleanup: "true"` on the MCPToolset. The annotation takes effect only after a cleanup attempt has failed or while cleanup is blocked, so it cannot bypass a cleanup that has not been tried. The controller then deletes any cleanup Job and waits for its pods to stop, deletes the dispatcher resources, records a `SandboxCleanupSkipped` Warning event, and removes the finalizer. No dispatcher sweeps those sandboxes after that. Delete them on the gateway by the four labels that identify the sandboxes of a toolset: `app.kubernetes.io/managed-by=mcp-lifecycle-operator`, `app.kubernetes.io/component=code-mode-execution`, `mcp.x-k8s.io/toolset=<toolset>`, and `mcp.x-k8s.io/toolset-namespace=<namespace>`. A toolset name or namespace of up to 63 characters is used as the label value unchanged. A longer one becomes its first 52 characters, a `-`, and the first 10 hexadecimal characters of the SHA-256 hash of the full value, as printed by `printf '%s' "$value" | sha256sum | cut -c1-10`. The per-toolset ServiceAccount carries the same values in its `mcp.x-k8s.io/toolset` and `mcp.x-k8s.io/toolset-namespace` labels, but the release deletes it, so copy them before you set the skip annotation. The `SandboxCleanupSkipped` event repeats them, but Kubernetes rejects that event while the toolset namespace is `Terminating`, so do not rely on it in that case. A toolset recreated with the same name and namespace labels its sandboxes the same way, so finish this manual cleanup before you recreate the toolset.
