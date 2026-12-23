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
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/ai-openshell/sdk-go/proto/openshellv1"
	"github.com/go-logr/logr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode/openshell"
)

func TestParseTimeoutSeconds(t *testing.T) {
	const def = 42 * time.Second
	cases := []struct {
		name string
		in   string
		want time.Duration
	}{
		{"empty falls back to default", "", def},
		{"non-numeric falls back to default", "abc", def},
		{"zero falls back to default", "0", def},
		{"negative falls back to default", "-5", def},
		{"positive is seconds", "90", 90 * time.Second},
		{"above cap is clamped", "3601", maxTimeout},
		{"clamp before duration overflow", "9223372037", maxTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseTimeoutSeconds(tc.in, def); got != tc.want {
				t.Errorf("parseTimeoutSeconds(%q) = %v; want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestTimeoutFor(t *testing.T) {
	d := testDispatcher(&fakeExecutor{}) // defaultTimeout = 60s
	cases := []struct {
		name    string
		seconds int
		want    time.Duration
	}{
		{"zero uses dispatcher default", 0, 60 * time.Second},
		{"negative uses dispatcher default", -1, 60 * time.Second},
		{"positive caller value honoured", 30, 30 * time.Second},
		{"above cap is clamped to maxTimeout", int(maxTimeout.Seconds()) + 60, maxTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := d.timeoutFor(tc.seconds); got != tc.want {
				t.Errorf("timeoutFor(%d) = %v; want %v", tc.seconds, got, tc.want)
			}
		})
	}
}

// TestBuildDispatcherRequiresOpenShellConfig confirms the dispatcher refuses to
// start without the OpenShell gateway configuration, so the failure is a clear
// configuration error rather than a failure on the first execution.
func TestBuildDispatcherRequiresOpenShellConfig(t *testing.T) {
	t.Setenv(codemode.EnvOpenShellConfigDir, "")
	if _, _, err := buildDispatcher(); err == nil || !strings.Contains(err.Error(), "gateway configuration") {
		t.Fatalf("buildDispatcher error = %v, want missing gateway configuration error", err)
	}
}

type dispatcherTestGateway struct {
	pb.UnimplementedOpenShellServer
}

func (*dispatcherTestGateway) GetCurrentUser(context.Context, *pb.GetCurrentUserRequest) (*pb.GetCurrentUserResponse, error) {
	return &pb.GetCurrentUserResponse{Subject: "dispatcher"}, nil
}

func (*dispatcherTestGateway) ListSandboxes(context.Context, *pb.ListSandboxesRequest) (*pb.ListSandboxesResponse, error) {
	return &pb.ListSandboxesResponse{}, nil
}

func configureTestGateway(t *testing.T) {
	t.Helper()
	grpcServer := grpc.NewServer()
	t.Cleanup(grpcServer.Stop)
	pb.RegisterOpenShellServer(grpcServer, &dispatcherTestGateway{})
	gateway := httptest.NewUnstartedServer(grpcServer)
	gateway.EnableHTTP2 = true
	gateway.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	gateway.StartTLS()
	t.Cleanup(gateway.Close)

	dir := t.TempDir()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: gateway.Certificate().Raw})
	key, err := x509.MarshalPKCS8PrivateKey(gateway.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{
		"address": []byte(gateway.Listener.Addr().String()),
		"ca.crt":  cert,
		"tls.crt": cert,
		"tls.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(codemode.EnvOpenShellConfigDir, dir)
}

func TestDispatcherTLSConfig(t *testing.T) {
	if _, err := dispatcherTLSConfig(t.Context(), logr.Discard(), ""); err == nil {
		t.Fatal("dispatcherTLSConfig accepted an empty certificate directory")
	}
	if _, err := dispatcherTLSConfig(t.Context(), logr.Discard(), t.TempDir()); err == nil ||
		!strings.Contains(err.Error(), "loading dispatcher HTTPS certificate") {
		t.Fatalf("dispatcherTLSConfig error = %v, want the missing certificate error", err)
	}
	configureTestGateway(t)
	config, err := dispatcherTLSConfig(t.Context(), logr.Discard(), os.Getenv(codemode.EnvOpenShellConfigDir))
	if err != nil {
		t.Fatal(err)
	}
	cert, err := config.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil || cert == nil || len(cert.Certificate) == 0 {
		t.Fatalf("GetCertificate() = %v, %v; want the mounted certificate", cert, err)
	}
	if config.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %x, want TLS 1.2", config.MinVersion)
	}
}

func TestRunToolsetCleanup(t *testing.T) {
	t.Setenv(envCleanupOnly, "true")
	t.Setenv(envToolset, "")
	t.Setenv(envNamespace, "tenant")
	if err := run(t.Context(), logr.Discard()); err == nil || !strings.Contains(err.Error(), "toolset name and namespace") {
		t.Fatalf("run error = %v, want the missing scope error", err)
	}

	configureTestGateway(t)
	t.Setenv(envToolset, "ops")
	// Cleanup needs the scope and gateway only.
	t.Setenv(envEndpoints, "invalid dispatcher endpoints")
	t.Setenv(envListenAddr, "invalid dispatcher listen address")
	if err := run(t.Context(), logr.Discard()); err != nil {
		t.Fatal(err)
	}
}

func TestBuildDispatcher(t *testing.T) {
	configureTestGateway(t)
	t.Setenv(envToolset, "ops")
	t.Setenv(envNamespace, "tenant")
	t.Setenv(envRunnerImage, "example.test/runner:v1")
	t.Setenv(envDefaultTimeout, "45")
	t.Setenv(envEndpoints, `[{"server":"inventory","url":"http://inventory.tenant.svc:8080/mcp"}]`)

	for _, listen := range []string{"", "127.0.0.1:8081"} {
		t.Setenv(envListenAddr, listen)
		d, addr, err := buildDispatcher()
		if err != nil {
			t.Fatal(err)
		}
		executor, ok := d.executor.(*openshell.Executor)
		if !ok {
			t.Fatalf("executor = %T, want an OpenShell executor", d.executor)
		}
		t.Cleanup(func() { _ = executor.Close() })

		wantAddr := defaultListenAddr
		if listen != "" {
			wantAddr = listen
		}
		if addr != wantAddr || d.toolset != "ops" || d.namespace != "tenant" ||
			d.runnerImage != "example.test/runner:v1" || d.defaultTimeout != 45*time.Second ||
			d.startBudget != openshell.SandboxReadyTimeout || cap(d.sem) != maxConcurrentExecutions {
			t.Fatalf("unexpected dispatcher config at %q: %+v", addr, d)
		}
		if len(d.endpoints) != 1 || d.endpoints[0].Server != "inventory" ||
			d.endpoints[0].URL != "http://inventory.tenant.svc:8080/mcp" {
			t.Fatalf("endpoints = %+v, want the inventory endpoint", d.endpoints)
		}
	}

	t.Setenv(envEndpoints, `[{"server":`)
	if _, _, err := buildDispatcher(); err == nil || !strings.Contains(err.Error(), "parsing endpoints") {
		t.Fatalf("buildDispatcher error = %v, want the malformed endpoint configuration error", err)
	}

	t.Setenv(envRunnerImage, "")
	if _, _, err := buildDispatcher(); err == nil || !strings.Contains(err.Error(), "runner image") {
		t.Fatalf("buildDispatcher error = %v, want the missing runner image error", err)
	}
}

func TestServeDispatcherDrainsInFlightRequest(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	shutdown, stop := context.WithCancel(ctx)
	defer stop()
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	started := make(chan struct{})
	draining := make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-draining:
			if r.Context().Err() == nil {
				w.WriteHeader(http.StatusNoContent)
			}
		case <-r.Context().Done():
		}
	})}
	server.RegisterOnShutdown(func() { close(draining) })
	served := make(chan error, 1)
	go func() { served <- serveDispatcher(shutdown, server, listener) }()
	go func() {
		select {
		case <-started:
			stop()
		case <-ctx.Done():
		}
	}()

	address := listener.Addr().String()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("in-flight request returned status %d", response.StatusCode)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("dispatcher did not shut down after the request drained")
	}
	var dialer net.Dialer
	if conn, err := dialer.DialContext(ctx, "tcp", address); err == nil {
		_ = conn.Close()
		t.Fatal("dispatcher still accepts connections after shutdown")
	}
}

