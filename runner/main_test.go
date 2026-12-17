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
	"net"
	"os"
	"path/filepath"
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

// TestEnvFromDirOptionalFilesAbsent confirms a missing optional timeout reads
// as "" (mirroring an unset env var), while the required code and endpoints are
// still read.
func TestEnvFromDirOptionalFilesAbsent(t *testing.T) {
	dir := writeInputDir(t, map[string]*string{
		fileNameCode:      new("return 1"),
		fileNameEndpoints: new("[]"),
		// timeout intentionally omitted
	})

	got, err := envFromDir(dir)
	if err != nil {
		t.Fatalf("envFromDir: %v", err)
	}

	if got.timeout != "" {
		t.Errorf("timeout = %q, want empty", got.timeout)
	}
	if got.code != "return 1" {
		t.Errorf("code = %q, want %q", got.code, "return 1")
	}
	if got.endpoints != "[]" {
		t.Errorf("endpoints = %q, want %q", got.endpoints, "[]")
	}
}

// TestEnvFromDirMissingCode treats an absent required code file as empty rather
// than erroring; the empty script runs and returns a nil result (parity with the
// env path where an unset CODEMODE_CODE is "").
func TestEnvFromDirMissingCode(t *testing.T) {
	dir := writeInputDir(t, map[string]*string{
		fileNameEndpoints: new("[]"),
	})

	got, err := envFromDir(dir)
	if err != nil {
		t.Fatalf("envFromDir: %v", err)
	}
	if got.code != "" {
		t.Errorf("code = %q, want empty", got.code)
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
