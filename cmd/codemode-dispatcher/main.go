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

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode/openshell"
)

// Dispatcher configuration wire contract. The MCPToolset controller injects
// these into the dispatcher Deployment (one dispatcher per toolset).
const (
	envToolset        = "MCPTOOLSET_NAME"
	envNamespace      = "MCPTOOLSET_NAMESPACE"
	envRunnerImage    = "MCPTOOLSET_RUNNER_IMAGE"
	envEndpoints      = "MCPTOOLSET_ENDPOINTS"
	envDefaultTimeout = "MCPTOOLSET_DEFAULT_TIMEOUT_SECONDS"
	envListenAddr     = "MCPTOOLSET_LISTEN_ADDR"
	envCleanupOnly    = "MCPTOOLSET_CLEANUP_ONLY"
)

const (
	defaultListenAddr    = ":8080"
	defaultExecTimeout   = 60 * time.Second
	serverName           = "mcp-code-mode-dispatcher"
	serverVersion        = "v0.1.0"
	mcpPath              = "/mcp"
	readHeaderTimeoutSec = 10
	// orphanSweepInterval is how often the dispatcher deletes execution
	// sandboxes of its toolset that an earlier dispatcher left behind.
	orphanSweepInterval  = 5 * time.Minute
	orphanSweepTimeout   = time.Minute
	sweepShutdownTimeout = time.Second
	// reviewQPS and reviewBurst bound the access review calls to the API server.
	reviewQPS   = 50
	reviewBurst = 100
)

// The dispatcher drains in-flight requests, then waits for the sandbox
// cleanup of executions it had to interrupt. The MCPToolset controller sets
// the pod's terminationGracePeriodSeconds above the sum of both budgets.
// Variables so tests can shorten them.
var (
	dispatcherShutdownTimeout = 25 * time.Second
	// sandboxCleanupWait covers the executor's detached sandbox deletion.
	sandboxCleanupWait = 35 * time.Second
)

// errDrainTimeout reports in-flight requests that did not finish within
// dispatcherShutdownTimeout and were interrupted.
var errDrainTimeout = errors.New("in-flight requests did not finish before the shutdown deadline")

func main() {
	ctrl.SetLogger(zap.New(zap.UseDevMode(true)))
	logger := log.Log.WithName("execute-code")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, logger)
	stop()
	if err != nil {
		logger.Error(err, "dispatcher exited")
		os.Exit(1)
	}
}

func run(ctx context.Context, logger logr.Logger) error {
	if os.Getenv(envCleanupOnly) == "true" {
		return runToolsetCleanup(ctx, logger)
	}
	if os.Getenv(envNamespace) == "" || os.Getenv(envToolset) == "" {
		return errors.New("dispatcher requires a toolset name and namespace")
	}
	tlsConfig, err := dispatcherTLSConfig(ctx, logger, os.Getenv(codemode.EnvDispatcherTLSDir))
	if err != nil {
		return err
	}
	apiConfig, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("configuring dispatcher access reviews: %w", err)
	}
	apiConfig.Timeout = 5 * time.Second
	// Each MCP request costs a TokenReview and a SubjectAccessReview. The
	// client-go default of 5 QPS would throttle a few concurrent sessions.
	apiConfig.QPS, apiConfig.Burst = reviewQPS, reviewBurst
	reviewer, err := kubernetes.NewForConfig(apiConfig)
	if err != nil {
		return fmt.Errorf("creating dispatcher access review client: %w", err)
	}
	d, addr, err := buildDispatcher()
	if err != nil {
		return fmt.Errorf("building dispatcher: %w", err)
	}
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", addr, err)
	}
	access := dispatcherAccess(reviewer, d.namespace, d.toolset)
	return runDispatcher(ctx, d, tls.NewListener(listener, tlsConfig), logger, access)
}

// dispatcherTLSConfig serves the mounted certificate pair. A watcher reloads
// the pair when the Secret rotates, so handshakes never parse the key.
func dispatcherTLSConfig(ctx context.Context, logger logr.Logger, dir string) (*tls.Config, error) {
	if dir == "" {
		return nil, errors.New("dispatcher HTTPS certificate directory is required")
	}
	watcher, err := certwatcher.New(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return nil, fmt.Errorf("loading dispatcher HTTPS certificate: %w", err)
	}
	go func() {
		if err := watcher.Start(ctx); err != nil {
			logger.Error(err, "watching the dispatcher HTTPS certificate")
		}
	}()
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: watcher.GetCertificate}, nil
}

// runToolsetCleanup is the one-shot entry point for the controller's cleanup
// Job. No dispatcher listens for requests while the Job owns cleanup.
func runToolsetCleanup(ctx context.Context, logger logr.Logger) error {
	namespace, toolset := os.Getenv(envNamespace), os.Getenv(envToolset)
	if namespace == "" || toolset == "" {
		return errors.New("cleanup requires a toolset name and namespace")
	}
	gateway, err := openshell.New(os.Getenv(codemode.EnvOpenShellConfigDir))
	if err != nil {
		return fmt.Errorf("configuring OpenShell cleanup: %w", err)
	}
	sweepCtx, cancel := context.WithTimeout(ctx, orphanSweepTimeout)
	deleted, cleanupErr := gateway.CleanupToolset(sweepCtx, namespace, toolset)
	cancel()
	if deleted > 0 {
		logger.Info("Deleted OpenShell sandboxes", "namespace", namespace, "toolset", toolset, "count", deleted)
	}
	return errors.Join(cleanupErr, gateway.Close())
}

