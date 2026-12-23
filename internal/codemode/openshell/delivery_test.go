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
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	openv1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"github.com/ai-openshell/sdk-go/openshell/v1/fake"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

// execCall is one recorded exec call, including the deadline of its context.
type execCall struct {
	command  []string
	options  openv1.ExecOptions
	deadline time.Time
}

// testClient wraps the SDK fake, which implements neither exec nor deadline
// inspection, with a scriptable exec client and a recording WaitReady.
type testClient struct {
	*fake.Client
	exec      *testExec
	sandboxes *testSandboxes
}

func newTestClient(t *testing.T, run func(ctx context.Context, call execCall) (*openv1.ExecResult, error)) *testClient {
	t.Helper()
	client := fake.NewClient()
	t.Cleanup(func() { _ = client.Close() })
	return &testClient{
		Client:    client,
		exec:      &testExec{run: run},
		sandboxes: &testSandboxes{SandboxInterface: client.Sandboxes()},
	}
}

func (c *testClient) Exec() openv1.ExecInterface         { return c.exec }
func (c *testClient) Sandboxes() openv1.SandboxInterface { return c.sandboxes }

type testExec struct {
	openv1.ExecInterface
	mu     sync.Mutex
	calls  []execCall
	run    func(ctx context.Context, call execCall) (*openv1.ExecResult, error)
	stream *testExecStream
}

func (x *testExec) Stream(
	ctx context.Context, _, _ string, command []string, opts ...openv1.ExecOptions,
) (openv1.ExecStream, error) {
	call := execCall{command: command}
	if len(opts) > 0 {
		call.options = opts[0]
	}
	call.deadline, _ = ctx.Deadline()
	x.mu.Lock()
	x.calls = append(x.calls, call)
	x.mu.Unlock()
	if x.stream != nil {
		return x.stream, nil
	}
	result, err := x.run(ctx, call)
	if err != nil {
		return nil, err
	}
	return &testExecStream{
		chunks: []openv1.ExecChunk{
			{Stream: openv1.StreamStdout, Data: result.Stdout},
			{Stream: openv1.StreamStderr, Data: result.Stderr},
		},
		exitCode: result.ExitCode,
	}, nil
}

type testExecStream struct {
	chunks   []openv1.ExecChunk
	exitCode int
	nextErr  error
	exitErr  error
	closed   bool
}

func (s *testExecStream) Next() (*openv1.ExecChunk, error) {
	if len(s.chunks) == 0 {
		if s.nextErr != nil {
			return nil, s.nextErr
		}
		return nil, io.EOF
	}
	chunk := s.chunks[0]
	s.chunks = s.chunks[1:]
	return &chunk, nil
}

func (s *testExecStream) ExitCode() (int, error) { return s.exitCode, s.exitErr }

func (s *testExecStream) Close() error {
	s.closed = true
	return nil
}

type testSandboxes struct {
	openv1.SandboxInterface
	createCalls    int
	readyDeadline  time.Time
	deleted        string
	deleteCalls    []string
	deletionResult *openv1.DeletionResult
	get            func() (*openv1.Sandbox, error)
}

func (s *testSandboxes) Create(
	ctx context.Context, workspace, name string, spec *openv1.SandboxSpec, opts ...openv1.CreateOption,
) (*openv1.Sandbox, error) {
	s.createCalls++
	return s.SandboxInterface.Create(ctx, workspace, name, spec, opts...)
}

func (s *testSandboxes) Delete(
	ctx context.Context, workspace, name string, opts ...openv1.DeleteOptions,
) (*openv1.DeletionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.deleted = name
	s.deleteCalls = append(s.deleteCalls, name)
	if s.deletionResult != nil {
		return s.deletionResult, nil
	}
	return s.SandboxInterface.Delete(ctx, workspace, name, opts...)
}

func (s *testSandboxes) Get(ctx context.Context, workspace, name string) (*openv1.Sandbox, error) {
	if s.get != nil {
		return s.get()
	}
	return s.SandboxInterface.Get(ctx, workspace, name)
}

