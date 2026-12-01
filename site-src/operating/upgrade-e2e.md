# Upgrade E2E tests

The upgrade E2E tests sample workload availability while the operator is upgraded, and check that custom resource changes made before and after the upgrade are applied and remain usable. Run the complete upstream scenario with `make test-upgrade`.

## Run on an isolated cluster

Requirements: Go, Git, Docker or a compatible container runtime, Kind, kubectl, and network access to container registries and required release assets.

```sh
make test-upgrade
```

The target creates a **fresh, dedicated Kind cluster** and uses an isolated kubeconfig at `bin/upgrade.kubeconfig` by default. It installs cert-manager before running the tests. The cluster is retained after the test run for inspection.

You can override the cluster name and kubeconfig path:

```sh
make test-upgrade \
  UPGRADE_KIND_CLUSTER=my-operator-upgrade \
  UPGRADE_KUBECONFIG=/path/to/isolated.kubeconfig
```

The target refuses to reuse an existing cluster. Delete the cluster before rerunning, or choose a different name:

```sh
kind delete cluster --name mcp-lifecycle-operator-upgrade
```

Use a fresh, isolated cluster only. Do not run these tests against a shared, development, or production cluster.

## Execution profiles

The reusable upgrade package provides three explicit profiles:

| Profile | Responsibility |
|---|---|
| `upgrade` | Run base installation, workload preparation, continual checks, the upgrade, post-checks, and cleanup in one process. |
| `pre-upgrade` | Prepare and check workloads, save their baseline to a ConfigMap, and leave them alive. |
| `post-upgrade` | Load the saved baseline, check the original workloads, and clean up owned fixtures. |

`make test-upgrade` selects `upgrade` and configures the Go parallel slots required by continual subtests. A direct invocation of that profile needs a positive test timeout and at least one parallel slot per continual check plus one for the upgrade flow. The live modes are not selected by an unprofiled test run. Do not use partial test, Feature, or assessment filters to run pieces of an upgrade scenario.

### Separate platform hooks

Platform CI can include the same upgrade package in its test image and invoke it around an externally managed upgrade:

```sh
e2e-image -profile=pre-upgrade
# The platform pipeline upgrades the installation.
e2e-image -profile=post-upgrade
```

Both calls must use the same isolated test cluster, state location, and `UPGRADE_TEST_RUN_ID`. The pipeline supplies an identifier unique to this upgrade attempt independently to both processes. The state location defaults to ConfigMap `default/mcp-upgrade-test-state`; configure it with `UPGRADE_TEST_STATE_NAMESPACE` and `UPGRADE_TEST_STATE_NAME` when needed. That namespace must already exist and permit the required ConfigMap operations. It is separate from the run-owned workload namespace.

The post hook fails if the saved baseline is missing, incompatible, or belongs to another run. It never creates replacement workloads or captures a new baseline to make the checks pass. Existing prepared state is not overwritten; repeating a partially completed hook is not an automatic resume operation.

These hooks prove before/after behaviour and workload survival, not availability in the gap between processes. A full platform run can additionally sample throughout the upgrade when a platform installer is registered.

Existing image setup, including prewarming and DSC management, may still run. Configure namespace cleanup so it does not remove the retained fixtures after the pre hook. The pipeline must also arrange ownership-checked cleanup if the post hook never runs, or delete its disposable test cluster. State is removed only after fixture cleanup succeeds.

Platform image packaging, distribution-specific profile overrides, and concrete RHOAI installation/upgrade mechanics are provided by the platform integration. The upstream Make target remains the dedicated Kind workflow above.