type shutdownTestExecutor struct {
	executor
	sweepStarted chan struct{}
	sweepStopped chan struct{}
	closed       bool
}

func (e *shutdownTestExecutor) SweepOrphans(ctx context.Context, _, _ string) (int, error) {
	close(e.sweepStarted)
	<-ctx.Done()
	close(e.sweepStopped)
	return 0, ctx.Err()
}

func (e *shutdownTestExecutor) Close() error {
	select {
	case <-e.sweepStopped:
		e.closed = true
		return nil
	default:
		return errors.New("gateway closed before the sweep stopped")
	}
}

func TestRunDispatcherStopsSweepBeforeClosingGateway(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	shutdown, stop := context.WithCancel(ctx)
	defer stop()
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	exec := &shutdownTestExecutor{
		executor:     &fakeExecutor{},
		sweepStarted: make(chan struct{}),
		sweepStopped: make(chan struct{}),
	}
	served := make(chan error, 1)
	go func() {
		served <- runDispatcher(shutdown, testDispatcher(exec), listener, logr.Discard(), func(handler http.Handler) http.Handler { return handler })
	}()

	// A dedicated transport lets the test close its idle keep-alive connections.
	// http.Server.Shutdown treats a connection that never sent a request as idle
	// only after 5s, which is as long as the whole test may run.
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             "http://" + listener.Addr().String() + mcpPath,
		HTTPClient:           &http.Client{Transport: transport},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	transport.CloseIdleConnections()
	select {
	case <-exec.sweepStarted:
	case <-ctx.Done():
		t.Fatal("orphan sweep did not start")
	}
	stop()
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
		if !exec.closed {
			t.Fatal("gateway was not closed")
		}
	case <-ctx.Done():
		t.Fatal("dispatcher did not stop")
	}
}

