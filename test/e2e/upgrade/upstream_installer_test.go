//go:build e2e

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

package upgrade

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/framework/disruptive"
	"k8s.io/client-go/rest"
)

var _ disruptive.Installer = (*upstreamInstaller)(nil)

func TestUpstreamInstallerBuildsFeatureOperations(t *testing.T) {
	installer := newUpstreamInstaller("dedicated-cluster")
	for _, operation := range []disruptive.Operation{installer.Base(), installer.Disrupt()} {
		feature := operation("scenario-namespace")
		if feature == nil || len(feature.Steps()) == 0 {
			t.Fatal("upstream installer returned an empty feature operation")
		}
	}
}

type responseTransport func(*http.Request) (*http.Response, error)

func (f responseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type stalledResponseBody struct{ ctx context.Context }

func (b stalledResponseBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (stalledResponseBody) Close() error { return nil }

func TestCommandOutputSeparatesDiagnostics(t *testing.T) {
	t.Setenv("MCPLO_COMMAND_OUTPUT_HELPER", "success")
	out, err := runInput(t.Context(), []byte("manifest"), os.Args[0], "-test.run=^TestCommandOutputHelper$")
	if err != nil || string(out) != "manifest" {
		t.Fatalf("stdout was corrupted by diagnostics: %q, error %v", out, err)
	}
	t.Setenv("MCPLO_COMMAND_OUTPUT_HELPER", "fail")
	_, err = run(t.Context(), os.Args[0], "-test.run=^TestCommandOutputHelper$")
	if err == nil || !strings.Contains(err.Error(), "diagnostic on stderr") {
		t.Fatalf("failed command lost its diagnostic: %v", err)
	}
}

func TestCommandOutputHelper(t *testing.T) {
	mode := os.Getenv("MCPLO_COMMAND_OUTPUT_HELPER")
	if mode == "" {
		return
	}
	if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
		t.Fatal(err)
	}
	_, _ = os.Stderr.WriteString("diagnostic on stderr")
	if mode == "fail" {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestResolveContainerTool(t *testing.T) {
	for _, tc := range []struct {
		name, configured string
		available        []string
		want             string
		wantErr          bool
	}{
		{name: "docker preferred", available: []string{"docker", "podman"}, want: "docker"},
		{name: "podman fallback", available: []string{"podman"}, want: "podman"},
		{name: "nerdctl fallback", available: []string{"nerdctl"}, want: "nerdctl"},
		{name: "none available", wantErr: true},
		{name: "configured executable path", configured: "/custom/bin/container-tool", want: "/custom/bin/container-tool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, tool := range tc.available {
				if err := os.WriteFile(filepath.Join(dir, tool), nil, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", dir)
			t.Setenv("CONTAINER_TOOL", tc.configured)
			got, err := resolveContainerTool()
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "install Docker, Podman, or nerdctl") || !strings.Contains(err.Error(), "set CONTAINER_TOOL") {
					t.Fatalf("resolveContainerTool() error = %v, want install/set guidance", err)
				}
				return
			}
			if err != nil || filepath.Base(got) != filepath.Base(tc.want) {
				t.Fatalf("resolveContainerTool() = %q, %v; want %q", got, err, tc.want)
			}
			if tc.configured != "" && got != tc.configured {
				t.Fatalf("configured tool changed from %q to %q", tc.configured, got)
			}
		})
	}
}

func TestBuildAndLoadOperatorImageDoesNotFallbackFromConfiguredTool(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "docker-called")
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nprintf called > "+marker+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CONTAINER_TOOL", "missing-container-tool")
	if err := buildAndLoadOperatorImage(t.Context(), "test-cluster", "example.com/operator:upgrade", "/repo"); err == nil {
		t.Fatal("buildAndLoadOperatorImage succeeded with missing configured tool")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("fell back to Docker despite configured tool failure: %v", err)
	}
}

