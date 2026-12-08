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
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	ctrl "sigs.k8s.io/controller-runtime"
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
	orphanSweepInterval = 5 * time.Minute
	orphanSweepTimeout  = time.Minute
)

func main() {
	ctrl.SetLogger(zap.New(zap.UseDevMode(true)))
	logger := log.Log.WithName("execute-code")

	d, addr, err := buildDispatcher()
	if err != nil {
		logger.Error(err, "failed to build dispatcher")
		os.Exit(1)
	}

	if sweeper, ok := d.executor.(orphanSweeper); ok {
		// The sweep runs for the lifetime of the process.
		go sweepOrphans(context.Background(), logger, sweeper, d.namespace, d.toolset)
	}

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		s := mcp.NewServer(&mcp.Implementation{Name: serverName, Version: serverVersion}, nil)
		d.register(s)
		return s
	}, &mcp.StreamableHTTPOptions{SessionTimeout: 5 * time.Minute})

	mux := http.NewServeMux()
	mux.Handle(mcpPath, handler)

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: readHeaderTimeoutSec * time.Second,
		ReadTimeout:       30 * time.Second,
	}
	logger.Info("serving execute_code", "toolset", d.toolset, "addr", addr)
	if err := srv.ListenAndServe(); err != nil {
		logger.Error(err, "server exited")
		os.Exit(1)
	}
}

// buildDispatcher assembles the dispatcher from the environment and connects
// it to the OpenShell gateway. It needs neither the operator nor the
// Kubernetes API.
func buildDispatcher() (*dispatcher, string, error) {
	executor, err := openshell.New(os.Getenv(codemode.EnvOpenShellConfigDir))
	if err != nil {
		return nil, "", fmt.Errorf("configuring OpenShell executor: %w", err)
	}

	endpoints, err := codemode.UnmarshalEndpoints(os.Getenv(envEndpoints))
	if err != nil {
		return nil, "", fmt.Errorf("parsing endpoints: %w", err)
	}

	d := &dispatcher{
		toolset:        os.Getenv(envToolset),
		executor:       executor,
		namespace:      os.Getenv(envNamespace),
		runnerImage:    os.Getenv(envRunnerImage),
		endpoints:      endpoints,
		defaultTimeout: parseTimeoutSeconds(os.Getenv(envDefaultTimeout), defaultExecTimeout),
		startBudget:    openshell.SandboxReadyTimeout,
		sem:            make(chan struct{}, maxConcurrentExecutions),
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
	for {
		sweepCtx, cancel := context.WithTimeout(ctx, orphanSweepTimeout)
		deleted, err := sweeper.SweepOrphans(sweepCtx, namespace, toolset)
		cancel()
		if err != nil {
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

// parseTimeoutSeconds parses a seconds string, falling back to def when empty or
// invalid.
func parseTimeoutSeconds(s string, def time.Duration) time.Duration {
	if s == "" {
		return def
	}
	secs, err := strconv.Atoi(s)
	if err != nil || secs <= 0 {
		return def
	}
	return time.Duration(secs) * time.Second
}