type recordingSweeper struct {
	namespaces, toolsets []string
	cancel               context.CancelFunc
}

func (s *recordingSweeper) SweepOrphans(_ context.Context, namespace, toolset string) (int, error) {
	s.namespaces = append(s.namespaces, namespace)
	s.toolsets = append(s.toolsets, toolset)
	if s.cancel != nil {
		s.cancel()
	}
	return 0, nil
}

// TestSweepOrphansRunsAtStartup checks that the dispatcher sweeps its own
// toolset immediately rather than only after the first interval.
func TestSweepOrphansRunsAtStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sweeper := &recordingSweeper{cancel: cancel}
	sweepOrphans(ctx, logr.Discard(), sweeper, "tenant", "ops")
	if len(sweeper.toolsets) != 1 || sweeper.namespaces[0] != "tenant" || sweeper.toolsets[0] != "ops" {
		t.Fatalf("sweeps = %v %v; want one sweep of tenant/ops", sweeper.namespaces, sweeper.toolsets)
	}
}

func TestSweepOrphansSkipsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sweeper := &recordingSweeper{}
	sweepOrphans(ctx, logr.Discard(), sweeper, "tenant", "ops")
	if len(sweeper.toolsets) != 0 {
		t.Fatalf("sweeps = %v; want none after cancellation", sweeper.toolsets)
	}
}