func TestBuildAndLoadOperatorImageUsesContainerToolArchive(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tool        string
		defaultTool bool
		failStage   string
	}{
		{name: "default docker", defaultTool: true},
		{name: "configured podman", tool: "podman"},
		{name: "build failure", defaultTool: true, failStage: "build"},
		{name: "save failure", tool: "podman", failStage: "save"},
		{name: "kind load failure", defaultTool: true, failStage: "load"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tool := tc.tool
			if tc.defaultTool {
				tool = "docker"
				t.Setenv("CONTAINER_TOOL", "")
			} else {
				t.Setenv("CONTAINER_TOOL", tool)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("FAIL_STAGE", tc.failStage)
			t.Setenv("BUILD_ARGS", filepath.Join(dir, "build-args"))
			t.Setenv("SAVE_ARGS", filepath.Join(dir, "save-args"))
			t.Setenv("KIND_ARGS", filepath.Join(dir, "kind-args"))
			t.Setenv("ARCHIVE_PATH", filepath.Join(dir, "archive-path"))

			containerScript := `#!/bin/sh
case "$1" in
build)
  printf '%s\n' "$@" > "$BUILD_ARGS"
  [ "$FAIL_STAGE" != build ] || exit 7
  ;;
save)
  printf '%s\n' "$@" > "$SAVE_ARGS"
  printf '%s\n' "$3" > "$ARCHIVE_PATH"
  [ "$FAIL_STAGE" != save ] || exit 7
  printf 'archive-content' > "$3"
  ;;
*) exit 8 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, tool), []byte(containerScript), 0o700); err != nil {
				t.Fatal(err)
			}
			// A configured Podman run must not accidentally invoke Docker.
			if !tc.defaultTool {
				if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\nexit 9\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			kindScript := `#!/bin/sh
printf '%s\n' "$@" > "$KIND_ARGS"
[ "$1" = load ] && [ "$2" = image-archive ] || exit 8
[ -f "$3" ] || exit 9
[ "$(cat "$3")" = archive-content ] || exit 10
[ "$FAIL_STAGE" != load ] || exit 7
printf '%s\n' "$3" > "$ARCHIVE_PATH"
`
			if err := os.WriteFile(filepath.Join(dir, "kind"), []byte(kindScript), 0o700); err != nil {
				t.Fatal(err)
			}

			err := buildAndLoadOperatorImage(t.Context(), "test-cluster", "example.com/operator:upgrade", "/repo root")
			if tc.failStage == "" {
				if err != nil {
					t.Fatal(err)
				}
				assertFileContents(t, os.Getenv("BUILD_ARGS"), "build\n--target\nproduction\n-t\nexample.com/operator:upgrade\n/repo root\n")
				archivePath, err := os.ReadFile(os.Getenv("ARCHIVE_PATH"))
				if err != nil {
					t.Fatal(err)
				}
				archive := strings.TrimSpace(string(archivePath))
				assertFileContents(t, os.Getenv("SAVE_ARGS"), "save\n--output\n"+archive+"\nexample.com/operator:upgrade\n")
				assertFileContents(t, os.Getenv("KIND_ARGS"), "load\nimage-archive\n"+archive+"\n--name\ntest-cluster\n")
			} else {
				if err == nil || !strings.Contains(err.Error(), tc.failStage) {
					t.Fatalf("error = %v, want %q failure", err, tc.failStage)
				}
			}
			if archivePath, readErr := os.ReadFile(os.Getenv("ARCHIVE_PATH")); readErr == nil {
				if _, statErr := os.Stat(strings.TrimSpace(string(archivePath))); !os.IsNotExist(statErr) {
					t.Errorf("image archive was not removed: %v", statErr)
				}
			} else if tc.failStage == "load" {
				t.Fatalf("Kind did not record archive path: %v", readErr)
			}
		})
	}
}

func assertFileContents(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s contents = %q, want %q", path, got, want)
	}
}

func TestValidateImageTransition(t *testing.T) {
	for _, tc := range []struct {
		base, upgraded string
		wantErr        bool
	}{
		{"registry/operator:v1", "registry/operator:upgrade-unique", false},
		{"", "registry/operator:v2", true},
		{"registry/operator:latest", "registry/operator:latest", true},
	} {
		err := ValidateImageTransition(tc.base, tc.upgraded)
		if (err != nil) != tc.wantErr {
			t.Errorf("ValidateImageTransition(%q, %q) error = %v", tc.base, tc.upgraded, err)
		}
	}
}

func TestValidateObservedUpgradeImage(t *testing.T) {
	for _, tc := range []struct {
		base, expected, observed string
		wantErr                  bool
	}{
		{"operator:v1", "operator:upgrade", "operator:upgrade", false},
		{"operator:v1", "operator:upgrade", "operator:other", true},
		{"operator:latest", "operator:latest", "operator:latest", true},
	} {
		err := ValidateObservedUpgradeImage(tc.base, tc.expected, tc.observed)
		if (err != nil) != tc.wantErr {
			t.Errorf("ValidateObservedUpgradeImage(%q, %q, %q) error = %v", tc.base, tc.expected, tc.observed, err)
		}
	}
}

func TestValidateImageContentTransition(t *testing.T) {
	for _, tc := range []struct {
		base, upgraded string
		wantErr        bool
	}{
		{"sha256:old", "sha256:new", false},
		{"sha256:same", "sha256:same", true},
		{"", "sha256:new", true},
	} {
		err := ValidateImageContentTransition(tc.base, tc.upgraded)
		if (err != nil) != tc.wantErr {
			t.Errorf("ValidateImageContentTransition(%q, %q) error = %v", tc.base, tc.upgraded, err)
		}
	}
}

func TestValidateKindRESTConfig(t *testing.T) {
	kind := &rest.Config{Host: "https://127.0.0.1:6443", CAData: []byte("kind-ca")}
	if err := validateKindRESTConfig(&rest.Config{Host: kind.Host, CAData: []byte("kind-ca")}, kind); err != nil {
		t.Fatal(err)
	}
	for _, selected := range []*rest.Config{
		{Host: "https://other:6443", CAData: []byte("kind-ca")},
		{Host: kind.Host, CAData: []byte("other-ca")},
	} {
		if err := validateKindRESTConfig(selected, kind); err == nil {
			t.Errorf("mismatched Kubernetes endpoint accepted: %+v", selected)
		}
	}
}

func TestLatestStableManifestTimeout(t *testing.T) {
	client := &http.Client{Transport: responseTransport(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		remaining := time.Until(deadline)
		if !ok || remaining <= 0 || remaining > latestStableManifestTimeout {
			t.Errorf("request deadline = %v, remaining %v", ok, remaining)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"tag_name":"v1.2.3"}`)), Header: make(http.Header)}, nil
	})}
	if _, err := latestStableManifest(context.Background(), client); err != nil {
		t.Fatal(err)
	}
}