func (s *testSandboxes) WaitReady(
	ctx context.Context, workspace, name string, opts ...openv1.WaitOptions,
) (*openv1.Sandbox, error) {
	s.readyDeadline, _ = ctx.Deadline()
	return s.SandboxInterface.WaitReady(ctx, workspace, name, opts...)
}

func testSpec(code string) codemode.RunnerSpec {
	return codemode.RunnerSpec{
		Namespace: "tenant", Toolset: "ops", RunnerImage: "example.test/runner:v1", Code: code,
		Timeout:          time.Minute,
		AllowedEndpoints: []codemode.Endpoint{{Server: "test", URL: "http://allowed.ns.svc.cluster.local:8080/mcp"}},
	}
}

// localShell runs each exec call with the local /bin/sh. It points the input
// directory at dir and replaces the runner with a script that records its
// arguments and environment.
func localShell(t *testing.T, dir string) func(context.Context, execCall) (*openv1.ExecResult, error) {
	t.Helper()
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("requires /bin/sh")
	}
	runner := filepath.Join(t.TempDir(), "runner")
	script := "#!/bin/sh\necho \"$@\" > \"$2/args.out\"\nenv > \"$2/env.out\"\necho '{\"result\":1}'\n"
	if err := os.WriteFile(runner, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context, call execCall) (*openv1.ExecResult, error) {
		args := append([]string{}, call.command...)
		if args[4] != inputDir || args[5] != runnerPath {
			t.Fatalf("unexpected fixed arguments: %q", args[:6])
		}
		args[4], args[5] = dir, runner
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		for key, value := range call.options.Env {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		exitCode := 0
		if err := cmd.Run(); err != nil {
			exitErr, ok := err.(*exec.ExitError)
			if !ok {
				return nil, err
			}
			exitCode = exitErr.ExitCode()
		}
		return &openv1.ExecResult{
			Stdout: []byte(stdout.String()), Stderr: []byte(stderr.String()), ExitCode: exitCode,
		}, nil
	}
}

// testScript returns a script of exactly size bytes with quotes, newlines,
// shell metacharacters, non-ASCII text, and every byte value except NUL.
func testScript(size int) string {
	var b strings.Builder
	for i := 1; i < 256; i++ {
		b.WriteByte(byte(i))
	}
	for b.Len() < size {
		b.WriteString("var s = 'it''s ünïcødé 🙂';\nreturn \"$(id)\" + `x` + $HOME;\n")
	}
	return b.String()[:size]
}

// TestExecuteDeliversScriptInOneCall checks that a script at the dispatcher's
// 64 KiB limit reaches the runner byte for byte in a single exec call that
// stays within the gateway and sandbox limits, and that the runner runs in
// file-input mode.
func TestExecuteDeliversScriptInOneCall(t *testing.T) {
	code := testScript(64 * 1024)
	dir := t.TempDir()
	client := newTestClient(t, localShell(t, dir))
	e := &Executor{gateway: client, workspace: defaultWorkspace}

	out, err := e.Execute(t.Context(), testSpec(code))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "{\"result\":1}\n" {
		t.Fatalf("unexpected runner output %q", out)
	}

	calls := client.exec.calls
	if len(calls) != 1 {
		t.Fatalf("a %d byte script used %d exec calls; want 1", len(code), len(calls))
	}
	call := calls[0]
	for i, arg := range call.command {
		if len(arg) > 32*1024 || !utf8.ValidString(arg) {
			t.Fatalf("argument %d is %d bytes or invalid UTF-8", i, len(arg))
		}
	}
	if size := len(gatewayCommandString(call.command, call.options.Env)); size > maxShellCommandBytes {
		t.Fatalf("the exec call assembles a %d byte command string", size)
	}

	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if read("code") != code {
		t.Fatal("the code file differs from the submitted script")
	}
	if read("timeout") != "60" ||
		!strings.Contains(read("endpoints.json"), "allowed.ns.svc.cluster.local") {
		t.Fatal("the runner input files do not match the execution")
	}
	if args := strings.TrimSpace(read("args.out")); args != "--input-dir "+dir {
		t.Fatalf("runner arguments = %q; want file-input mode", args)
	}
	if strings.Contains(read("env.out"), "CODEMODE_") {
		t.Fatal("the runner environment still holds the runner inputs")
	}
}