func TestServeDispatcherInterruptsRequestsAfterDrainTimeout(t *testing.T) {
	previous := dispatcherShutdownTimeout
	dispatcherShutdownTimeout = 100 * time.Millisecond
	t.Cleanup(func() { dispatcherShutdownTimeout = previous })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	shutdown, stop := context.WithCancel(ctx)
	defer stop()
	var config net.ListenConfig
	listener, err := config.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()

	started, interrupted := make(chan struct{}), make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(interrupted)
	})}
	served := make(chan error, 1)
	go func() { served <- serveDispatcher(shutdown, server, listener) }()
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listener.Addr().String(), nil)
		if err != nil {
			return
		}
		if response, err := http.DefaultClient.Do(req); err == nil {
			_ = response.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("request did not start")
	}
	stop()
	select {
	case err := <-served:
		if !errors.Is(err, errDrainTimeout) {
			t.Fatalf("serveDispatcher error = %v, want the drain timeout", err)
		}
	case <-ctx.Done():
		t.Fatal("dispatcher did not stop after the drain timeout")
	}
	select {
	case <-interrupted:
	case <-ctx.Done():
		t.Fatal("the remaining request was not interrupted")
	}
}

// cleanupExecutor blocks until its execution is interrupted and then spends
// cleanupDelay deleting its sandbox.
type cleanupExecutor struct {
	started      chan struct{}
	cleanupDelay time.Duration
	cleaned      atomic.Bool
}

func (e *cleanupExecutor) Execute(ctx context.Context, _ codemode.RunnerSpec) ([]byte, error) {
	close(e.started)
	<-ctx.Done()
	time.Sleep(e.cleanupDelay)
	e.cleaned.Store(true)
	return nil, ctx.Err()
}

func TestWaitForExecutionsWaitsForSandboxCleanup(t *testing.T) {
	exec := &cleanupExecutor{started: make(chan struct{}), cleanupDelay: 100 * time.Millisecond}
	d := testDispatcher(exec)
	if !d.waitForExecutions(time.Millisecond) {
		t.Fatal("an idle dispatcher must not wait")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = d.executeInSandbox(ctx, codemode.RunnerSpec{Timeout: time.Second}, time.Second)
	}()
	<-exec.started
	if d.waitForExecutions(10 * time.Millisecond) {
		t.Fatal("waitForExecutions returned while an execution was running")
	}
	cancel()
	if !d.waitForExecutions(5*time.Second) || !exec.cleaned.Load() {
		t.Fatal("waitForExecutions returned before the sandbox cleanup finished")
	}
	<-done
}

// gatedExecutor reports each execution on started and blocks it until a value
// arrives on release.
type gatedExecutor struct {
	started chan struct{}
	release chan struct{}
}

func (e *gatedExecutor) Execute(ctx context.Context, _ codemode.RunnerSpec) ([]byte, error) {
	select {
	case e.started <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-e.release:
		return []byte(`{"result":"ok"}`), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestWaitForExecutionsCountsRequestsQueuedForASlot(t *testing.T) {
	exec := &gatedExecutor{started: make(chan struct{}), release: make(chan struct{})}
	d := testDispatcher(exec)
	d.sem = make(chan struct{}, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var finished sync.WaitGroup
	execute := func() {
		finished.Go(func() {
			_, _ = d.executeInSandbox(ctx, codemode.RunnerSpec{Timeout: time.Second}, 5*time.Second)
		})
	}
	defer finished.Wait()
	defer cancel()

	execute()
	<-exec.started
	// The second request waits for the only slot.
	execute()
	deadline := time.Now().Add(5 * time.Second)
	for {
		d.executions.mu.Lock()
		running := d.executions.running
		d.executions.mu.Unlock()
		if running == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("tracked operations = %d, want the queued request counted too", running)
		}
		time.Sleep(time.Millisecond)
	}

	// Shutdown starts waiting. The first execution then finishes and hands
	// its slot to the queued one, which shutdown must still wait for.
	waited := make(chan bool, 1)
	go func() { waited <- d.waitForExecutions(5 * time.Second) }()
	exec.release <- struct{}{}
	<-exec.started
	select {
	case <-waited:
		t.Fatal("waitForExecutions returned while the queued request ran in its sandbox")
	case <-time.After(50 * time.Millisecond):
	}
	exec.release <- struct{}{}
	if !<-waited {
		t.Fatal("waitForExecutions did not return after every execution finished")
	}
}
