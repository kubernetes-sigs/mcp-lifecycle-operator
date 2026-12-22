# mcp-lifecycle-operator

[![Indexed on TensorBlock MCP Index](https://mcp-index.tensorblock.co/v1/servers/github-kubernetes-sigs-mcp-lifecycle-operator-9358a51b/badge.svg)](https://www.tensorblock.co/mcp/servers/github-kubernetes-sigs-mcp-lifecycle-operator-9358a51b)

A Kubernetes operator that provides a declarative API to deploy, manage, and safely roll out MCP Servers, handling their full lifecycle with production-grade automation and ecosystem integrations.

`MCPServer` has a GA `mcp.x-k8s.io/v1` API. The older `v1beta1` and `v1alpha1` versions remain served for existing clients; use `v1` for new manifests. `MCPGatewayBinding` remains `v1alpha1`.

Existing beta manifests are available in [config/samples](./config/samples/); the sample Kustomization uses v1.

## Documentation

- [Introduction](https://mcp-lifecycle-operator.sigs.k8s.io/introduction/) - Architecture and MCPServer API overview
- [Quickstart Guide](https://mcp-lifecycle-operator.sigs.k8s.io/guides/quickstart/) - Get up and running quickly
- [Gateway Integration](https://mcp-lifecycle-operator.sigs.k8s.io/guides/gateway/) - Expose MCP servers through external gateways
- [Metrics](https://mcp-lifecycle-operator.sigs.k8s.io/operating/metrics/) - Prometheus metrics reference
- [TLS Configuration](https://mcp-lifecycle-operator.sigs.k8s.io/operating/tls/) - Min version, cipher suites, and TLS 1.3 named groups
- [Storage Version Migration](https://mcp-lifecycle-operator.sigs.k8s.io/operating/storage-version-migration/) - Migrate stored MCPServers to v1 and verify the upgrade before retiring older versions
- [API Reference](https://mcp-lifecycle-operator.sigs.k8s.io/reference/) - Full MCPServer API documentation
- [Complete managed MCPServer example](./config/samples/mcp_v1_mcpserver_complete.yaml) - YAML showing managed-mode configuration
- [Use an Existing Workload or Service](https://mcp-lifecycle-operator.sigs.k8s.io/main/guides/byo/) - Reference resources managed outside the operator
- [Contributing](https://mcp-lifecycle-operator.sigs.k8s.io/contributing/) - How to contribute to the project

## Prerequisites

- Kubernetes cluster (v1.28+)
- kubectl configured to access your cluster

## Quick Start

### 1. Install the Operator

#### Option A: Install from Release (Recommended)

Install the operator and CRDs directly from the [latest release](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/releases/latest):

```bash
kubectl apply -f https://github.com/kubernetes-sigs/mcp-lifecycle-operator/releases/latest/download/install.yaml
```

This installs the CRDs, the controller Deployment, and all necessary RBAC resources in the `mcp-lifecycle-operator-system` namespace.

#### Option B: Run Locally (for Development)

Clone the repository and run the controller on your local machine:

```bash
make install  # Install the CRDs
make run      # Run the controller locally
```

Keep this terminal open. The controller logs will appear here.

#### Option C: Build and Deploy from Source

Build and deploy the controller as a Deployment in your cluster:

```bash
# Build and push the container image for multiple platforms
make docker-buildx IMG=<your-registry>/mcp-lifecycle-operator:latest

# Deploy to cluster
make deploy IMG=<your-registry>/mcp-lifecycle-operator:latest
```

Note: `docker-buildx` builds for multiple architectures (amd64, arm64, s390x, ppc64le) and pushes automatically.

### 2. Create a Test MCPServer

In a new terminal, create a test `MCPServer` resource:

```bash
kubectl apply -f - <<EOF
apiVersion: mcp.x-k8s.io/v1
kind: MCPServer
metadata:
  name: test-server
  namespace: default
spec:
  source:
    type: ContainerImage
    containerImage:
      ref: quay.io/containers/kubernetes_mcp_server:latest
  config:
    port: 8080
EOF
```

For an MCP server image in a private registry, create an image pull Secret in
the same namespace and reference it from the `ContainerImage` source. The
optional `pullPolicy` field accepts `Always`, `IfNotPresent`, or `Never`.

```yaml
spec:
  source:
    type: ContainerImage
    containerImage:
      ref: registry.example.com/team/mcp-server:v1
      pullPolicy: IfNotPresent
      imagePullSecrets:
        - name: registry-credentials
```

### 3. Verify the Deployment

Check that the operator created the resources:

```bash
# View the MCPServer status
kubectl get mcpservers
kubectl get mcpserver test-server -o yaml

# Verify the Deployment was created
kubectl get deployment test-server

# Verify the Service was created
kubectl get service test-server

# Verify the NetworkPolicy was created
kubectl get networkpolicy test-server

# Check the pod is running
kubectl get pods -l mcp-server=test-server
```

Expected output from `kubectl get mcpservers`:
```
NAME          ACCEPTED   AVAILABLE   VERIFIED   WORKLOAD                                          PORT   ADDRESS                                               AGE
test-server   True       True        True       quay.io/containers/kubernetes_mcp_server:latest    8080   http://test-server.default.svc.<cluster-domain>:8080/mcp   1m
```

The `ADDRESS` column shows the Service URL that other workloads can use to connect to the MCP server. These examples use Kubernetes' default `cluster.local` DNS domain; start the manager with `--cluster-domain=<your-domain>` when the cluster uses a different domain. When gateway integration supplies an external URL, it appears here instead.

The status includes conditions and the service address for easy discovery:

```yaml
status:
  deploymentName: test-server
  serviceName: test-server
  address:
    url: http://test-server.default.svc.<cluster-domain>:8080/mcp
  conditions:
    - type: Accepted
      status: "True"
      reason: Valid
    - type: Available
      status: "True"
      reason: Available
```

### 4. Test the Service

Port-forward to test connectivity:

```bash
kubectl port-forward service/test-server 8080:8080
```

Then in another terminal:
```bash
# Test the health endpoint
curl http://localhost:8080/healthz

# Test the MCP endpoint
curl http://localhost:8080/mcp
```

You should see a response from the MCP server.

### 5. Uninstall (Optional)

To remove the CRDs and operator:

```bash
# If you installed from the release
kubectl delete -f https://github.com/kubernetes-sigs/mcp-lifecycle-operator/releases/latest/download/install.yaml

# If you deployed from source
make undeploy
make uninstall
```

## Examples

For more examples, see the [examples/](./examples/) directory:

- **[kubernetes-mcp-server](./examples/kubernetes-mcp-server/)** - Deploy the Kubernetes MCP Server with basic and ConfigMap-based configurations
- **[everything-mcp-server](./examples/everything-mcp-server/)** - Deploy the Everything MCP Server
- **[gateway-integration](./examples/gateway-integration/)** - Expose an MCP server through a gateway

## Code Mode (experimental)

Code mode lets an agent submit a script that composes many MCP tool calls at
once. The script runs in an isolated sandbox and only the final result is
returned, instead of the agent round-tripping every individual tool call.

An `MCPToolset` binds a set of `MCPServer` resources and, once reconciled,
publishes a `status.executeEndpoint`. Kubernetes stays the control plane for
the MCP servers, and [OpenShell](https://github.com/ai-openshell/openshell) is
the control plane for code execution. The operator reconciles only the
long-lived dispatcher. The dispatcher calls the OpenShell gateway API for each
execution, so the operator is never on the per-execution path.

**Prerequisites:** run an OpenShell gateway that the dispatcher can reach.
Configure the operator with `--dispatcher-image` and `--runner-image` pointing
to the images built by `make docker-build-dispatcher` and
`make docker-build-runner`, respectively. Create a Secret with the gateway
settings in the code-mode namespace and pass its name in
`--openshell-config-secret`. The code-mode namespace is the operator namespace
unless you set `--code-mode-namespace`. See the
[OpenShell executor notes](./internal/codemode/openshell/README.md) for the
Secret keys and the sandbox policy.

```bash
kubectl -n mcp-lifecycle-operator-system create secret generic openshell-gateway \
  --from-file=address --from-file=ca.crt --from-file=tls.crt --from-file=tls.key
```

Changing the gateway Secret data or replacing the Secret rolls each dispatcher
whose MCP servers are resolved and whose endpoints are unchanged. During the
rollout, the toolset reports `Ready=False` and clears its published execute
endpoint until the new dispatcher is available. The existing dispatcher may still
serve requests through its Service during that time. If a server is unresolved
when the gateway configuration changes, the controller stops the dispatcher and waits
for all servers to resolve before creating a replacement. Editing a backend
binding alone applies to its toolset. On upgrade, the controller replaces the
old Secret resource version recorded on dispatcher Pods with a content revision,
so existing dispatchers reconcile once as if the gateway configuration changed.

The dispatchers of all toolsets run in the code-mode namespace, because the
gateway identity in that Secret can create sandboxes with any policy and run
commands in every sandbox of its OpenShell workspace. Do not grant tenants
access to that namespace. Toolsets report `Ready=False` with reason
`OpenShellConfigMissing` while the Secret is not configured or missing. Under
`--network-policy-default-posture=restricted`, the operator lets the dispatcher
of a toolset and the OpenShell supervisor pods in the sandbox namespace
(`--openshell-sandbox-namespace`, default `openshell`) reach the MCP servers that
the toolset lists when those servers leave `spec.network.ingressFrom` unset. If
a listed server sets `spec.network.ingressFrom`, include the required dispatcher
and OpenShell supervisor peers in its ingress rules.

Before moving Code Mode to another namespace or changing the OpenShell gateway
address or workspace, delete the existing `MCPToolset` objects while the operator
still uses the original configuration. Keep the old gateway and its Secret
available until the toolsets finish deleting. Then apply the new configuration
and re-create the toolsets.

```bash
kubectl apply -f examples/mcptoolset-ops.yaml
kubectl -n codemode wait --for=condition=Ready mcptoolset/ops-toolset
kubectl -n codemode get mcptoolset ops-toolset -o jsonpath='{.status.executeEndpoint}'
```

- Example: **[mcptoolset-ops.yaml](./examples/mcptoolset-ops.yaml)**

Use this experimental feature in a trusted cluster environment. The dispatcher
accepts requests from clients that can reach its Service. Unbound backends must
accept unauthenticated MCP requests from the dispatcher and runner. For
authenticated HTTPS backends, configure an
[OpenShell provider binding](./internal/codemode/openshell/README.md#experimental-backend-credentials).
OpenShell runs each execution in a fresh sandbox with a default-deny network policy that
allows only the toolset's MCP servers.

Each dispatcher periodically sweeps orphaned sandboxes for its toolset. When a
toolset is deleted, the controller stops its dispatcher and starts a cleanup Job
in the code-mode namespace. The Job uses the dispatcher image and gateway Secret
to remove the toolset's remaining sandboxes. The toolset stays terminating until
the Job succeeds. If the gateway is unavailable, the controller retries cleanup
after it recovers.

## Development

### Prerequisites

- Go 1.26+

### Building

```bash
# Generate code and manifests
make manifests generate

# Build binary
make build

# Run unit tests
make test

# Run e2e tests (requires Kind)
make deploy-test-e2e   # creates Kind cluster, builds image, deploys operator
make test-e2e          # runs e2e tests against the cluster
make cleanup-test-e2e  # tears down the Kind cluster
```

## Community, discussion, contribution, and support

This project is part of Kubernetes [SIG Apps](https://github.com/kubernetes/community/blob/main/sig-apps/README.md).

Learn how to engage with the Kubernetes community on the [community page](http://kubernetes.io/community/).

You can reach the maintainers of this project at:

- [Slack channel](https://kubernetes.slack.com/messages/sig-apps)
- [Mailing List](https://groups.google.com/a/kubernetes.io/g/sig-apps)

### Code of conduct

Participation in the Kubernetes community is governed by the [Kubernetes Code of Conduct](code-of-conduct.md).
