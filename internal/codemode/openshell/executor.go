/*
Copyright 2026 The Kubernetes Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package openshell

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	openv1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

const (
	runnerPath       = "/usr/local/bin/runner"
	defaultWorkspace = "default"
	// cleanupTimeout bounds sandbox deletion, which runs on a context detached
	// from the caller so cleanup still happens after a timeout or cancellation.
	cleanupTimeout = 30 * time.Second
	// deletionPollInterval is used only if the gateway accepted deletion
	// asynchronously.
	deletionPollInterval = 500 * time.Millisecond
)

// Sandbox resource limits. The runner's JavaScript engine has no heap limit,
// so a script that allocates without bound would otherwise grow until the node
// runs out of memory. The memory limit makes the kernel stop such a process
// instead, and the execution fails. The CPU limit keeps a busy loop from
// starving other workloads on the node until the execution timeout stops it.
//
// Only limits are set. The Kubernetes driver uses them as the requests, and
// the Docker driver rejects explicit requests.
const (
	sandboxCPULimit    = "500m"
	sandboxMemoryLimit = "512Mi"
	// runnerGoMemLimit is the runner's GOMEMLIMIT. It makes the Go garbage
	// collector work harder as the heap approaches the sandbox memory limit,
	// so a script with a large but bounded live heap is not killed only
	// because collection was deferred. The remainder covers the runner's
	// non-heap memory and the other processes in the sandbox container.
	runnerGoMemLimit = "384MiB"
	// oomKilledExitCode is the exit code of a process stopped by SIGKILL,
	// which is how the kernel ends a process at the memory limit.
	oomKilledExitCode = 137
)

// SandboxReadyTimeout bounds sandbox creation and readiness. It is separate
// from the execution timeout, so a cold start of the sandbox does not consume
// the time budget of the submitted code.
const SandboxReadyTimeout = 2 * time.Minute

// executionSlack extends the execution timeout for writing the inputs and
// returning the result. The runner enforces the execution timeout itself and
// reports a TimeoutError before this deadline expires.
const executionSlack = 30 * time.Second

const (
	// maxStdoutBytes bounds the runner's complete JSON envelope.
	maxStdoutBytes = 1 << 20
	// stderrTailBytes bounds the runner stderr retained for a failed exit.
	stderrTailBytes = 2 << 10
)

// Script delivery. The gateway rejects an exec argument or environment value
// above 32 KiB. The executor base64-encodes the script, splits it into argument
// chunks, and lets the sandbox shell decode it into a file. The runner then
// starts in file-input mode.
const (
	maxScriptBytes = 64 * 1024
	// inputDir is the runner input directory inside the sandbox. The sandbox
	// policy grants read-write access to /tmp.
	inputDir = "/tmp/codemode"
	// maxExecValueBytes is the gateway limit for a single environment value.
	maxExecValueBytes = 32 * 1024
	// scriptChunkBytes is the maximum size of one base64 argument chunk. The
	// gateway wraps an argument with characters outside its safe set in
	// single quotes, which adds 2 bytes, so a chunk stays below the 32 KiB
	// limit.
	scriptChunkBytes = 30000
	// maxShellCommandBytes bounds the command string that the gateway
	// assembles from the exec environment and arguments. The sandbox starts
	// that string with "sh -c", so it is a single process argument, and Linux
	// limits a single argument to 128 KiB including the terminating NUL byte.
	// This limit is stricter than the gateway's own 256 KiB check.
	maxShellCommandBytes = 128*1024 - 1
)

// inputProgram decodes its base64 chunk arguments into the code file, writes
// the remaining runner inputs from the exec environment, and starts the
// runner. The file names match the runner's file-input contract. Base64 output
// holds no quotes, spaces, or other shell metacharacters, so the chunks need
// no escaping.
const inputProgram = `set -e
umask 077
dir=$1 runner=$2
shift 2
mkdir -p "$dir"
if ! printf '%s' "$@" | base64 -d > "$dir/code"; then
  echo "codemode: decoding the script into $dir/code failed" >&2
  exit 1
fi
printf %s "$CODEMODE_ENDPOINTS" > "$dir/endpoints.json"
printf %s "$CODEMODE_TIMEOUT_SECONDS" > "$dir/timeout"
unset CODEMODE_ENDPOINTS CODEMODE_TIMEOUT_SECONDS
exec "$runner" --input-dir "$dir"`

// Sandbox labels attribute every execution sandbox to its MCPToolset so that
// a dispatcher can find and delete sandboxes that an earlier dispatcher left
// behind.
const (
	labelManagedBy        = "app.kubernetes.io/managed-by"
	labelComponent        = "app.kubernetes.io/component"
	labelToolset          = "mcp.x-k8s.io/toolset"
	labelToolsetNamespace = "mcp.x-k8s.io/toolset-namespace"
	labelTimeoutSeconds   = "mcp.x-k8s.io/timeout-seconds"
	managedByValue        = "mcp-lifecycle-operator"
	componentValue        = "code-mode-execution"
)

// Orphan sweep. A sandbox is an orphan once it has outlived the longest time
// its execution could take: the readiness budget, the execution timeout from
// its label, the execution slack, and orphanGracePeriod.
const orphanGracePeriod = 5 * time.Minute

// Executor runs each Code Mode execution in a fresh OpenShell sandbox through
// the OpenShell gateway API.
type Executor struct {
	gateway   openv1.ClientInterface
	workspace string
}

// New loads a trusted gateway address and the CA and mTLS client bundle from
// dir, the mounted OpenShell gateway Secret, and verifies that the
// gateway accepts the identity. Gateway connections verify TLS.
func New(dir string) (*Executor, error) {
	if dir == "" {
		return nil, errors.New("OpenShell requires a gateway configuration Secret")
	}
	address, err := os.ReadFile(filepath.Join(dir, "address"))
	if err != nil {
		return nil, fmt.Errorf("reading gateway address: %w", err)
	}
	endpoint := strings.TrimSpace(string(address))
	if host, port, err := net.SplitHostPort(endpoint); err != nil || host == "" || port == "" {
		return nil, errors.New("OpenShell gateway address must be host:port")
	}
	workspace := defaultWorkspace
	if value, err := os.ReadFile(filepath.Join(dir, "workspace")); err == nil {
		workspace = strings.TrimSpace(string(value))
		if workspace == "" {
			return nil, errors.New("OpenShell workspace is empty")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("reading OpenShell workspace: %w", err)
	}
	client, err := openv1.NewClient(openv1.Config{
		Address: endpoint, Auth: openv1.NoAuth(),
		TLS: &openv1.TLSConfig{
			CAFile: filepath.Join(dir, "ca.crt"), CertFile: filepath.Join(dir, "tls.crt"),
			KeyFile: filepath.Join(dir, "tls.key"),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("configuring OpenShell gateway client: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if _, err := client.Health().GetCurrentUser(ctx); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("authenticating to OpenShell gateway: %w", err)
	}
	return &Executor{gateway: client, workspace: workspace}, nil
}

// Close releases the OpenShell gateway client. Call it after executions and
// orphan sweeps have stopped.
func (e *Executor) Close() error {
	if e.gateway == nil {
		return nil
	}
	return e.gateway.Close()
}

// ValidateEndpoints checks whether OpenShell can build a sandbox network
// policy for endpoints and deliver them to the runner. The MCPToolset
// controller uses these checks to surface failures in toolset status.
func ValidateEndpoints(endpoints []codemode.Endpoint) error {
	if _, err := sandboxPolicy(endpoints); err != nil {
		return err
	}
	_, err := marshalRunnerEndpoints(endpoints)
	return err
}

// Execute creates a sandbox for spec, waits until it is ready, runs the script
// in it, and returns the runner's stdout envelope. Sandbox creation and
// readiness have their own budget, SandboxReadyTimeout, and spec.Timeout plus
// a small slack applies to the execution only. Execute attempts sandbox
// cleanup before it returns, also when ctx is cancelled or times out.
func (e *Executor) Execute(ctx context.Context, spec codemode.RunnerSpec) ([]byte, error) {
	if e.gateway == nil {
		return nil, errors.New("OpenShell executor is not configured")
	}
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if n := len(spec.Code); n > maxScriptBytes {
		return nil, fmt.Errorf("script is %d bytes, above the limit of %d bytes: %w",
			n, maxScriptBytes, codemode.ErrInputTooLarge)
	}
	env, err := runnerEnv(spec)
	if err != nil {
		return nil, err
	}
	command := scriptCommand(spec.Code)
	if n := shellCommandLen(command, env); n > maxShellCommandBytes {
		return nil, fmt.Errorf("the sandbox command for this script is %d bytes, above the limit of %d bytes: %w",
			n, maxShellCommandBytes, codemode.ErrInputTooLarge)
	}

	readyCtx, cancelReady := context.WithTimeout(ctx, SandboxReadyTimeout)
	defer cancelReady()
	name, err := e.createSandbox(readyCtx, spec)
	if err != nil {
		return nil, readinessError(ctx, readyCtx, err)
	}
	logger := log.FromContext(ctx).WithValues("namespace", spec.Namespace, "toolset", spec.Toolset, "sandbox", name)
	logger.V(1).Info("Created OpenShell sandbox", "image", spec.RunnerImage)
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		// Keep cleanup failures visible in the dispatcher logs without
		// discarding the execution result.
		if _, err := e.deleteSandbox(cleanupCtx, name); err != nil {
			logger.Error(err, "deleting OpenShell sandbox after execution")
		}
	}()
	if _, err := e.gateway.Sandboxes().WaitReady(readyCtx, e.workspace, name); err != nil {
		return nil, readinessError(ctx, readyCtx, fmt.Errorf("waiting for OpenShell sandbox: %w", err))
	}
	cancelReady()

	execCtx, cancelExec := context.WithTimeout(ctx, spec.Timeout+executionSlack)
	defer cancelExec()
	logger.V(1).Info("Starting OpenShell runner")
	start := time.Now()
	result, err := e.run(execCtx, name, command, env)
	logger.V(1).Info("OpenShell runner finished",
		"duration", time.Since(start), "success", err == nil && result.ExitCode == 0)
	if err != nil {
		if ctx.Err() == nil && errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("running code in OpenShell sandbox: %w", codemode.ErrExecutionTimeout)
		}
		return nil, fmt.Errorf("running code in OpenShell sandbox: %w", err)
	}
	if result.ExitCode != 0 {
		return nil, exitError("OpenShell runner", result)
	}
	return result.Stdout, nil
}

// readinessError reports a sandbox that ran out of its readiness budget as
// such, because the caller's context still had time left.
func readinessError(ctx, readyCtx context.Context, err error) error {
	if ctx.Err() == nil && errors.Is(readyCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("OpenShell sandbox did not become ready within %s: %w", SandboxReadyTimeout, err)
	}
	return err
}

// exitError describes a non-zero exit and includes the end of stderr, which
// usually holds the reason.
func exitError(what string, result *openv1.ExecResult) error {
	status := fmt.Sprintf("%s exited with code %d", what, result.ExitCode)
	if result.ExitCode == oomKilledExitCode {
		status += " (killed, possibly for exceeding the sandbox memory limit of " + sandboxMemoryLimit + ")"
	}
	tail := strings.TrimSpace(strings.ToValidUTF8(string(result.Stderr), ""))
	if tail == "" {
		return errors.New(status)
	}
	return fmt.Errorf("%s: %s", status, tail)
}

// runnerEnv builds the exec environment of the run call. The runner inputs
// travel with the exec call and stay out of the persistent sandbox spec.
func runnerEnv(spec codemode.RunnerSpec) (map[string]string, error) {
	if spec.DiscoverTool != "" && !spec.DiscoverTools {
		return nil, errors.New("selecting a tool requires discovery mode")
	}
	if spec.DiscoverTools && (spec.Code != "" || len(spec.AllowedEndpoints) != 1 || spec.AllowedEndpoints[0].Credential == nil) {
		return nil, errors.New("tool discovery requires one credentialed endpoint and no script")
	}
	endpoints, err := marshalRunnerEndpoints(spec.AllowedEndpoints)
	if err != nil {
		return nil, err
	}
	env := map[string]string{
		codemode.EnvEndpoints:      endpoints,
		codemode.EnvTimeoutSeconds: strconv.FormatInt(int64(spec.Timeout.Seconds()), 10),
		"GOMEMLIMIT":               runnerGoMemLimit,
	}
	if spec.DiscoverTools {
		env[codemode.EnvDiscoverTools] = "1"
		if spec.DiscoverTool != "" {
			env[codemode.EnvDiscoverTool] = spec.DiscoverTool
		}
	}
	return env, nil
}

func marshalRunnerEndpoints(endpoints []codemode.Endpoint) (string, error) {
	value, err := codemode.MarshalEndpoints(endpoints)
	if err != nil {
		return "", err
	}
	if len(value) > maxExecValueBytes {
		return "", fmt.Errorf("sandbox environment value %s is %d bytes, above the limit of %d bytes: %w",
			codemode.EnvEndpoints, len(value), maxExecValueBytes, codemode.ErrInputTooLarge)
	}
	return value, nil
}

// createSandbox creates the execution sandbox and returns its name. It deletes
// a partially created sandbox when creation fails.
func (e *Executor) createSandbox(ctx context.Context, spec codemode.RunnerSpec) (string, error) {
	policy, err := sandboxPolicy(spec.AllowedEndpoints)
	if err != nil {
		return "", err
	}
	providers, err := e.validateProviders(ctx, spec.AllowedEndpoints)
	if err != nil {
		return "", err
	}
	// Kubernetes-backed OpenShell reserves part of the name budget for its
	// generated resources. Keep the entire name within the 19-character limit.
	name := "cm-" + strings.ToLower(rand.Text()[:16])
	_, err = e.gateway.Sandboxes().Create(ctx, e.workspace, name, &openv1.SandboxSpec{
		Template: &openv1.SandboxTemplate{Image: spec.RunnerImage, Resources: sandboxResources()}, Policy: policy,
		Command:       []string{"/usr/bin/sleep", strconv.FormatInt(int64((spec.Timeout + 5*time.Minute).Seconds()), 10)},
		RestartPolicy: openv1.SandboxRestartNever,
		Providers:     providers,
	}, openv1.WithLabels(sandboxLabels(spec)))
	if err != nil {
		if !openv1.IsAlreadyExists(err) {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cancel()
			_, cleanupErr := e.deleteSandbox(cleanupCtx, name)
			err = errors.Join(err, cleanupErr)
		}
		return "", fmt.Errorf("creating OpenShell sandbox: %w", err)
	}
	return name, nil
}

// sandboxResources returns the sandbox resource requirements in the
// Kubernetes limits shape that OpenShell expects.
func sandboxResources() map[string]any {
	return map[string]any{
		"limits": map[string]any{"cpu": sandboxCPULimit, "memory": sandboxMemoryLimit},
	}
}

// validateProviders reads the provider metadata and profile. The gateway
// withholds undeclared credential keys and independently rejects profiles
// with endpoints when creating the sandbox.
func (e *Executor) validateProviders(ctx context.Context, endpoints []codemode.Endpoint) ([]string, error) {
	var names []string
	for _, endpoint := range endpoints {
		binding := endpoint.Credential
		if binding == nil {
			continue
		}
		providers := e.gateway.Providers()
		provider, err := providers.Get(ctx, e.workspace, binding.Provider)
		if err != nil {
			return nil, &providerLookupError{message: fmt.Sprintf("cannot read OpenShell provider for MCP server %q", endpoint.Server), cause: err}
		}
		if provider == nil {
			return nil, fmt.Errorf("cannot read OpenShell provider for MCP server %q", endpoint.Server)
		}
		profile, err := providers.Profiles().Get(ctx, provider.Spec.ProfileWorkspace, provider.Type)
		if err != nil {
			return nil, &providerLookupError{message: fmt.Sprintf("cannot read OpenShell provider profile for MCP server %q", endpoint.Server), cause: err}
		}
		if !credentialProviderMatches(provider, profile, binding.TokenEnv) {
			return nil, fmt.Errorf("OpenShell provider for MCP server %q must use an endpointless profile with only its configured bearer credential", endpoint.Server)
		}
		names = append(names, binding.Provider)
	}
	return names, nil
}

// providerLookupError preserves the lookup failure's category without exposing
// the gateway's diagnostics in a public execution error.
type providerLookupError struct {
	message string
	cause   error
}

func (e *providerLookupError) Error() string { return e.message }
func (e *providerLookupError) Unwrap() error { return e.cause }

func credentialProviderMatches(provider *openv1.Provider, profile *openv1.ProviderProfile, tokenEnv string) bool {
	// Keep provider attachments from injecting additional process inputs.
	if len(provider.Spec.Config) != 0 || len(provider.Spec.CredentialHandles) != 0 ||
		profile == nil || profile.InferenceCapable || len(profile.Endpoints) != 0 || len(profile.Files) != 0 ||
		len(profile.Credentials) != 1 {
		return false
	}
	expectedScope := "platform"
	if provider.Spec.ProfileWorkspace != "" {
		expectedScope = "workspace"
	}
	if profile.Scope != expectedScope {
		return false
	}
	credential := profile.Credentials[0]
	return len(credential.EnvVars) == 1 && credential.EnvVars[0] == tokenEnv &&
		credential.AuthStyle == "bearer" && strings.EqualFold(credential.HeaderName, "Authorization") &&
		credential.QueryParam == "" && credential.PathTemplate == "" && credential.Refresh == nil && credential.TokenGrant == nil
}

// ownerLabels identify the sandboxes of one toolset.
func ownerLabels(namespace, toolset string) map[string]string {
	return map[string]string{
		labelManagedBy:        managedByValue,
		labelComponent:        componentValue,
		labelToolset:          labelValue(toolset),
		labelToolsetNamespace: labelValue(namespace),
	}
}

func sandboxLabels(spec codemode.RunnerSpec) map[string]string {
	labels := ownerLabels(spec.Namespace, spec.Toolset)
	labels[labelTimeoutSeconds] = strconv.FormatInt(int64(spec.Timeout.Seconds()), 10)
	return labels
}

// labelValue returns value when it is a valid label value. MCPToolset names
// can exceed the 63-character label value limit, so a longer value is
// truncated and suffixed with a hash of the full value to stay unique.
func labelValue(value string) string {
	const maxLen, hashLen = 63, 10
	if len(value) <= maxLen {
		return value
	}
	sum := sha256.Sum256([]byte(value))
	return value[:maxLen-hashLen-1] + "-" + hex.EncodeToString(sum[:])[:hashLen]
}

// SweepOrphans deletes the execution sandboxes of the given toolset that have
// outlived any execution, for example because a dispatcher stopped before it
// could delete its sandbox. It returns the number of deleted sandboxes. A
// running execution of another dispatcher replica is never old enough to be
// deleted.
func (e *Executor) SweepOrphans(ctx context.Context, namespace, toolset string) (int, error) {
	now := time.Now()
	return e.sweepSandboxes(ctx, namespace, toolset, func(sandbox *openv1.Sandbox) bool {
		if sandbox.DeletionTimestamp != nil {
			return false
		}
		// The SDK reports a missing or invalid creation time as the zero
		// time. Such a sandbox could still be running an execution, so keep
		// it rather than treat it as infinitely old.
		if sandbox.CreatedAt.IsZero() {
			log.FromContext(ctx).V(1).Info("Skipping OpenShell sandbox without a creation time",
				"sandbox", sandbox.Name, "namespace", namespace, "toolset", toolset)
			return false
		}
		return now.Sub(sandbox.CreatedAt) > maxSandboxAge(sandbox.Labels)
	})
}

// CleanupToolset deletes all execution sandboxes for a toolset. Call it only
// after its dispatcher has stopped accepting and running requests.
func (e *Executor) CleanupToolset(ctx context.Context, namespace, toolset string) (int, error) {
	return e.sweepSandboxes(ctx, namespace, toolset, func(*openv1.Sandbox) bool { return true })
}

func (e *Executor) sweepSandboxes(ctx context.Context, namespace, toolset string, eligible func(*openv1.Sandbox) bool) (int, error) {
	if e.gateway == nil {
		return 0, errors.New("OpenShell executor is not configured")
	}
	if namespace == "" || toolset == "" {
		return 0, errors.New("OpenShell sandbox cleanup requires a toolset name and namespace")
	}
	owner := ownerLabels(namespace, toolset)
	selector := make([]string, 0, len(owner))
	for key, value := range owner {
		selector = append(selector, key+"="+value)
	}
	sandboxes, err := e.gateway.Sandboxes().ListAll(ctx, e.workspace,
		openv1.ListOptions{LabelSelector: strings.Join(selector, ",")})
	if err != nil {
		return 0, fmt.Errorf("listing OpenShell sandboxes: %w", err)
	}
	found, deleted := 0, 0
	var pending []struct{ name, id string }
	var errs []error
	for _, sandbox := range sandboxes {
		// Check the labels again so that a gateway that ignores the selector
		// cannot make the sweep delete foreign sandboxes.
		if !hasLabels(sandbox.Labels, owner) || !eligible(sandbox) {
			continue
		}
		found++
		removed, id, err := e.requestSandboxDeletion(ctx, sandbox.Name)
		if err != nil {
			errs = append(errs, fmt.Errorf("sandbox %s: %w", sandbox.Name, err))
			continue
		}
		if removed {
			deleted++
		}
		if id != "" {
			pending = append(pending, struct{ name, id string }{sandbox.Name, id})
		}
	}
	// Submit all deletions before waiting so a slow confirmation cannot prevent
	// later sandboxes from getting a deletion request during this attempt.
	for _, sandbox := range pending {
		if err := e.waitForSandboxDeletion(ctx, sandbox.name, sandbox.id); err != nil {
			errs = append(errs, err)
			continue
		}
		deleted++
	}
	log.FromContext(ctx).V(1).Info("Swept OpenShell sandboxes", "namespace", namespace,
		"toolset", toolset, "eligible", found, "deleted", deleted, "failures", len(errs))
	return deleted, errors.Join(errs...)
}

func hasLabels(labels, want map[string]string) bool {
	for key, value := range want {
		if got, ok := labels[key]; !ok || got != value {
			return false
		}
	}
	return true
}

func maxSandboxAge(labels map[string]string) time.Duration {
	timeout := codemode.MaxExecutionTimeout
	if seconds, err := strconv.ParseInt(labels[labelTimeoutSeconds], 10, 64); err == nil && seconds > 0 &&
		seconds <= int64(codemode.MaxExecutionTimeout/time.Second) {
		timeout = time.Duration(seconds) * time.Second
	}
	return SandboxReadyTimeout + timeout + executionSlack + orphanGracePeriod
}

// run executes the script command and bounds the output retained by the dispatcher.
func (e *Executor) run(
	ctx context.Context, name string, command []string, env map[string]string,
) (*openv1.ExecResult, error) {
	stream, err := e.gateway.Exec().Stream(ctx, e.workspace, name, command,
		openv1.ExecOptions{Env: env, NoLoginShell: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.Close() }()

	result := &openv1.ExecResult{Stderr: make([]byte, 0, stderrTailBytes)}
	for {
		chunk, err := stream.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch chunk.Stream {
		case openv1.StreamStdout:
			if len(chunk.Data) > maxStdoutBytes-len(result.Stdout) {
				return nil, fmt.Errorf("%w of %d bytes", codemode.ErrOutputTooLarge, maxStdoutBytes)
			}
			result.Stdout = append(result.Stdout, chunk.Data...)
		case openv1.StreamStderr:
			tail := chunk.Data[max(0, len(chunk.Data)-stderrTailBytes):]
			drop := max(0, len(result.Stderr)+len(tail)-stderrTailBytes)
			kept := copy(result.Stderr, result.Stderr[drop:])
			result.Stderr = append(result.Stderr[:kept], tail...)
		}
	}
	// The SDK reports EOF both at an exit event and when the RPC ends.
	result.ExitCode, err = stream.ExitCode()
	if err != nil {
		return nil, err
	}
	return result, nil
}

// shellCommandLen returns the length of the command string that the OpenShell
// gateway assembles for an exec call. The gateway joins the KEY=value
// environment entries and the arguments with spaces and quotes every value
// that holds a character outside its safe set.
func shellCommandLen(command []string, env map[string]string) int {
	n := 0
	for key, value := range env {
		n += len(key) + 1 + shellQuotedLen(value) + 1
	}
	for _, arg := range command {
		n += shellQuotedLen(arg) + 1
	}
	return max(n-1, 0)
}

// shellQuotedLen returns the length of value after the gateway's shell
// quoting. The gateway wraps an unsafe value in single quotes and replaces
// each embedded single quote with the 5 bytes '"'"'.
func shellQuotedLen(value string) int {
	if value == "" {
		return 2
	}
	safe := true
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') &&
			c != '.' && c != '/' && c != '-' && c != '_' {
			safe = false
			break
		}
	}
	if safe {
		return len(value)
	}
	return len(value) + 2 + 4*strings.Count(value, "'")
}

// scriptCommand returns the exec command that delivers code to the sandbox
// and starts the runner.
func scriptCommand(code string) []string {
	encoded := base64.StdEncoding.EncodeToString([]byte(code))
	command := []string{"/bin/sh", "-c", inputProgram, "codemode", inputDir, runnerPath}
	for len(encoded) > 0 {
		n := min(len(encoded), scriptChunkBytes)
		command = append(command, encoded[:n])
		encoded = encoded[n:]
	}
	return command
}

// deleteSandbox deletes the named sandbox and confirms the original sandbox is
// gone. It reports whether this call deleted the sandbox. An already-absent
// sandbox is a successful no-op.
func (e *Executor) deleteSandbox(ctx context.Context, name string) (bool, error) {
	removed, id, err := e.requestSandboxDeletion(ctx, name)
	if err != nil || id == "" {
		return removed, err
	}
	err = e.waitForSandboxDeletion(ctx, name, id)
	return err == nil, err
}

// requestSandboxDeletion reports a confirmed deletion or the original ID whose
// disappearance still needs to be confirmed.
func (e *Executor) requestSandboxDeletion(ctx context.Context, name string) (bool, string, error) {
	result, err := e.gateway.Sandboxes().Delete(ctx, e.workspace, name, openv1.DeleteOptions{AllowMissing: true})
	if err != nil {
		return false, "", fmt.Errorf("deleting OpenShell sandbox: %w", err)
	}
	switch result.Outcome {
	case openv1.DeletionCompleted:
		return true, "", nil
	case openv1.DeletionAlreadyAbsent:
		return false, "", nil
	case openv1.DeletionAccepted:
		if result.SandboxID == "" {
			return false, "", errors.New("OpenShell accepted sandbox deletion without returning its ID")
		}
		return false, result.SandboxID, nil
	default:
		return false, "", fmt.Errorf("OpenShell sandbox deletion returned unrecognized outcome %d", result.Outcome)
	}
}

func (e *Executor) waitForSandboxDeletion(ctx context.Context, name, id string) error {
	err := wait.PollUntilContextCancel(ctx, deletionPollInterval, true, func(ctx context.Context) (bool, error) {
		sandbox, err := e.gateway.Sandboxes().Get(ctx, e.workspace, name)
		if openv1.IsNotFound(err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if sandbox == nil || sandbox.ID == "" {
			return false, errors.New("OpenShell returned a sandbox without an ID")
		}
		// If the name has been reused, the original ID is already gone.
		return sandbox.ID != id, nil
	})
	if err != nil {
		return fmt.Errorf("waiting for OpenShell sandbox %q deletion: %w", name, err)
	}
	return nil
}
