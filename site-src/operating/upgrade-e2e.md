# Upgrade E2E tests

The upgrade package uses the shared `e2e` build tag. Untagged `make test` excludes it, and `make test-e2e` targets only `./test/e2e/`, not nested subpackages. Run upgrades only with `make test-upgrade`, which explicitly selects `./test/e2e/upgrade/` and provisions a fresh, isolated Kind cluster.

The default scenario installs the latest stable upstream release, creates an MCPServer, and records its identity and backing resources. It then builds the current working tree's production image, loads it into Kind, and upgrades the operator. The test checks MCPServer functionality and availability during the upgrade, resource survival, and reconciliation by the upgraded controller. It verifies that the observed operator image reference and running image content changed, rejecting no-op upgrades.

## Run on an isolated cluster

Requirements: Go, Git, Docker (or a compatible container runtime), Kind, kubectl, and network access to the release assets and container registries.

```sh
make test-upgrade
```

The target creates a **fresh** dedicated Kind cluster named `mcp-lifecycle-operator-upgrade`. It installs cert-manager before running the suite. Its kubeconfig is written to `bin/upgrade.kubeconfig`, not your default kubeconfig; cert-manager and the tests use that isolated configuration. Cluster creation completes before any installation, including with parallel make.

Override the cluster name and kubeconfig if needed:

```sh
make test-upgrade \
  UPGRADE_KIND_CLUSTER=my-operator-upgrade \
  UPGRADE_KUBECONFIG=/path/to/isolated.kubeconfig
```

The target refuses to reuse an existing cluster. Reapplying an old release after an upgrade is not a clean baseline, particularly after the CRD storage version changes. The cluster is retained for inspection after a run. Delete it explicitly before rerunning, or choose a new name:

```sh
kind delete cluster --name mcp-lifecycle-operator-upgrade
```

Do not use a shared, development, or production cluster for these tests. The default installer verifies its Kind target before modifying resources. Rendered manifests are server-side applied with the test image substituted in memory, without editing tracked configuration files.

## Shared scenario and vendor mechanics

The reusable scheduling primitives live in `test/framework/disruptive`; the upgrade scenario lives in `test/e2e/upgrade`. Vendor distributions can supply their own base-install and upgrade mechanics without copying the scheduling logic or MCPServer checks. Installer selection uses named tiers, in order: `Explicit`, `Platform`, `Fallback`. Upstream's Kind installer is the fallback.

Baseline setup, prechecks, continual-check setup, and initial samples must succeed before disruption starts. Later sample failures fail the test but do not end the sampling window. Sampling continues through postchecks and finishes with a final sample. Continual checks receive a restricted reporting interface without `Fatal` or `FailNow`.

Jenkins-managed RHOAI upgrades are a separate integration: existing `pre-upgrade` and `post-upgrade` profiles execute on opposite sides of the platform upgrade. Their adaptation must preserve test resources between runs rather than execute this self-managed Kind upgrade twice. The midstream runner and profile definitions are not part of this upstream checkout.
