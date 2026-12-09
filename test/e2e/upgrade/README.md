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

The complete scenario is selected by `make test-upgrade`. For direct invocation, `upgrade` needs at least two parallel test slots and a positive timeout. Live profiles reject partial test, feature, and assessment filters. The `pre-upgrade` and `post-upgrade` profiles run in separate processes around an independently managed operator upgrade. Each split hook can be invoked with only its profile:

```sh
go test -tags=e2e ./test/e2e/upgrade -profile=pre-upgrade
# Complete the operator upgrade on the same cluster, including its rollout.
go test -tags=e2e ./test/e2e/upgrade -profile=post-upgrade
```

Both invocations must use the same cluster and run ID. Run only one upgrade lifecycle per cluster at a time. No run-ID environment variable or platform-specific parameter is required: the default is exactly `-0xDEEDBEEF`. Set `UPGRADE_TEST_RUN_ID` to override it, or register a custom `RunIDResolver` from an imported package's `init` function. An empty resolver result selects the default; a resolver error fails the hook.

The test creates a run-specific namespace named `mcp-upgrade-<run-hash>` and stores `mcp-upgrade-test-state` in that namespace. It records the observed pre-upgrade operator image reference; post-upgrade must observe a different reference before changing workloads. A pre hook removes a leftover namespace only when its namespace name, run ID, hash label, and nonempty create token prove test ownership. Foreign or ambiguous namespaces are never adopted or deleted. Successful pre retains both workloads and state. Post fails if the namespace, state, image evidence, or baseline is missing or invalid. It does not recreate workloads, capture a new baseline, or turn cleanup into a passing test. Namespace cleanup removes the co-located state through Kubernetes garbage collection; if post never runs, remove the retained owned namespace or delete the disposable cluster.

Run post only after the externally managed upgrade and operator rollout have completed; the hook does not wait for an ongoing rollout. Once the baseline and namespace ownership are validated, cleanup runs after both successful and failed post checks. If cleanup removes the retained namespace and state, start a fresh lifecycle with pre instead of retrying post. Early validation failures do not delete unverified fixtures, and cleanup failures can leave owned leftovers for a later pre hook.

## Reuse in platform integration tests

Choose the integration point that matches who owns the test lifecycle:

1. **Run the complete scenario with platform installation mechanics.** Implement `disruptive.Installer` with `Base() disruptive.Operation` and `Disrupt() disruptive.Operation`, then register it at `disruptive.Platform`. The registry resolves `Explicit`, then `Platform`, then `Fallback`; the built-in installer is the fallback when none is registered. `RunSelected` runs the shared scenario for the selected profile:

   ```go
   func registerPlatformInstaller(installer disruptive.Installer) error {
       return upgrade.RegisterInstaller(disruptive.Platform, installer)
   }

   func TestUpgrade(t *testing.T) {
       upgrade.RunSelected(t, cfg, upgrade.ModeUpgrade)
   }
   ```

   Register the platform installer before the test runs. Its `Base` and `Disrupt` operations provide the installation and upgrade actions; the reusable test owns the workload setup, availability checks, and post-upgrade assertions. `RunSelected` requires the matching profile label. See Profiles above for invocation and runtime requirements.

2. **Use the pre/post-upgrade hooks.** Let the platform own installation and the upgrade itself. Invoke the `pre-upgrade` profile before the upgrade and `post-upgrade` afterward, as shown in [Profiles](#profiles). These hooks do not invoke an installer. They retain workloads and save/load their baseline between processes; both calls need the same run ID. The hooks verify that the observed operator image reference changed; the platform remains responsible for performing the upgrade itself. Arrange cleanup if the post hook never runs.

3. **Import features and build a custom test.** Import `github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/upgrade` and compose the exported builders with the platform's own features:

   ```go
   state := &upgrade.State{}
   prepare := upgrade.PrepareFeature(namespace, state)
   baseline := upgrade.BaselineFeature(state)(namespace)
   post := upgrade.PostUpgradeFeature(state)
   ```

   Execute `prepare`, then `baseline`, then the platform upgrade, and finally `post`. Stop before the upgrade if preparation or the baseline transition fails. The caller owns namespace creation and cleanup. Use an environment whose filters do not skip these required features; profile mode labels select the complete hooks, not these individual builders.

   This example shares a `*upgrade.State` in memory within one process, populated when features execute rather than when they are constructed. For separate-process execution, use the pre/post-upgrade hooks above; they resolve the run ID, manage the deterministic namespace, observe the operator image, and save/load the baseline. The arbitrary-namespace example does not configure persisted State. For through-upgrade sampling, add `StableAvailabilityCheck(state)` to `disruptive.Suite.Tests.Continual`. A custom `disruptive.Suite` can combine these operations with other checks and owns its namespace lifecycle and native subtest scheduling.
