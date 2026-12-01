# Upgrade E2E tests

The upgrade E2E tests check that workloads remain available while the operator is upgraded, and that custom resource changes made before and after the upgrade are applied and remain usable. Run them with `make test-upgrade`.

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