// gatewayCommandString assembles an exec call into one command string the way
// the OpenShell 0.1.11 gateway does (build_remote_exec_command in
// openshell-server). The sandbox runs that string with "sh -c".
func gatewayCommandString(command []string, env map[string]string) string {
	quote := func(value string) string {
		if value == "" {
			return "''"
		}
		if strings.Trim(value, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789./-_") == "" {
			return value
		}
		return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
	}
	keys := slices.Sorted(maps.Keys(env))
	parts := make([]string, 0, len(keys)+len(command))
	for _, key := range keys {
		parts = append(parts, key+"="+quote(env[key]))
	}
	for _, arg := range command {
		parts = append(parts, quote(arg))
	}
	return strings.Join(parts, " ")
}

// TestShellCommandLenMatchesGateway checks the executor's length calculation
// against the gateway's assembly for values that need no quoting, quoting,
// and quote escaping.
func TestShellCommandLenMatchesGateway(t *testing.T) {
	cases := []struct {
		command []string
		env     map[string]string
	}{
		{command: nil, env: nil},
		{command: []string{"/bin/sh", "-c", ""}, env: map[string]string{"A": "safe_value-1.0/x"}},
		{command: scriptCommand(testScript(4096)), env: map[string]string{"B": "it's", "A": "x y"}},
		{command: []string{"''", "a'b'c", "ünï"}, env: map[string]string{"EMPTY": ""}},
	}
	for i, c := range cases {
		if got, want := shellCommandLen(c.command, c.env), len(gatewayCommandString(c.command, c.env)); got != want {
			t.Errorf("case %d: shellCommandLen = %d; want %d", i, got, want)
		}
	}
}

func TestExecuteRejectsOversizeInputBeforeSandbox(t *testing.T) {
	scriptOverLimit := testSpec(strings.Repeat(" ", maxScriptBytes+1))
	commandOverLimit := testSpec(strings.Repeat(" ", maxScriptBytes))
	// The endpoint fits in its environment value, but quoting its path in
	// the assembled gateway command pushes the overall command over budget.
	commandOverLimit.AllowedEndpoints[0].URL += "/" + strings.Repeat("'", 10*1024)
	for _, tc := range []struct {
		name, diagnostic string
		spec             codemode.RunnerSpec
	}{
		{"script too large", "script is ", scriptOverLimit},
		{"command too large", "sandbox command ", commandOverLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient(t, func(context.Context, execCall) (*openv1.ExecResult, error) {
				t.Fatal("exec ran for oversize input")
				return nil, nil
			})
			e := &Executor{gateway: client, workspace: defaultWorkspace}
			_, err := e.Execute(t.Context(), tc.spec)
			if !errors.Is(err, codemode.ErrInputTooLarge) || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("Execute error = %v; want ErrInputTooLarge and %q", err, tc.diagnostic)
			}
			if client.sandboxes.createCalls != 0 || !client.sandboxes.readyDeadline.IsZero() || client.sandboxes.deleted != "" {
				t.Fatal("oversize input reached the sandbox lifecycle")
			}
		})
	}
}

