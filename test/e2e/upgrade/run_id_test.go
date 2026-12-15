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
	"errors"
	"testing"
)

func TestResolveRunID(t *testing.T) {
	previous := runIDResolver
	t.Cleanup(func() { runIDResolver = previous })

	t.Setenv("UPGRADE_TEST_RUN_ID", "")
	if got, err := resolveRunID(); err != nil || got != "-0xDEEDBEEF" {
		t.Fatalf("default run ID = %q, %v", got, err)
	}
	t.Setenv("UPGRADE_TEST_RUN_ID", "env-run")
	if got, err := resolveRunID(); err != nil || got != "env-run" {
		t.Fatalf("environment run ID = %q, %v", got, err)
	}
	if err := RegisterRunIDResolver(func() (string, error) { return "custom-run", nil }); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveRunID(); err != nil || got != "custom-run" {
		t.Fatalf("custom run ID = %q, %v", got, err)
	}
	if err := RegisterRunIDResolver(func() (string, error) { return "", nil }); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveRunID(); err != nil || got != "-0xDEEDBEEF" {
		t.Fatalf("empty custom run ID = %q, %v", got, err)
	}
	wantErr := errors.New("resolver failure")
	if err := RegisterRunIDResolver(func() (string, error) { return "", wantErr }); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveRunID(); !errors.Is(err, wantErr) {
		t.Fatalf("resolver error = %v, want %v", err, wantErr)
	}
	if err := RegisterRunIDResolver(nil); err == nil {
		t.Fatal("nil resolver was accepted")
	}
}
