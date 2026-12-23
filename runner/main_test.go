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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

func TestRunWritesNullResult(t *testing.T) {
	var out bytes.Buffer
	runnerEnv{code: "return null;"}.run(t.Context(), &out)
	if got, want := out.String(), "{\"result\":null}\n"; got != want {
		t.Fatalf("wire envelope = %q, want %q", got, want)
	}
}

func TestUnreachableToolServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "http://" + listener.Addr().String() + "/mcp"
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	endpoints, err := codemode.MarshalEndpoints([]codemode.Endpoint{{Server: "offline", URL: endpoint}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		code string
		want ErrorType
	}{
		{"caught", `try { tools.offline.ping(); } catch (e) { return e.name + ':' + e.server; }`, ""},
		{"uncaught", `return tools.offline.ping();`, ErrorTypeToolUnavailable},
		{"unrelated throw after catch", `try { tools.offline.ping(); } catch (e) {} throw 'other';`, ErrorTypeScript},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			runnerEnv{endpoints: endpoints, code: tc.code, timeout: "3"}.run(context.Background(), &buf)
			var got Envelope
			if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
				t.Fatalf("decoding envelope: %v", err)
			}
			if tc.want == "" {
				if got.Error != nil || got.Result != "ToolUnavailable:offline" {
					t.Fatalf("envelope = %+v, want caught ToolUnavailable result", got)
				}
			} else if got.Error == nil || got.Error.Type != tc.want {
				t.Fatalf("error = %+v, want %v", got.Error, tc.want)
			}
		})
	}
}

// writeInputDir lays out a file-input directory, writing only the files whose
// values are non-nil so absent (optional) inputs can be exercised.
func writeInputDir(t *testing.T, files map[string]*string) string {
	t.Helper()
	dir := t.TempDir()
	for name, val := range files {
		if val == nil {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(*val), 0o600); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}
	return dir
}

// TestEnvFromDirMatchesEnvPath asserts the file-input path reconstructs the same
// runnerEnv as the env-var path given identical inputs.
func TestEnvFromDirMatchesEnvPath(t *testing.T) {
	endpoints := []codemode.Endpoint{{Server: "ops", URL: "http://ops:8080/mcp"}}
	endpointsJSON, err := codemode.MarshalEndpoints(endpoints)
	if err != nil {
		t.Fatalf("marshalling endpoints: %v", err)
	}

	dir := writeInputDir(t, map[string]*string{
		fileNameCode:      new("return 42"),
		fileNameEndpoints: new(endpointsJSON),
		fileNameTimeout:   new("30"),
	})

	got, err := envFromDir(dir)
	if err != nil {
		t.Fatalf("envFromDir: %v", err)
	}

	want := runnerEnv{
		endpoints: endpointsJSON,
		code:      "return 42",
		timeout:   "30",
	}
	if got != want {
		t.Errorf("envFromDir = %+v, want %+v", got, want)
	}
}

func TestEnvFromDirTimeoutAbsent(t *testing.T) {
	for _, code := range []string{"return 1", ""} {
		dir := writeInputDir(t, map[string]*string{fileNameCode: &code, fileNameEndpoints: new("")})
		got, err := envFromDir(dir)
		if err != nil {
			t.Fatalf("envFromDir with code %q: %v", code, err)
		}
		if want := (runnerEnv{code: code}); got != want {
			t.Errorf("envFromDir = %+v, want %+v", got, want)
		}
	}
}

func TestEnvFromDirMissingEndpoints(t *testing.T) {
	dir := writeInputDir(t, map[string]*string{fileNameCode: new("return 1")})

	_, err := envFromDir(dir)
	var pathErr *os.PathError
	if !errors.Is(err, os.ErrNotExist) || !errors.As(err, &pathErr) || pathErr.Path != filepath.Join(dir, fileNameEndpoints) {
		t.Fatalf("envFromDir error = %v, want missing %s file", err, fileNameEndpoints)
	}
}

func TestEnvFromEnviron(t *testing.T) {
	lookup := func(vars map[string]string) func(string) (string, bool) {
		return func(name string) (string, bool) {
			value, ok := vars[name]
			return value, ok
		}
	}

	got, err := envFromEnviron(lookup(map[string]string{
		codemode.EnvCode:           "return 1",
		codemode.EnvEndpoints:      "[]",
		codemode.EnvTimeoutSeconds: "5",
	}))
	if want := (runnerEnv{code: "return 1", endpoints: "[]", timeout: "5"}); err != nil || got != want {
		t.Fatalf("envFromEnviron = %+v, %v; want %+v", got, err, want)
	}

	// An empty script is valid, as is an empty code file.
	if got, err := envFromEnviron(lookup(map[string]string{codemode.EnvCode: ""})); err != nil || got != (runnerEnv{}) {
		t.Fatalf("envFromEnviron with empty code = %+v, %v; want an empty script", got, err)
	}

	// An unset code variable is an error, as is a missing code file.
	if _, err := envFromEnviron(lookup(map[string]string{codemode.EnvEndpoints: "[]"})); err == nil ||
		!strings.Contains(err.Error(), codemode.EnvCode) {
		t.Fatalf("envFromEnviron without code: error %v; want one naming %s", err, codemode.EnvCode)
	}

	// Tool discovery runs without code.
	got, err = envFromEnviron(lookup(map[string]string{codemode.EnvDiscoverTools: "1", codemode.EnvDiscoverTool: "get"}))
	if want := (runnerEnv{discoverTools: "1", discoverTool: "get"}); err != nil || got != want {
		t.Fatalf("envFromEnviron for discovery = %+v, %v; want %+v", got, err, want)
	}
}

func TestEnvFromDirMissingCode(t *testing.T) {
	dir := writeInputDir(t, map[string]*string{
		fileNameEndpoints: new("[]"),
	})

	_, err := envFromDir(dir)
	var pathErr *os.PathError
	if !errors.Is(err, os.ErrNotExist) || !errors.As(err, &pathErr) || pathErr.Path != filepath.Join(dir, fileNameCode) {
		t.Fatalf("envFromDir error = %v, want missing %s file", err, fileNameCode)
	}
}

// TestMalformedEndpointsSurfacesBackendError confirms that a malformed
// endpoints.json produces a single typed BackendError envelope rather than a
// panic or a silent success.
func TestMalformedEndpointsSurfacesBackendError(t *testing.T) {
	dir := writeInputDir(t, map[string]*string{
		fileNameCode:      new("return 1"),
		fileNameEndpoints: new("{not valid json"),
	})

	env, err := envFromDir(dir)
	if err != nil {
		t.Fatalf("envFromDir: %v", err)
	}

	var buf bytes.Buffer
	env.run(context.Background(), &buf)

	var got Envelope
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("decoding envelope: %v (raw=%q)", err, buf.String())
	}
	if got.Error == nil {
		t.Fatalf("expected an error envelope, got result %+v", got.Result)
	}
	if got.Error.Type != ErrorTypeBackend {
		t.Errorf("error type = %q, want %q", got.Error.Type, ErrorTypeBackend)
	}
}

// TestEnvFromDirReadError surfaces a genuine read failure (a directory where a
// file is expected) rather than masking it as empty.
func TestEnvFromDirReadError(t *testing.T) {
	dir := t.TempDir()
	// Make "code" a directory so os.ReadFile returns a non-NotExist error.
	if err := os.Mkdir(filepath.Join(dir, fileNameCode), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if _, err := envFromDir(dir); err == nil {
		t.Error("expected a read error when an input file is a directory")
	}
}