func TestExecuteValidatesGatewayEnvironmentValueLimit(t *testing.T) {
	for _, overLimit := range []bool{false, true} {
		name := "at limit"
		if overLimit {
			name = "above limit"
		}
		t.Run(name, func(t *testing.T) {
			client := newTestClient(t, func(_ context.Context, call execCall) (*openv1.ExecResult, error) {
				if got := len(call.options.Env[codemode.EnvEndpoints]); got != maxExecValueBytes {
					t.Fatalf("endpoint value size = %d, want %d", got, maxExecValueBytes)
				}
				return &openv1.ExecResult{}, nil
			})
			e := &Executor{gateway: client, workspace: defaultWorkspace}
			spec := testSpec("return 1;")
			env, err := runnerEnv(spec)
			if err != nil {
				t.Fatal(err)
			}
			padding := maxExecValueBytes - len(env[codemode.EnvEndpoints])
			var wantErr error
			if overLimit {
				padding++
				wantErr = codemode.ErrInputTooLarge
			}
			spec.AllowedEndpoints[0].URL += "/" + strings.Repeat("a", padding-1)
			if err := ValidateEndpoints(spec.AllowedEndpoints); !errors.Is(err, wantErr) {
				t.Fatalf("ValidateEndpoints error = %v, want %v", err, wantErr)
			}
			_, err = e.Execute(t.Context(), spec)
			if overLimit {
				if !errors.Is(err, codemode.ErrInputTooLarge) {
					t.Fatalf("Execute error = %v, want ErrInputTooLarge", err)
				}
				if client.sandboxes.createCalls != 0 || !client.sandboxes.readyDeadline.IsZero() || client.sandboxes.deleted != "" {
					t.Fatal("oversize endpoint value reached the sandbox lifecycle")
				}
			} else if err != nil {
				t.Fatal(err)
			} else if client.sandboxes.createCalls != 1 {
				t.Fatalf("Create calls = %d, want 1 for an endpoint value at the limit", client.sandboxes.createCalls)
			}
		})
	}
}

// TestRunScriptTruncatesEarlierCode checks that a second execution in the
// same sandbox does not append to the script of the first one.
func TestRunScriptTruncatesEarlierCode(t *testing.T) {
	dir := t.TempDir()
	e := &Executor{gateway: newTestClient(t, localShell(t, dir)), workspace: defaultWorkspace}
	for _, code := range []string{"return 'first';", "return 2;", ""} {
		if _, err := e.run(t.Context(), "sandbox", scriptCommand(code), nil); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(filepath.Join(dir, "code")); err != nil || string(data) != code {
			t.Fatalf("code file = %q (%v); want %q", data, err, code)
		}
	}
}

// TestInputProgramFailsOnInvalidEncoding checks that the sandbox program
// exits with an error and does not start the runner when decoding fails.
func TestInputProgramFailsOnInvalidEncoding(t *testing.T) {
	dir := t.TempDir()
	run := localShell(t, dir)
	command := append(scriptCommand(""), "not base64 !")
	result, err := run(t.Context(), execCall{command: command})
	if err != nil {
		t.Fatal(err)
	}
	if result.ExitCode == 0 || !strings.Contains(string(result.Stderr), "decoding the script") {
		t.Fatalf("exit code %d, stderr %q; want a decoding failure", result.ExitCode, result.Stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "args.out")); !os.IsNotExist(err) {
		t.Fatal("the runner started after a decoding failure")
	}
}

