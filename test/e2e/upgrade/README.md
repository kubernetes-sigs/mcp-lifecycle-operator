# Upgrade E2E tests

These tests check workload availability during an operator upgrade and verify that custom resource changes made before and after it are applied and remain usable.

## Complete scenario

Run the complete scenario with `make test-upgrade`. It creates a fresh, dedicated Kind cluster, installs cert-manager, runs the `upgrade` profile, and retains the cluster for inspection. Requirements: Go, Git, Docker or a compatible container runtime, Kind, kubectl, and network access to container registries and required release assets.

The target uses an isolated kubeconfig at `bin/upgrade.kubeconfig` by default. Override the cluster name or kubeconfig path with `UPGRADE_KIND_CLUSTER` and `UPGRADE_KUBECONFIG`:

```sh
make test-upgrade \
  UPGRADE_KIND_CLUSTER=my-operator-upgrade \
  UPGRADE_KUBECONFIG=/path/to/isolated.kubeconfig
```

The target refuses to reuse an existing cluster. Delete it before rerunning, or choose another name:

```sh
kind delete cluster --name mcp-lifecycle-operator-upgrade
```

Use a fresh, isolated cluster only. Do not run these tests against a shared, development, or production cluster.

## Profiles

| Profile | Responsibility |
|---|---|
| `upgrade` | Install the base release, prepare workloads, check availability through the upgrade, run post-upgrade checks, and clean up. |
| `pre-upgrade` | Prepare and check workloads, save their baseline to a ConfigMap, and leave the fixtures alive. |
| `post-upgrade` | Load the saved baseline, check the original workloads, and clean up the fixtures. |

The complete scenario is selected by `make test-upgrade`. For direct invocation, `upgrade` needs at least two parallel test slots and a positive timeout. Live profiles reject partial test, feature, and assessment filters. The `pre-upgrade` and `post-upgrade` profiles run in separate processes around an independently managed operator upgrade:

```sh
export KUBECONFIG=/path/to/isolated.kubeconfig
export UPGRADE_TEST_RUN_ID="upgrade-unique-id"
go test -tags=e2e ./test/e2e/upgrade \
  -profile=pre-upgrade -run '^TestPreUpgrade$' -count=1 -timeout=1h
# Upgrade the operator on the same isolated cluster.
go test -tags=e2e ./test/e2e/upgrade \
  -profile=post-upgrade -run '^TestPostUpgrade$' -count=1 -timeout=1h
```

Both invocations must use the same cluster, state location, and unique `UPGRADE_TEST_RUN_ID`. The state ConfigMap defaults to `default/mcp-upgrade-test-state`; override its location with `UPGRADE_TEST_STATE_NAMESPACE` and `UPGRADE_TEST_STATE_NAME`. The state namespace must exist, and the test identity needs permission to manage that ConfigMap and the test-owned workload namespace.

The post profile fails if saved state is missing, incompatible, or belongs to another run. It does not create replacement workloads or capture a new baseline. Existing state is not overwritten, and a partially completed hook is not an automatic resume. If the post profile does not run, delete the disposable cluster to remove the retained fixtures and state. State is removed only after fixture cleanup succeeds.
