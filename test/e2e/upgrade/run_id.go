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
	"fmt"
	"os"
)

const defaultRunID = "-0xDEEDBEEF"

// RunIDResolver returns the identifier shared by split upgrade hooks.
type RunIDResolver func() (string, error)

var runIDResolver RunIDResolver = defaultRunIDResolver

// RegisterRunIDResolver sets the run ID resolver used by future hook runs.
// An empty result selects the built-in default run ID.
func RegisterRunIDResolver(resolver RunIDResolver) error {
	if resolver == nil {
		return fmt.Errorf("run ID resolver must not be nil")
	}
	runIDResolver = resolver
	return nil
}

func resolveRunID() (string, error) {
	id, err := runIDResolver()
	if err != nil {
		return "", fmt.Errorf("resolve upgrade test run ID: %w", err)
	}
	if id == "" {
		return defaultRunID, nil
	}
	return id, nil
}

func defaultRunIDResolver() (string, error) {
	if id := os.Getenv("UPGRADE_TEST_RUN_ID"); id != "" {
		return id, nil
	}
	return defaultRunID, nil
}
