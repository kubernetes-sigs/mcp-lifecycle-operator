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

Scripts call tools synchronously and must return a synchronous value. A JavaScript Promise anywhere in the returned value produces a `ScriptError`.

A tool call returns MCP `structuredContent` when present. Otherwise the runner joins text blocks in order without a separator and parses the joined text as JSON when possible. For example, text blocks containing `1` and `2` produce the number `12`. Other text is returned as a string. Non-text blocks, including images and audio, are ignored. A result with no text or structured content becomes `null`.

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

Use the exact `MCPServer.status.verifiedEndpointURL`. It must be HTTPS with a canonical literal path, without a query, fragment, or trailing slash (except for the root path `/`). If it does not qualify, update the MCPServer endpoint and wait for verification before copying the URL into the binding. Restrict access to the gateway Secret and OpenShell provider configuration to operators who can approve that backend. Create the provider with one static bearer credential whose environment variable starts with `MCPLO_TOOL_`. Its endpointless profile declares that same variable in the `Authorization` header and has no profile-defined endpoints or files, and the provider has no additional configuration. OpenShell combines this with the executor's explicit policy, which binds the provider to the configured endpoint and admits the runner binary only.

The runner sees a placeholder. The supervisor resolves it for requests to the approved endpoint. The runner verifies the OpenShell proxy certificate against the sandbox trust store. The supervisor verifies the backend's certificate and hostname against its upstream trust store. An endpoint using an MCPServer-specific `caBundleSecret` is rejected for provider authentication until OpenShell can apply that CA to the inspected upstream connection with endpoint scope. Choose a backend whose certificate the supervisor already trusts.

For bound endpoints, `list_toolsets` and `describe_tool` use a fixed discovery operation inside a sandbox. Discovery and execution share the sandbox concurrency limit. This path adds a cold start to authenticated discovery. Listing returns tool names and descriptions. Describing a tool returns only the selected definition. The runner output limit still applies to each response.

Changing or removing a binding replaces the affected dispatcher before it serves the new endpoint configuration. Revoke a backend token at its source when immediate revocation is needed. Use these experimental bindings in an isolated trusted deployment while caller authorization is being developed. [Backend credentials](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/issues/588) · [Caller authorization](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/issues/612)

## Dispatcher and manager integration

Set `--dispatcher-image` and `--runner-image` to the corresponding images. Point `--openshell-config-secret` at a Secret in the code-mode namespace. That namespace defaults to the operator namespace and can be set with `--code-mode-namespace`.

For example, prepare the gateway Secret from the same directory used by the live test.

```sh
kubectl -n "$CODE_MODE_NAMESPACE" create secret generic openshell-gateway \
  --from-file=address=./address \
  --from-file=ca.crt=./ca.crt \
  --from-file=tls.crt=./tls.crt \
  --from-file=tls.key=./tls.key
```

Add `--from-file=workspace=./workspace` to select a workspace. The gateway identity can create sandboxes with any policy and run commands in every sandbox of its workspace. Keep it in the operator-controlled code-mode namespace. The controller runs dispatchers in that namespace and rolls them when the Secret rotates. A dispatcher is named `cm-<namespace>-<toolset>-<hash>`, truncated to 63 characters, and carries the labels `app.kubernetes.io/component=code-mode-dispatcher`, `mcp.x-k8s.io/toolset`, and `mcp.x-k8s.io/toolset-namespace`. A finalizer on the MCPToolset deletes the dispatcher resources because owner references cannot cross namespaces.

Under a restricted NetworkPolicy posture, an MCPServer listed in an MCPToolset admits dispatcher pods for discovery and OpenShell supervisor pods for tool calls. The supervisor enforces the sandbox network policy and opens the allowed connections. OpenShell denies direct egress from the workload Pod. The policy peers select per-sandbox supervisors by `openshell.ai/boundary-role=supervisor` and shared supervisors by `app.kubernetes.io/name=openshell-supervisor` and `app.kubernetes.io/component=supervisor`. Set `--openshell-sandbox-namespace` to the namespace where the OpenShell Kubernetes driver creates sandbox pods. The default is `openshell`. Shared supervisor topology requires that namespace to match the OpenShell Helm release namespace.

At startup and every five minutes, the dispatcher sweeps expired sandboxes for its toolset. The cutoff includes the readiness budget, execution timeout, 30 seconds of execution slack, and a five-minute grace period. A sandbox without a valid creation time is never swept as expired, because its age is unknown. The cleanup Job still removes it when the toolset is deleted. During toolset deletion a cleanup Job in the code-mode namespace removes any remaining sandboxes after the dispatcher workload has stopped. Keep the gateway and its Secret accessible until the toolset finalizer completes. If you restrict access to the gateway with a NetworkPolicy, admit the `app.kubernetes.io/component=code-mode-cleanup` Job pods as well as the dispatcher pods.
