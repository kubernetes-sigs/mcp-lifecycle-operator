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
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

// defaultTimeout bounds a single execution when the sandbox does not supply one.
const defaultTimeout = 60 * time.Second

// envInputDir selects file-input mode (also settable via --input-dir).
const envInputDir = "CODEMODE_INPUT_DIR"

// Input file names used in file-input mode. Their contents mirror the env-var
// wire contract in runner_contract.go.
const (
	fileNameCode      = "code"
	fileNameEndpoints = "endpoints.json"
	fileNameTimeout   = "timeout"
)

func main() {
	var inputDir string
	flag.StringVar(&inputDir, "input-dir", os.Getenv(envInputDir),
		"directory to read execution inputs from (file-input mode); env-var mode when empty")
	flag.Parse()
	discoverTools := os.Getenv(codemode.EnvDiscoverTools)
	discoverTool := os.Getenv(codemode.EnvDiscoverTool)

	if inputDir != "" {
		// File-input mode: the caller wrote the inputs as files into the
		// sandbox instead of passing them through the exec environment.
		env, err := envFromDir(inputDir)
		if err != nil {
			writeEnvelope(os.Stdout, errorEnvelope(backendError("reading input dir %q: %v", inputDir, err)))
			return
		}
		env.discoverTools = discoverTools
		env.discoverTool = discoverTool
		env.run(context.Background(), os.Stdout)
		return
	}

	// Env-var mode: local/standalone runs and the existing test path.
	env, err := envFromEnviron(os.LookupEnv)
	if err != nil {
		writeEnvelope(os.Stdout, errorEnvelope(backendError("reading the environment: %v", err)))
		return
	}
	env.run(context.Background(), os.Stdout)
}

// envFromEnviron reads the inputs of env-var mode. As in file-input mode, a
// script run requires the code; an unset code variable is an error, while an
// empty one is an empty script. Tool discovery runs without code. Unset
// endpoints and timeout variables read as empty.
func envFromEnviron(lookup func(string) (string, bool)) (runnerEnv, error) {
	get := func(name string) string {
		value, _ := lookup(name)
		return value
	}
	env := runnerEnv{
		endpoints:     get(codemode.EnvEndpoints),
		timeout:       get(codemode.EnvTimeoutSeconds),
		discoverTools: get(codemode.EnvDiscoverTools),
		discoverTool:  get(codemode.EnvDiscoverTool),
	}
	code, ok := lookup(codemode.EnvCode)
	if !ok && env.discoverTools == "" {
		return runnerEnv{}, fmt.Errorf("%s is not set", codemode.EnvCode)
	}
	env.code = code
	return env, nil
}

// envFromDir reads the required code and endpoints files and the optional
// timeout file. The executor always writes the endpoints file, so a missing one
// means the inputs are incomplete. An absent timeout file reads as empty,
// matching an unset environment variable.
func envFromDir(dir string) (runnerEnv, error) {
	code, err := os.ReadFile(filepath.Join(dir, fileNameCode))
	if err != nil {
		return runnerEnv{}, err
	}
	endpoints, err := os.ReadFile(filepath.Join(dir, fileNameEndpoints))
	if err != nil {
		return runnerEnv{}, err
	}
	timeout, err := readOptionalInputFile(dir, fileNameTimeout)
	if err != nil {
		return runnerEnv{}, err
	}
	return runnerEnv{endpoints: string(endpoints), code: string(code), timeout: timeout}, nil
}

// readOptionalInputFile reads dir/name, treating a missing file as empty.
func readOptionalInputFile(dir, name string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return string(data), nil
}

// runnerEnv is the sandbox-injected input, kept as a struct so run is testable
// without touching the process environment.
type runnerEnv struct {
	discoverTools string
	discoverTool  string
	endpoints     string
	code          string
	timeout       string
}

// run parses the injected input, executes the script, and writes exactly one
// result-or-error JSON envelope to out.
func (e runnerEnv) run(ctx context.Context, out io.Writer) {
	var env Envelope
	result, err := execute(ctx, e)
	if err != nil {
		env = errorEnvelope(err)
	} else {
		env = resultEnvelope(result)
	}

	writeEnvelope(out, env)
}

// writeEnvelope writes exactly one JSON envelope to out, falling back to an error
// envelope if the result itself fails to marshal (a backend/harness failure).
func writeEnvelope(out io.Writer, env Envelope) {
	if data, mErr := json.Marshal(env); mErr == nil {
		_, _ = out.Write(append(data, '\n'))
	} else {
		fallback, _ := json.Marshal(errorEnvelope(backendError("encoding result: %v", mErr)))
		_, _ = out.Write(append(fallback, '\n'))
	}
}

// execute wires the tool caller and engine together and runs the code.
func execute(ctx context.Context, e runnerEnv) (any, error) {
	endpoints, err := codemode.UnmarshalEndpoints(e.endpoints)
	if err != nil {
		return nil, backendError("parsing endpoints: %v", err)
	}

	caller := newMCPToolCaller(endpoints)
	defer caller.closeAll()

	runCtx, cancel := context.WithTimeout(ctx, parseTimeout(e.timeout))
	defer cancel()

	if e.discoverTools != "" {
		if e.discoverTools != "1" || e.code != "" || len(endpoints) != 1 || endpoints[0].Credential == nil {
			return nil, backendError("invalid backend discovery input")
		}
		return caller.listTools(runCtx, endpoints[0].Server, e.discoverTool)
	}

	servers := make([]string, 0, len(endpoints))
	for _, ep := range endpoints {
		servers = append(servers, ep.Server)
	}
	engine, err := newEngine(caller, servers)
	if err != nil {
		return nil, backendError("initializing engine: %v", err)
	}

	return engine.Run(runCtx, e.code)
}

// parseTimeout reads the injected timeout (seconds); a missing or invalid value
// falls back to defaultTimeout.
func parseTimeout(s string) time.Duration {
	if s == "" {
		return defaultTimeout
	}
	secs, err := strconv.Atoi(s)
	if err != nil || secs <= 0 {
		return defaultTimeout
	}
	return time.Duration(secs) * time.Second
}