func TestExecuteReportsStderrTail(t *testing.T) {
	client := newTestClient(t, nil)
	client.exec.stream = &testExecStream{
		chunks: []openv1.ExecChunk{
			{Stream: openv1.StreamStderr, Data: []byte(strings.Repeat("noise ", 2000))},
			{Stream: openv1.StreamStderr, Data: []byte("runner failed")},
		},
		exitCode: 2,
	}
	e := &Executor{gateway: client, workspace: defaultWorkspace}
	_, err := e.Execute(t.Context(), testSpec("return 1;"))
	if err == nil {
		t.Fatal("Execute succeeded; want an error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "exited with code 2") || !strings.HasSuffix(msg, "runner failed") {
		t.Fatalf("error does not report the exit code and stderr tail: %q", msg)
	}
	if len(msg) > stderrTailBytes+200 {
		t.Fatalf("error holds %d bytes; want a bounded stderr tail", len(msg))
	}
}

func TestExecuteReportsMemoryLimitKill(t *testing.T) {
	client := newTestClient(t, nil)
	client.exec.stream = &testExecStream{exitCode: oomKilledExitCode}
	e := &Executor{gateway: client, workspace: defaultWorkspace}
	_, err := e.Execute(t.Context(), testSpec("return 1;"))
	if err == nil || !strings.Contains(err.Error(), "sandbox memory limit of "+sandboxMemoryLimit) {
		t.Fatalf("Execute error = %v; want a hint about the sandbox memory limit", err)
	}
}

func TestExecuteBoundsStdout(t *testing.T) {
	for _, overLimit := range []bool{false, true} {
		name := "at limit"
		padding := ""
		if overLimit {
			name = "above limit"
			padding = "a"
		}
		t.Run(name, func(t *testing.T) {
			const start = `{"result":"`
			const end = `"}`
			stream := &testExecStream{
				chunks: []openv1.ExecChunk{
					{Stream: openv1.StreamStdout, Data: []byte(start + strings.Repeat("a", maxStdoutBytes-len(start)-len(end)))},
					{Stream: openv1.StreamStdout, Data: []byte(padding + end)},
				},
			}
			client := newTestClient(t, nil)
			client.exec.stream = stream
			e := &Executor{gateway: client, workspace: defaultWorkspace}
			got, err := e.Execute(t.Context(), testSpec("return 1;"))
			if overLimit {
				if got != nil || !errors.Is(err, codemode.ErrOutputTooLarge) {
					t.Fatalf("got %d output bytes and error %v, want output limit error", len(got), err)
				}
			} else if err != nil || len(got) != maxStdoutBytes || !strings.HasSuffix(string(got), end) {
				t.Fatalf("got %d output bytes and error %v, want complete result at the limit", len(got), err)
			}
			if !stream.closed || client.sandboxes.deleted == "" {
				t.Fatal("expected stream closure and sandbox deletion")
			}
		})
	}
}

func TestExecuteRejectsIncompleteStream(t *testing.T) {
	missingExit := errors.New("stream ended without exit event")
	transportError := errors.New("exec transport failed")
	for _, tt := range []struct {
		name   string
		stream testExecStream
		want   error
	}{
		{name: "missing exit", stream: testExecStream{exitErr: missingExit}, want: missingExit},
		{name: "transport error", stream: testExecStream{nextErr: transportError}, want: transportError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := newTestClient(t, nil)
			stream := tt.stream
			stream.chunks = []openv1.ExecChunk{{Stream: openv1.StreamStdout, Data: []byte(`{"result":1}`)}}
			client.exec.stream = &stream
			e := &Executor{gateway: client, workspace: defaultWorkspace}
			got, err := e.Execute(t.Context(), testSpec("return 1;"))
			if got != nil || !errors.Is(err, tt.want) {
				t.Fatalf("Execute = %q, %v, want %v", got, err, tt.want)
			}
			if !stream.closed || client.sandboxes.deleted == "" {
				t.Fatal("expected stream closure and sandbox deletion")
			}
		})
	}
}

// TestExecuteBudgetsReadinessSeparately checks that sandbox readiness has its
// own budget and that the execution timeout applies to the exec call only.
func TestExecuteBudgetsReadinessSeparately(t *testing.T) {
	client := newTestClient(t, func(context.Context, execCall) (*openv1.ExecResult, error) {
		return &openv1.ExecResult{Stdout: []byte(`{"result":1}`)}, nil
	})
	e := &Executor{gateway: client, workspace: defaultWorkspace}
	spec := testSpec("return 1;")
	spec.Timeout = time.Second
	start := time.Now()
	if _, err := e.Execute(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	ready := client.sandboxes.readyDeadline.Sub(start)
	if ready < SandboxReadyTimeout || ready > SandboxReadyTimeout+5*time.Second {
		t.Fatalf("readiness budget = %s; want %s", ready, SandboxReadyTimeout)
	}
	execution := client.exec.calls[0].deadline.Sub(start)
	if want := spec.Timeout + executionSlack; execution < want || execution > want+5*time.Second {
		t.Fatalf("execution budget = %s; want %s", execution, want)
	}
}

func TestExecuteRejectsTimeoutsOutsideRunnerContract(t *testing.T) {
	for _, timeout := range []time.Duration{-time.Second, 0, 500 * time.Millisecond, 1500 * time.Millisecond, time.Hour + time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			client := newTestClient(t, func(context.Context, execCall) (*openv1.ExecResult, error) {
				t.Fatal("invalid timeout reached the runner")
				return nil, nil
			})
			e := &Executor{gateway: client, workspace: defaultWorkspace}
			spec := testSpec("return 1;")
			spec.Timeout = timeout
			if _, err := e.Execute(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "execution timeout") {
				t.Fatalf("Execute error = %v; want invalid execution timeout", err)
			}
			if client.sandboxes.createCalls != 0 || !client.sandboxes.readyDeadline.IsZero() {
				t.Fatal("invalid timeout reached the sandbox lifecycle")
			}
		})
	}
}

