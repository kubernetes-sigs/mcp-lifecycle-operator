# Metrics

The MCP Lifecycle Operator exposes **Prometheus** metrics from the **controller manager** (the operator Deployment that reconciles `MCPServer` resources). Metrics include those registered by [controller-runtime](https://book.kubebuilder.io/reference/metrics.html) (for example workqueues and the Kubernetes API client) and **custom `mcpserver_*` series** documented below.

This page is aimed at **platform and cluster operators** who scrape Prometheus and tune alerting—not at authors of `MCPServer` manifests alone.

## Metrics endpoint

Metrics are exposed over **HTTPS** at path **`/metrics`** on **port `8443`** on the controller manager metrics **Service**.

After a typical install from the [release `install.yaml`](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/releases/latest), scrape:

[https://mcp-lifecycle-operator-controller-manager-metrics-service.mcp-lifecycle-operator-system.svc:8443/metrics](https://mcp-lifecycle-operator-controller-manager-metrics-service.mcp-lifecycle-operator-system.svc:8443/metrics)

Adjust the Service name and namespace if you change the Kustomize `namePrefix` / `namespace` when deploying.

### Tuning the metrics listen address (advanced)

If you installed from the [release `install.yaml`](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/releases/latest), metrics are already available on **`:8443`** with HTTPS—you can use the scrape URL above and skip this section.

If you **customize the operator Deployment**, check how the manager container sets its `args`. The repository’s sample patch shows what a typical install uses:

[`config/default/manager_metrics_patch.yaml`](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/config/default/manager_metrics_patch.yaml)

Those `args` correspond to the following flags:

| Flag | Default | Description |
| --- | --- | --- |
| `--metrics-bind-address` | `0` (disabled) | Address to serve metrics on. Set to **`:8443`** for HTTPS or **`:8080`** for HTTP. The sample patch above [sets this to `:8443`](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/config/default/manager_metrics_patch.yaml). |
| `--metrics-secure` | `true` | Serve metrics over HTTPS. Set to **`false`** for plain HTTP. |

## Custom metrics

Custom metrics use the Prometheus namespace **`mcpserver`** (exported names start with **`mcpserver_`**).

| Metric | Type | Description |
| --- | --- | --- |
| `mcpserver_condition_info` | gauge | Current **Accepted** / **Available** / **Verified** condition snapshot per `MCPServer`. Value is always `1`; filter by labels. |
| `mcpserver_validation_failures_total` | counter | Total permanent configuration validation failures (reason label currently `Invalid`). |
| `mcpserver_deployment_failures_total` | counter | Total failures when reconciling the workload Deployment (`reason` is currently `ReconcileError`). |
| `mcpserver_service_failures_total` | counter | Total failures when reconciling the Service (`reason` is currently `ReconcileError`). |
| `mcpserver_networkpolicy_failures_total` | counter | Total failures when reconciling the NetworkPolicy (`reason` is currently `ReconcileError`). |
| `mcpserver_gateway_binding_failures_total` | counter | Total failures when reconciling the MCPGatewayBinding (`reason` is currently `ReconcileError`). |
| `mcpserver_reconcile_phase_duration_seconds` | histogram | Duration of reconciliation phases **validation**, **deployment**, **service**, **networkpolicy**, and **gatewaybinding** (seconds; default Prometheus histogram buckets). |
| `mcpserver_handshake_total` | counter | Total MCP handshake outcomes per `MCPServer`, broken down by `result`. |
| `mcpserver_handshake_duration_seconds` | histogram | Duration of MCP handshake operations in seconds (buckets: 0.1, 0.25, 0.5, 1, 2.5, 5, 10). |
| `mcpserver_capability_changes_total` | counter | Total MCP server capability changes detected between reconcile generations. |

### Labels for `mcpserver_condition_info`

| Label | Description |
| --- | --- |
| `name` | `MCPServer` name |
| `namespace` | `MCPServer` namespace |
| `type` | Condition type: `Accepted`, `Available`, or `Verified` |
| `status` | `True`, `False`, or `Unknown` |
| `reason` | Condition reason (intended to mirror `.status.conditions[]`; see [Gauge versus API status](#gauge-versus-api-status)) |

Only one active series exists per `(name, namespace, type)`. On delete, both gauge series and **`*_failures_total` counter series** for that object are removed from the exporter.

**Typical reasons**

| `type` | Typical `reason` values | `status` notes |
| --- | --- | --- |
| `Accepted` | `Valid`, `Invalid` | Usually `True` or `False` |
| `Available` | `Available`, `ConfigurationInvalid`, `WorkloadUnavailable`, `ServiceUnavailable`, `NetworkPolicyUnavailable`, `ScaledToZero`, `Initializing`, `GatewayNotRegistered` | May be `Unknown` (for example `Initializing` while the Deployment has not reported conditions yet) |
| `Verified` | `Verified`, `NotVerified`, `EndpointUnavailable` | Handshake / endpoint verification state |

### Gauge versus API status

In rare cases the **`mcpserver_condition_info` gauge** can **diverge** from what you see in **`MCPServer.status.conditions`**. When investigating correctness, treat **`MCPServer.status` as the source of truth**.

- **Permanent validation error** — `Available` / `ConfigurationInvalid` may appear in the API only after a successful status write, while the gauge updated earlier or on a different path.
- **MCP handshake** — after `Available`, a failed handshake can set status to `MCPEndpointUnavailable` without a second gauge update in the same reconcile.

**Example queries**

```promql
sum by (namespace, type, status, reason) (mcpserver_condition_info)
```

```promql
sum by (reason) (mcpserver_condition_info{type="Available", status="False"})
```

```promql
sum(rate(mcpserver_validation_failures_total[5m])) by (namespace)
```

```promql
histogram_quantile(
  0.99,
  sum(rate(mcpserver_reconcile_phase_duration_seconds_bucket[5m])) by (le, phase)
)
```

```promql
sum(rate(mcpserver_handshake_total{result="failure"}[5m])) by (namespace, name)
```

```promql
histogram_quantile(
  0.99,
  sum(rate(mcpserver_handshake_duration_seconds_bucket[5m])) by (le)
)
```

### Labels for `mcpserver_handshake_total`

| Label | Description |
| --- | --- |
| `name` | `MCPServer` name |
| `namespace` | `MCPServer` namespace |
| `result` | Handshake outcome (see below) |

**`result` values**

| Value | Meaning |
| --- | --- |
| `success` | Handshake completed and the server returned valid MCP capabilities. |
| `failure` | Handshake failed (server unreachable, protocol error, timeout, etc.). |
| `auth_skip` | Server returned an HTTP auth error (401/403); treated as reachable without completing the handshake. |
| `skip` | Handshake was skipped because the endpoint was already verified for the current generation. |

### Labels for `mcpserver_handshake_duration_seconds`

| Label | Description |
| --- | --- |
| `name` | `MCPServer` name |
| `namespace` | `MCPServer` namespace |

Duration is recorded for every handshake attempt (success, failure, or auth_skip) but not for skipped handshakes.

### Labels for `mcpserver_capability_changes_total`

| Label | Description |
| --- | --- |
| `name` | `MCPServer` name |
| `namespace` | `MCPServer` namespace |

**Example query**

```promql
sum(rate(mcpserver_capability_changes_total[5m])) by (name, namespace)
```

### Labels for failure counters (`mcpserver_*_failures_total`)

`mcpserver_validation_failures_total`, `mcpserver_deployment_failures_total`, `mcpserver_service_failures_total`, and `mcpserver_networkpolicy_failures_total` share the **same label set**:

| Label | Description |
| --- | --- |
| `name` | `MCPServer` name |
| `namespace` | `MCPServer` namespace |
| `reason` | Depends on which counter (see below) |

**`reason` values**

- **`mcpserver_validation_failures_total`** — permanent validation errors currently use `Invalid`.
- **`mcpserver_deployment_failures_total`**, **`mcpserver_service_failures_total`**, **`mcpserver_networkpolicy_failures_total`**, and **`mcpserver_gateway_binding_failures_total`** — currently `ReconcileError` when the corresponding reconcile step returns an error.

### Labels for `mcpserver_reconcile_phase_duration_seconds`

| Label | Description |
| --- | --- |
| `phase` | Reconciliation phase: `validation`, `deployment`, `service`, `networkpolicy`, or `gatewaybinding` |

Histogram time series use the usual `_bucket`, `_sum`, and `_count` suffixes for quantiles and averages.

## Prometheus Operator

If you use the [Prometheus Operator](https://github.com/prometheus-operator/prometheus-operator), apply a `ServiceMonitor` that selects the controller-manager metrics Service. Example:

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: controller-manager-metrics-monitor
  namespace: mcp-lifecycle-operator-system   # namespace where the operator runs
  labels:
    control-plane: controller-manager
    app.kubernetes.io/name: mcp-lifecycle-operator
spec:
  endpoints:
    - path: /metrics
      port: https
      scheme: https
      # Keep MCPServer namespace labels; required for dashboard MCPServer filters.
      honorLabels: true
      bearerTokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token
      tlsConfig:
        insecureSkipVerify: true   # tighten for production (e.g. cert-manager); see repo sample
  selector:
    matchLabels:
      control-plane: controller-manager
      app.kubernetes.io/name: mcp-lifecycle-operator
```

The repository maintains the full sample at [`config/prometheus/monitor.yaml`](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/config/prometheus/monitor.yaml). Wire it into your install by uncommenting the **`[PROMETHEUS]`** resource (`../prometheus`) in [`config/default/kustomization.yaml`](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/config/default/kustomization.yaml), or apply an equivalent manifest alongside kube-prometheus-stack. Add labels your Prometheus `ServiceMonitor` selector expects (for example `release: prometheus`).

## Grafana dashboard

The repository ships an example Grafana dashboard at [`config/grafana/mcp-lifecycle-operator.json`](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/config/grafana/mcp-lifecycle-operator.json). It visualizes:

- **Overview** — `MCPServer` count, reconciliation success rate, error rate, and P95 latency
- **Reconciliation** — duration heatmap, rate by result, requeue rate, and per-phase latency
- **Resource health** — Accepted/Available condition breakdown and deployment, Service, NetworkPolicy, and gateway binding failure rates
- **Validation** — validation failures by reason
- **Performance** — operator CPU/memory, active reconcile workers, and API server request rate

Panels use only metrics that the operator exports today: custom `mcpserver_*` series, controller-runtime `controller_runtime_*` series, and standard Go/process metrics (`process_cpu_seconds_total`, `process_resident_memory_bytes`, `rest_client_requests_total`). Ensure your Prometheus scrape config collects the controller-manager `/metrics` endpoint so these series are available. ConfigMap/Secret watch metrics from early design notes are **not** included because they are not implemented.

Performance panels scope `process_*` and `rest_client_*` queries by operator namespace when Prometheus adds Kubernetes labels during scrape (for example via `ServiceMonitor`). If you scrape the raw `/metrics` endpoint without relabeling, select **All** for the **Operator namespace** dashboard variable. MCPServer resource panels are filtered by the **MCPServer namespace** variable (sourced from `mcpserver_condition_info` labels; defaults to all namespaces). The sample `ServiceMonitor` sets `honorLabels: true` so metric `namespace` labels (the `MCPServer` namespace) are not renamed to `exported_namespace`.

To allow Prometheus pods to reach the metrics port when the controller NetworkPolicy is enabled, label the scrape namespace with `metrics: enabled` (see [`config/network-policy/allow-metrics-traffic.yaml`](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/config/network-policy/allow-metrics-traffic.yaml)).

### Import via Grafana UI

1. Open your Grafana instance and go to **Dashboards → New → Import**.
2. Upload [`config/grafana/mcp-lifecycle-operator.json`](https://github.com/kubernetes-sigs/mcp-lifecycle-operator/blob/main/config/grafana/mcp-lifecycle-operator.json), or open that file and paste its JSON contents into Grafana’s JSON input. Grafana’s URL field accepts Grafana.com dashboard IDs/URLs, not a raw GitHub file URL.
3. Select your Prometheus data source when prompted (the dashboard uses a **Datasource** template variable).
4. Save the dashboard.

This follows the same **raw JSON + manual import** pattern used by [node-feature-discovery](https://github.com/kubernetes-sigs/node-feature-discovery/blob/master/docs/deployment/metrics.md) and the [Kubebuilder Grafana plugin](https://book.kubebuilder.io/plugins/available/grafana-v1-alpha.html).

### Provision with Grafana sidecar (optional)

If you run Grafana with the [kiwigrid sidecar](https://github.com/grafana/helm-charts/tree/main/charts/grafana) (for example via [kube-prometheus-stack](https://github.com/prometheus-community/helm-charts/tree/main/charts/kube-prometheus-stack)), apply the labeled ConfigMap **in the same namespace Grafana runs in** (the sidecar watches its own namespace by default) from a checkout of this repository:

```bash
git clone https://github.com/kubernetes-sigs/mcp-lifecycle-operator.git
cd mcp-lifecycle-operator
kubectl apply -k config/grafana/ -n monitoring   # use your Grafana namespace
```

The Kustomize overlay sets `grafana_dashboard: "1"` and `grafana_folder: MCP Lifecycle Operator`, matching conventions from [Strimzi](https://github.com/strimzi/strimzi-kafka-operator) and kube-prometheus-stack. The `grafana_folder` annotation requires Grafana Helm values `sidecar.dashboards.folderAnnotation: grafana_folder` and `sidecar.dashboards.provider.foldersFromFilesStructure: true`; otherwise dashboards import successfully but may appear in the default folder.

## Next steps

- **[Introduction](../introduction.md)** — Architecture and `MCPServer` overview (including status conditions)
- **[Quickstart](../guides/quickstart.md)** — Deploy an MCP server and inspect status
- **[Contributing](../contributing/index.md)** — How to contribute
