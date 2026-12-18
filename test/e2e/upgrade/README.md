# Upgrade E2E tests

These tests verify that resources created through older APIs retain their data and remain usable through their current APIs after an operator upgrade. The current scenario exercises MCPServers and their workloads.

API versions are chosen per resource kind, not once for the whole API group: different kinds can have independent version lifecycles. Setup discovers versions serving the tested kind on the base operator. Kubernetes API version ordering selects the oldest version for fixture creation and the latest served version for subsequent pre-upgrade interactions. Legacy requests use unstructured objects so the tests do not depend on retired Go API packages. Post-upgrade interactions use the current typed API for the tested kind. Failed requests do not fall back to another version.

Setup verifies the original create intent and saves the creation API with the baseline. Post-upgrade checks compare the fixtures' identity and spec with that baseline before changing replicas, and verify their status. Continual sampling checks MCP availability and backing Kubernetes resources. These checks cover API conversion and data preservation, not complete at-rest storage migration. The installer or pipeline still owns any required storage migration.

## Modes

- **Orchestrated (`upgrade`):** The tests install the base operator, prepare workloads, upgrade the operator, run checks, and clean up test fixtures.
- **Hooks (`pre-upgrade`, `post-upgrade`):** The hooks prepare and check workloads; they do not install or upgrade the operator. Your pipeline installs the base before pre, completes the upgrade before post, and restores the base state or uses a fresh cluster before retrying the same upgrade.

## Orchestrated mode

Run [orchestrated mode](#modes) with `make test-upgrade`. It creates a fresh, dedicated Kind cluster, installs cert-manager, runs the `upgrade` profile, and retains the cluster for inspection. Requirements: Go, Git, Docker or a compatible container runtime, Kind, kubectl, and network access to container registries and required release assets.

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
| `upgrade` | Run [orchestrated mode](#modes). |
| `pre-upgrade` | Prepare and check workloads, save their baseline to a ConfigMap, and leave the fixtures alive. |
| `post-upgrade` | Load the saved baseline, check the original workloads, and clean up the fixtures. |

The upgrade test binary registers these profiles itself. Importing the shared framework or the upgrade feature builders does not register them in other binaries.

For direct invocation, `upgrade` needs at least two parallel test slots and a positive timeout. Live profiles reject partial test, feature, and assessment filters. In [hooks mode](#modes), invoke each profile in a separate process:

```sh
go test -tags=e2e ./test/e2e/upgrade -profile=pre-upgrade
# Pipeline upgrade step; see Modes above.
go test -tags=e2e ./test/e2e/upgrade -profile=post-upgrade
```

Both invocations must use the same cluster and run ID, and their binaries must support the same saved-state format. Baselines from an older format must be recreated by pre-upgrade on the base operator. Run only one upgrade lifecycle per cluster at a time. No run-ID environment variable or platform-specific parameter is required. Set `UPGRADE_TEST_RUN_ID` to override it, or register a custom `RunIDResolver` from an imported package's `init` function. An empty resolver result selects the default; a resolver error fails the hook.

The test creates a run-specific namespace named `mcp-upgrade-<run-hash>` and stores `mcp-upgrade-test-state` in that namespace. It records the observed pre-upgrade operator image reference; post-upgrade must observe a different reference before changing workloads. A pre hook removes a leftover namespace only when its namespace name, run ID, hash label, and nonempty create token prove test ownership. Foreign or ambiguous namespaces are never adopted or deleted. Successful pre retains both workloads and state. Post fails if the namespace, state, image evidence, or baseline is missing or invalid. It does not recreate workloads, capture a new baseline, or turn cleanup into a passing test. Namespace cleanup removes the co-located state through Kubernetes garbage collection; if post never runs, remove the retained owned namespace or delete the disposable cluster.

Once the baseline and namespace ownership are validated, post attempts fixture cleanup whether checks pass or fail. If cleanup removes the saved baseline, repeat the complete [hooks lifecycle](#modes), not just post. Early validation failures do not delete unverified fixtures, and cleanup failures can leave owned leftovers for a later pre hook.

## Reuse in platform integration tests

Choose the integration point that matches who owns the test lifecycle:

1. **Use [orchestrated mode](#modes) with platform installation mechanics.** Implement `disruptive.Installer` with `Base() disruptive.Operation` and `Disrupt() disruptive.Operation`, then register it at `disruptive.Platform`. The registry resolves `Explicit`, then `Platform`, then `Fallback`; the built-in installer is the fallback when none is registered. `RunSelected` runs the shared scenario for the selected profile:

   ```go
   func registerPlatformInstaller(installer disruptive.Installer) error {
       return upgrade.RegisterInstaller(disruptive.Platform, installer)
   }

   func TestUpgrade(t *testing.T) {
       upgrade.RunSelected(t, cfg, upgrade.ModeUpgrade)
   }
   ```

   In your `TestMain`, call `upgrade.RegisterProfiles()` before `framework.RegisterProfileFlag()` and `envconf.NewFromFlags()`. Register the platform installer before the test runs. `RunSelected` requires the matching profile label. See [Profiles](#profiles) for invocation and runtime requirements.

2. **Use [hooks mode](#modes).** Invoke the profiles as shown in [Profiles](#profiles).

3. **Import features and build a custom test.** Import `github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/upgrade` and compose the exported builders with the platform's own features:

   ```go
   state := &upgrade.State{}
   prepare := upgrade.PrepareFeature(namespace, state)
   baseline := upgrade.BaselineFeature(state)(namespace)
   post := upgrade.PostUpgradeFeature(state)
   ```

   Execute `prepare`, then `baseline`, then the platform upgrade, and finally `post`. Stop before the upgrade if preparation or the baseline transition fails. The caller owns namespace creation and cleanup. Use an environment whose filters do not skip these required features; profile mode labels select the complete hooks, not these individual builders.

   This example shares a `*upgrade.State` in memory within one process, populated when features execute rather than when they are constructed. For separate-process execution, use [hooks mode](#modes); this arbitrary-namespace example does not configure persisted State. For through-upgrade sampling, add `StableAvailabilityCheck(state)` to `disruptive.Suite.Tests.Continual`. A custom `disruptive.Suite` can combine these operations with other checks and owns its namespace lifecycle and native subtest scheduling.