func TestLatestStableManifestParentDeadline(t *testing.T) {
	parentDeadline := time.Now().Add(10 * time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), parentDeadline)
	defer cancel()
	client := &http.Client{Transport: responseTransport(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		if !ok || !deadline.Equal(parentDeadline) {
			t.Errorf("request deadline = %v, want parent deadline %v", deadline, parentDeadline)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"tag_name":"v1.2.3"}`)), Header: make(http.Header)}, nil
	})}
	if _, err := latestStableManifest(ctx, client); err != nil {
		t.Fatal(err)
	}
}

func TestLatestStableManifestCancelsStalledResponse(t *testing.T) {
	t.Run("headers", func(t *testing.T) {
		client := &http.Client{Timeout: 50 * time.Millisecond, Transport: responseTransport(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		if _, err := latestStableManifest(context.Background(), client); err == nil {
			t.Fatal("latestStableManifest succeeded with stalled response headers")
		}
	})

	t.Run("body", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		client := &http.Client{Transport: responseTransport(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: stalledResponseBody{ctx: r.Context()}, Header: make(http.Header)}, nil
		})}
		if _, err := latestStableManifest(ctx, client); err == nil {
			t.Fatal("latestStableManifest succeeded with stalled response body")
		}
	})
}

func TestLatestStableManifest(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		wantErr    bool
	}{
		{"stable", `{"tag_name":"v1.2.3","prerelease":false,"draft":false}`, http.StatusOK, false},
		{"prerelease", `{"tag_name":"v1.2.3-rc.1","prerelease":true}`, http.StatusOK, true},
		{"empty", `{}`, http.StatusOK, true},
		{"http failure", `no`, http.StatusNotFound, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: responseTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Status: http.StatusText(tc.status), Body: io.NopCloser(strings.NewReader(tc.body)), Header: make(http.Header)}, nil
			})}
			got, err := latestStableManifest(context.Background(), client)
			if (err != nil) != tc.wantErr {
				t.Fatalf("latestStableManifest error = %v", err)
			}
			if !tc.wantErr && got != "https://github.com/kubernetes-sigs/mcp-lifecycle-operator/releases/download/v1.2.3/install.yaml" {
				t.Fatalf("unexpected manifest URL: %s", got)
			}
		})
	}
}