func runDispatcher(ctx context.Context, d *dispatcher, listener net.Listener, logger logr.Logger, access func(http.Handler) http.Handler) error {
	sweepCtx, cancelSweep := context.WithCancel(ctx)
	defer cancelSweep()
	sweepDone := make(chan struct{})

	go func() {
		defer close(sweepDone)
		if sweeper, ok := d.executor.(orphanSweeper); ok {
			sweepOrphans(sweepCtx, logger, sweeper, d.namespace, d.toolset)
		}
	}()

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		s := mcp.NewServer(&mcp.Implementation{Name: serverName, Version: serverVersion}, nil)
		d.register(s)
		return s
	}, &mcp.StreamableHTTPOptions{SessionTimeout: 5 * time.Minute})

	mux := http.NewServeMux()
	mux.Handle(mcpPath, access(handler))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: readHeaderTimeoutSec * time.Second,
		ReadTimeout:       30 * time.Second,
	}
	logger.Info("serving execute_code", "toolset", d.toolset, "addr", listener.Addr().String())
	if err := serveDispatcher(ctx, srv, listener); errors.Is(err, errDrainTimeout) {
		// Interrupted executions still delete their sandboxes below, so an
		// incomplete drain is not a failure of the dispatcher.
		logger.Info("Interrupted in-flight requests at shutdown", "reason", err.Error())
	} else if err != nil {
		return err
	}
	if !d.waitForExecutions(sandboxCleanupWait) {
		logger.Info("Sandbox cleanup of interrupted executions did not finish before shutdown; the orphan sweep of the next dispatcher deletes the rest")
	}

	timer := time.NewTimer(sweepShutdownTimeout)
	defer timer.Stop()
	select {
	case <-sweepDone:
	case <-timer.C:
		return errors.New("timed out waiting for the orphan sweep to stop")
	}
	if closer, ok := d.executor.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

func serveDispatcher(ctx context.Context, srv *http.Server, listener net.Listener) error {
	served := make(chan error, 1)
	go func() { served <- srv.Serve(listener) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}

	// A fresh context gives in-flight calls time to finish after the signal.
	drain, cancel := context.WithTimeout(context.Background(), dispatcherShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(drain); err != nil {
		// Closing the connections cancels the remaining requests, so their
		// executions return and delete their sandboxes.
		if closeErr := srv.Close(); closeErr != nil {
			return errors.Join(fmt.Errorf("draining dispatcher: %w", err), closeErr)
		}
		return errDrainTimeout
	}
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// buildDispatcher assembles the dispatcher from the environment and connects
// it to the OpenShell gateway. It needs neither the operator nor the
// Kubernetes API.
func buildDispatcher() (*dispatcher, string, error) {
	executor, err := openshell.New(os.Getenv(codemode.EnvOpenShellConfigDir))
	if err != nil {
		return nil, "", fmt.Errorf("configuring OpenShell executor: %w", err)
	}

	runnerImage := os.Getenv(envRunnerImage)
	if runnerImage == "" {
		_ = executor.Close()
		return nil, "", errors.New("dispatcher requires a runner image")
	}

	endpoints, err := codemode.UnmarshalEndpoints(os.Getenv(envEndpoints))
	if err != nil {
		_ = executor.Close()
		return nil, "", fmt.Errorf("parsing endpoints: %w", err)
	}

	d := &dispatcher{
		toolset:        os.Getenv(envToolset),
		executor:       executor,
		namespace:      os.Getenv(envNamespace),
		runnerImage:    runnerImage,
		endpoints:      endpoints,
		defaultTimeout: parseTimeoutSeconds(os.Getenv(envDefaultTimeout), defaultExecTimeout),
		startBudget:    openshell.SandboxReadyTimeout,
		sem:            make(chan struct{}, maxConcurrentExecutions),
		discoverySem:   make(chan struct{}, maxConcurrentDiscoveries),
	}

	addr := os.Getenv(envListenAddr)
	if addr == "" {
		addr = defaultListenAddr
	}
	return d, addr, nil
}

// orphanSweeper deletes execution sandboxes that outlived their execution.
type orphanSweeper interface {
	SweepOrphans(ctx context.Context, namespace, toolset string) (int, error)
}

// sweepOrphans runs the orphan sweep at startup and then every
// orphanSweepInterval until ctx is done. A dispatcher that stopped
// mid-execution can leave a sandbox behind, and that sandbox only becomes old
// enough to delete after the restart, so a single startup sweep is not enough.
func sweepOrphans(ctx context.Context, logger logr.Logger, sweeper orphanSweeper, namespace, toolset string) {
	ticker := time.NewTicker(orphanSweepInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		sweepCtx, cancel := context.WithTimeout(ctx, orphanSweepTimeout)
		deleted, err := sweeper.SweepOrphans(sweepCtx, namespace, toolset)
		cancel()
		if err != nil && ctx.Err() == nil {
			logger.Error(err, "deleting orphaned OpenShell sandboxes", "toolset", toolset)
		}
		if deleted > 0 {
			logger.Info("Deleted orphaned OpenShell sandboxes", "toolset", toolset, "count", deleted)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// parseTimeoutSeconds falls back to def on invalid input and caps valid values
// before converting to a duration.
func parseTimeoutSeconds(s string, def time.Duration) time.Duration {
	if s == "" {
		return def
	}
	secs, err := strconv.ParseInt(s, 10, 64)
	if err != nil || secs <= 0 {
		return def
	}
	return time.Duration(min(secs, int64(maxTimeout/time.Second))) * time.Second
}