func TestCreateSandboxSetsOwnerLabels(t *testing.T) {
	client := newTestClient(t, nil)
	e := &Executor{gateway: client, workspace: defaultWorkspace}
	spec := testSpec("return 1;")
	spec.Toolset = strings.Repeat("long-toolset-name.", 6) + "end"
	name, err := e.createSandbox(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	sandbox, err := client.Client.Sandboxes().Get(t.Context(), defaultWorkspace, name)
	if err != nil {
		t.Fatal(err)
	}
	labels := sandbox.Labels
	if labels[labelManagedBy] != managedByValue || labels[labelComponent] != componentValue ||
		labels[labelToolsetNamespace] != "tenant" || labels[labelTimeoutSeconds] != "60" {
		t.Fatalf("unexpected sandbox labels: %v", labels)
	}
	for key, value := range labels {
		if errs := validation.IsQualifiedName(key); len(errs) > 0 {
			t.Errorf("label key %q: %v", key, errs)
		}
		if errs := validation.IsValidLabelValue(value); len(errs) > 0 {
			t.Errorf("label %q value %q: %v", key, value, errs)
		}
	}
	if toolset := labels[labelToolset]; toolset == spec.Toolset || toolset != labelValue(spec.Toolset) ||
		labelValue(spec.Toolset+"x") == toolset {
		t.Fatalf("long toolset name is not shortened to a unique label value: %q", toolset)
	}
	if labelValue("ops") != "ops" {
		t.Fatal("a short toolset name must stay readable")
	}
}

func TestSweepOrphansDeletesOnlyOldOwnSandboxes(t *testing.T) {
	client := newTestClient(t, nil)
	e := &Executor{gateway: client, workspace: defaultWorkspace}
	own := func(timeout string) map[string]string {
		labels := ownerLabels("tenant", "ops")
		if timeout != "" {
			labels[labelTimeoutSeconds] = timeout
		}
		return labels
	}
	foreign := ownerLabels("tenant", "other")
	now := time.Now()
	limit := SandboxReadyTimeout + time.Minute + executionSlack + orphanGracePeriod
	for name, sandbox := range map[string]struct {
		labels map[string]string
		age    time.Duration
	}{
		"own-old":              {own("60"), limit + time.Minute},
		"own-young":            {own("60"), limit - time.Minute},
		"own-long-timeout":     {own("3000"), limit + time.Minute},
		"own-no-timeout-young": {own(""), limit + time.Minute},
		"own-no-timeout-old":   {own(""), 2 * time.Hour},
		"other-toolset":        {foreign, time.Hour * 3},
		"unlabelled":           {nil, time.Hour * 3},
	} {
		client.AddSandbox(defaultWorkspace, &openv1.Sandbox{
			Name: name, Workspace: defaultWorkspace, Labels: sandbox.labels, CreatedAt: now.Add(-sandbox.age),
		})
	}
	// The SDK reports a missing creation time as the zero time.
	client.AddSandbox(defaultWorkspace, &openv1.Sandbox{
		Name: "own-no-created-time", Workspace: defaultWorkspace, Labels: own("60"),
	})

	deleted, err := e.SweepOrphans(t.Context(), "tenant", "ops")
	if err != nil {
		t.Fatal(err)
	}
	sandboxes, err := client.Client.Sandboxes().ListAll(t.Context(), defaultWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	remaining := map[string]bool{}
	for _, sandbox := range sandboxes {
		remaining[sandbox.Name] = true
	}
	if deleted != 2 || remaining["own-old"] || remaining["own-no-timeout-old"] {
		t.Fatalf("deleted %d sandboxes, remaining %v; want own-old and own-no-timeout-old deleted", deleted, remaining)
	}
	for _, name := range []string{
		"own-young", "own-long-timeout", "own-no-timeout-young", "own-no-created-time", "other-toolset", "unlabelled",
	} {
		if !remaining[name] {
			t.Errorf("sweep deleted %s", name)
		}
	}
}

func TestDeleteSandboxWaitsForOriginalSandbox(t *testing.T) {
	client := newTestClient(t, nil)
	client.sandboxes.deletionResult = &openv1.DeletionResult{
		Outcome: openv1.DeletionAccepted, SandboxID: "original",
	}
	gets := 0
	client.sandboxes.get = func() (*openv1.Sandbox, error) {
		gets++
		if gets == 1 {
			return &openv1.Sandbox{ID: "original"}, nil
		}
		return &openv1.Sandbox{ID: "replacement"}, nil
	}
	e := &Executor{gateway: client, workspace: defaultWorkspace}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if removed, err := e.deleteSandbox(ctx, "sandbox"); err != nil || !removed {
		t.Fatalf("deleteSandbox = %t, %v; want true, nil", removed, err)
	}
	if gets != 2 {
		t.Fatalf("observed %d sandbox reads, want 2", gets)
	}
}

func TestSweepOrphansDoesNotCountAlreadyAbsentSandbox(t *testing.T) {
	client := newTestClient(t, nil)
	client.AddSandbox(defaultWorkspace, &openv1.Sandbox{
		ID: "original", Name: "old", Workspace: defaultWorkspace,
		Labels: ownerLabels("tenant", "ops"), CreatedAt: time.Now().Add(-2 * time.Hour),
	})
	client.sandboxes.deletionResult = &openv1.DeletionResult{Outcome: openv1.DeletionAlreadyAbsent}
	e := &Executor{gateway: client, workspace: defaultWorkspace}
	deleted, err := e.SweepOrphans(t.Context(), "tenant", "ops")
	if deleted != 0 || err != nil || client.sandboxes.deleted != "old" {
		t.Fatalf("SweepOrphans attempted %q and returned %d, %v; want old, 0, nil",
			client.sandboxes.deleted, deleted, err)
	}
}

func TestSweepOrphansReportsPendingDeletion(t *testing.T) {
	client := newTestClient(t, nil)
	for _, name := range []string{"old-first", "old-second"} {
		client.AddSandbox(defaultWorkspace, &openv1.Sandbox{
			ID: "original", Name: name, Workspace: defaultWorkspace,
			Labels: ownerLabels("tenant", "ops"), CreatedAt: time.Now().Add(-2 * time.Hour),
		})
	}
	client.sandboxes.deletionResult = &openv1.DeletionResult{
		Outcome: openv1.DeletionAccepted, SandboxID: "original",
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client.sandboxes.get = func() (*openv1.Sandbox, error) {
		cancel()
		return &openv1.Sandbox{ID: "original"}, nil
	}
	e := &Executor{gateway: client, workspace: defaultWorkspace}
	deleted, err := e.SweepOrphans(ctx, "tenant", "ops")
	if deleted != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("SweepOrphans deleted %d and returned %v, want 0 and context cancellation", deleted, err)
	}
	if len(client.sandboxes.deleteCalls) != 2 {
		t.Fatalf("deletion requests = %v, want requests for both sandboxes before polling", client.sandboxes.deleteCalls)
	}
}

func TestCleanupToolsetDeletesYoungOwnSandbox(t *testing.T) {
	client := newTestClient(t, nil)
	e := &Executor{gateway: client, workspace: defaultWorkspace}
	for _, toolset := range []string{"ops", "other"} {
		client.AddSandbox(defaultWorkspace, &openv1.Sandbox{
			Name: toolset, Workspace: defaultWorkspace, Labels: ownerLabels("tenant", toolset), CreatedAt: time.Now(),
		})
	}
	deleted, err := e.CleanupToolset(t.Context(), "tenant", "ops")
	if deleted != 1 || err != nil || client.sandboxes.deleted != "ops" {
		t.Fatalf("CleanupToolset attempted %q and returned %d, %v; want ops, 1, nil", client.sandboxes.deleted, deleted, err)
	}
	deleted, err = e.CleanupToolset(t.Context(), "tenant", "ops")
	if deleted != 0 || err != nil {
		t.Fatalf("retry deleted %d and returned %v, want 0 and nil", deleted, err)
	}
}
