# Production readiness

The MCP Lifecycle Operator ships with defaults tuned for a fast getting-started experience: permissive network access, an allow-all egress posture for managed pods, and simple examples that skip external dependencies such as cert-manager. Those defaults are deliberately *not* what you want in production.

This page is aimed at **platform and cluster operators**. It is a hub that gathers the hardening and day-2 topics the operator supports, grouped by category. Each category links out to the detailed page where one already exists, and covers the configuration inline where it does not.

!!! note
    These settings are independent - adopt them incrementally. Nothing here changes the operator's default behaviour; you opt in per concern.

## Readiness checklist

| Area | Default | Production recommendation | Details |
| --- | --- | --- | --- |
| Managed-pod network isolation | Ingress open to any pod; egress allow-all | Restrict `spec.network.ingressFrom` / `egressTo` | [Network isolation](#network-isolation) |
| Gateway exposure | ClusterIP Service per server | Shared gateway via `httproute` or `kuadrant` | [Gateway integration](#gateway-integration) |
| TLS posture | Go defaults | Pin `TLS_MIN_VERSION` / groups to policy | [TLS & transport security](#tls-transport-security) |
| Metrics endpoint | Served over HTTPS on `8443` | Scrape over TLS; avoid `insecureSkipVerify` | [Metrics & monitoring security](#metrics-monitoring-security) |
| Operator hardening | Non-root, read-only rootfs, all caps dropped | Keep the shipped `securityContext`; scope RBAC | [Operator hardening](#operator-hardening) |
| Availability & resources | 1 replica, modest requests/limits | Size for load; plan storage migrations | [Availability & operations](#availability-operations) |

## Network isolation

The operator creates a `NetworkPolicy` for every managed MCP server pod. Out of the box that policy allows **any pod in the cluster** to reach the server port and lets the server pod egress **anywhere**. For production, and to align with the NSA CSI MCP Security guidance on designing for boundaries, restrict both directions through `spec.network`.

For an [existing workload referenced through `workloadRef`](../guides/byo.md), the operator does not create a NetworkPolicy and `spec.network` is rejected. Manage isolation separately and permit the operator's endpoint verification traffic, along with required client and gateway traffic.

```yaml
apiVersion: mcp.x-k8s.io/v1
kind: MCPServer
metadata:
  name: my-mcp-server
  namespace: default
spec:
  # ...
  network:
    # Only pods in the server's namespace carrying this label may reach it.
    # Add a namespaceSelector to admit clients from other namespaces.
    ingressFrom:
      - podSelector:
          matchLabels:
            role: mcp-client
    # The server pod may only egress to this CIDR on 443/TCP.
    egressTo:
      - ipBlock:
          cidr: 10.0.0.0/8
    egressPorts:
      - port: 443
        protocol: TCP
```

| Field | Effect when set | Effect when empty (default) |
| --- | --- | --- |
| `network.ingressFrom` | Only the listed `NetworkPolicyPeer`s can reach the server port | Any pod in the cluster can connect |
| `network.egressTo` | Server pod may only reach the listed destinations | Egress to all destinations allowed |
| `network.egressPorts` | Restricts egress to the listed ports | All ports allowed to whatever `egressTo` permits |
| `network.dnsEgressPeer` | Scopes the automatic DNS rule to a specific destination | DNS (ports 53 and 5353) allowed to any destination |

!!! warning "NetworkPolicies are additive"
    These rows describe only the policy the operator manages. Kubernetes unions every NetworkPolicy that selects a pod, so another policy in the namespace can still admit broader ingress or egress than what you configure here. Audit the other policies that select the server pod when you rely on these restrictions.

!!! warning "Default egress is allow-all (unrestricted outbound)"
    When an MCPServer sets neither `egressTo` nor `egressPorts`, the managed policy declares `Egress` in `policyTypes` with a single empty rule (`egress: [{}]`), which permits **unrestricted outbound traffic** to any destination on any port. This is the default because MCP servers commonly need to reach arbitrary external endpoints (the APIs they front), and standard Kubernetes NetworkPolicy cannot select DNS names or reliably represent dynamically addressed destinations - a narrower default rule would break legitimate traffic. Because NetworkPolicies are additive, another policy cannot narrow an allow-all rule; only a separate network control can. To restrict a server's outbound traffic, set `spec.network.egressTo` / `egressPorts` (which also documents the intended destinations), or govern egress with a dedicated network control outside this operator.

!!! warning "DNS is always permitted when egress is restricted"
    As soon as `egressTo` or `egressPorts` is set, the operator prepends an egress rule allowing UDP and TCP ports `53` and `5353` so pods can still resolve names (some distributions run cluster DNS pods on `5353` behind the `53` Service port, and NetworkPolicy is evaluated against the pod port). Use `dnsEgressPeer` to narrow that rule to your cluster's DNS service. `dnsEgressPeer` on its own does **not** activate egress restrictions.

!!! warning "Restricted default posture only admits the operator and the gateway"
    The operator can be started with `--network-policy-default-posture=restricted`. Under that posture an MCPServer that omits `spec.network.ingressFrom` gets a deny-by-default ingress policy instead of the open default. The policy only admits the operator's own pods (needed for the MCP handshake) and, for gateway-routed servers, the sources the gateway provider reports in the `MCPGatewayBinding` `status.ingressSources`: the Gateway namespace for `httproute`, and the extension (broker) and Gateway namespaces for `kuadrant`. The gateway's data-plane pods therefore have to run in the Gateway namespace. This is the default for Istio-based gateways (including OpenShift). Envoy Gateway runs them in its controller namespace by default, so enable its [Gateway Namespace Mode](https://gateway.envoyproxy.io/docs/tasks/operations/gateway-namespace-mode/) (use v1.9.5 on the 1.9 line or v1.10.1+ on the 1.10 line, which fix [GHSA-f4q8-qv6f-hp9j](https://github.com/envoyproxy/gateway/security/advisories/GHSA-f4q8-qv6f-hp9j) in that mode) or set `ingressFrom` on the MCPServer. An explicit `ingressFrom` replaces all of these derived peers, so it must list the operator pods and every gateway source that has to reach the server.

    The derived peers use a `namespaceSelector` alone, so every pod in the admitted namespace can reach the MCP server port - not just the gateway's data-plane pods. In shared namespaces where untrusted workloads run alongside the gateway, set an explicit `ingressFrom` with both `namespaceSelector` and `podSelector` to limit access to the intended pods.

    The policy only takes effect where a NetworkPolicy-enforcing network plugin (CNI) is installed - without one it has no effect and untrusted pods can still reach the server. It is also **additive** with other NetworkPolicies: Kubernetes unions the ingress rules of every policy that selects the pod, so the restriction here does not override an allow rule from another applicable policy. This flag only changes the default for *unconfigured* dimensions; an explicit `spec.network` value is always honored regardless of posture.

!!! note "Observing the effective posture"
    The open default is not silent. When the operator starts with the default `--network-policy-default-posture=open`, it logs a `WARNING:` advisory noting that servers without `ingressFrom` are reachable from any namespace and pointing at the restricted alternative. Independently of the flag, every MCPServer with an operator-managed workload reports its applied posture in the `NetworkPolicyRestricted` status condition: `status: "True"` (reason `Restricted`) once both ingress sources and egress are constrained, and `status: "False"` (reason `Unrestricted`, `IngressUnrestricted`, or `EgressUnrestricted`) while either direction is still open. Watch that condition (`kubectl get mcpserver -o jsonpath='{.status.conditions}'`) to find servers still running with open ingress. The condition is informational and never gates readiness.

Peers use the standard Kubernetes `NetworkPolicyPeer` shape (`podSelector`, `namespaceSelector`, `ipBlock`); `ipBlock` cannot be combined with the selector fields. These constraints are checked during **reconciliation**, not by an admission webhook: an MCPServer with an invalid CIDR is still admitted by the API server and then reports a `ValidationError` status condition, so validate config before applying rather than relying on `kubectl apply` to reject it.

## Gateway integration

Each MCP server is backed by a `ClusterIP` Service, reachable only from inside the cluster. To let clients outside the cluster reach servers through a shared ingress point - instead of wiring up external exposure per server - route them through a gateway. The operator ships two providers:

- **`httproute`** - the [Kubernetes Gateway API](https://gateway-api.sigs.k8s.io/).
- **`kuadrant`** - the [Kuadrant MCP Gateway](https://docs.kuadrant.io/latest/mcp-gateway/). The provider creates the `HTTPRoute` and `MCPServerRegistration` that route MCP traffic through the gateway; it does **not** create `AuthPolicy` or `RateLimitPolicy` resources (configure those separately - see the tip below).

Set `spec.gateway.provider` and the operator manages an `MCPGatewayBinding` for you. Both providers **require** `spec.gateway.configRef` pointing at a ConfigMap with the gateway details; reconciliation fails without it. See the full **[Gateway Integration guide](../guides/gateway.md)** for provider configuration and examples.

!!! tip
    For internet-facing deployments prefer the `kuadrant` provider, but expose an MCP server only after the applicable `AuthPolicy` and `RateLimitPolicy` resources are configured and verified at the gateway. Remember to supply its required `configRef`.

## TLS & transport security

The controller manager serves its webhook and metrics endpoints over TLS, and opens an outbound TLS connection to each managed server to verify the MCP handshake. Both surfaces read the same profile from `TLS_MIN_VERSION`, `TLS_CIPHER_SUITES`, and `TLS_GROUPS`.

### Custom cluster DNS domains

The operator uses `cluster.local` by default when constructing the in-cluster MCP Service URL. Clusters that use a different DNS domain must pass the domain to the manager, for example:

```text
--cluster-domain=cozy.local
```

The value must be a DNS subdomain, without a URL scheme, credentials, port, path, query, or fragment. The manager rejects invalid values at startup before connecting to Kubernetes. Surrounding whitespace, letter case, and a single trailing DNS root dot are normalized; an empty value uses `cluster.local`.

The same value is used for handshake verification and for the published `status.address.url` when no gateway address overrides it. If a registered gateway supplies an address, that gateway address is published instead. Configure it on the manager Deployment before creating MCPServers on a custom-domain cluster.

In production, pin these to your organization's crypto policy (or let a platform TLS profile such as an OpenShift `TLSSecurityProfile` supply them) instead of relying on Go defaults. The outbound client path enforces a TLS 1.2 floor that a permissive profile cannot lower.

See the **[TLS configuration page](tls.md)** for the full variable reference, TLS 1.3 named groups, and post-quantum (`X25519MLKEM768`) availability.

## Metrics & monitoring security

The operator exposes Prometheus metrics over HTTPS on port `8443`. In production:

- Scrape the endpoint **over TLS** and provision the scraper with the CA so you can drop `insecureSkipVerify: true` from any `ServiceMonitor`/`PodMonitor`. cert-manager is the usual way to issue the serving certificate.
- Restrict who can reach `8443` (RBAC on the metrics reader, and/or a NetworkPolicy on the operator namespace).

See the **[Metrics page](metrics.md)** for the full list of exposed metrics and their labels.

## Operator hardening

The shipped controller Deployment already runs the manager container with a locked-down container-level `securityContext` (under `spec.template.spec.containers[]`) - keep it:

```yaml
securityContext:
  allowPrivilegeEscalation: false
  readOnlyRootFilesystem: true
  runAsNonRoot: true
  capabilities:
    drop:
      - ALL
  seccompProfile:
    type: RuntimeDefault
```

Additional hardening for production:

- **RBAC** - the operator installs with the ClusterRole it needs to manage MCP servers cluster-wide. If you run it scoped to specific namespaces, tighten the role bindings accordingly and review the granted verbs against your least-privilege baseline. The ClusterRole also grants cluster-wide `get;list;watch` on `secrets` and `configmaps` - see [Cluster-wide Secret and ConfigMap access](#cluster-wide-secret-and-configmap-access).
- **Namespace isolation** - apply a NetworkPolicy to the operator's own namespace so only your monitoring stack can reach the metrics port.
- **Image provenance** - pin the operator image by digest and verify signatures where your supply-chain policy requires it.

### Cluster-wide Secret and ConfigMap access

The operator's ClusterRole grants cluster-wide `get;list;watch` on `secrets` and `configmaps`. This cannot be narrowed: MCPServers may live in any namespace, so the role cannot be namespace-scoped, and the operator watches Secret and ConfigMap metadata for drift, which requires `list;watch` (Kubernetes RBAC cannot scope `list`/`watch` by label or field). Treat the operator namespace as privileged.

- **Blast radius** - a compromised operator token can `get`/`list` Secrets and ConfigMaps cluster-wide.
- **Caching** - Secret and ConfigMap *contents* are never held in the operator cache: both are read uncached via the API reader, and only their metadata is watched to trigger reconciles on drift. Pods are the only object type given a dedicated content cache, and it is label-scoped to managed Pods and stripped to the fields diagnostics need (see `internal/controller/cache.go`).
- **Compensating controls** - restrict and network-isolate the operator namespace, keep the shipped restricted `securityContext` (above), and audit access to the operator ServiceAccount.

## Availability & operations

- **Replicas & resources** - the operator ships with a single replica and modest requests/limits (`cpu: 10m` / `memory: 128Mi` requests, `cpu: 500m` / `memory: 512Mi` limits). Size these for the number of managed servers in your cluster and load-test before committing to limits; see [Performance testing](#performance-testing).
- **Storage-version migrations** - when upgrading across API storage versions, drive the migration deliberately rather than relying on lazy conversion. See the **[Storage Version Migration page](storage-version-migration.md)**.

### MCP server rollout strategy

For operator-managed Deployments, use `spec.runtime.strategy` to configure
`RollingUpdate` or `Recreate`. For example:

```yaml
spec:
  runtime:
    strategy:
      type: RollingUpdate
      rollingUpdate:
        maxSurge: 1
        maxUnavailable: 0
```

`maxSurge` and `maxUnavailable` accept non-negative integers or percentage strings
such as `"25%"`. The percentage for `maxUnavailable` cannot exceed `100%`, and
the two values cannot both be zero. Unspecified rolling-update values default
to `25%`; an unspecified type defaults to `RollingUpdate`.

To terminate the old pods before creating replacements during a rollout, set
`type: Recreate` and omit `rollingUpdate`. Removing `strategy` restores
`RollingUpdate` with both values at `25%`. The operator reconciles strategy
changes on the managed Deployment, including correcting manual changes.

When `spec.workloadRef` is set, configure the rollout strategy directly on the
referenced workload. Combining `workloadRef` with `runtime.strategy` is rejected.

These settings control Kubernetes rollout behavior. They do not implement
MCP session draining or guarantee uninterrupted sessions.

### Performance testing

Sizing and scaling recommendations should be backed by load and stress testing (operator under many managed servers, CPU/memory under load). This is tracked upstream and is not yet part of this guide.

## Further reading

- NSA/CISA Cybersecurity Information Sheet on MCP security - the boundary and hardening recommendations this guide draws on.
- [Gateway Integration guide](../guides/gateway.md)
- [TLS configuration](tls.md) · [Metrics](metrics.md) · [Storage Version Migration](storage-version-migration.md)
