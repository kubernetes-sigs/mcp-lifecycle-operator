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

package upgrade_test

import (
	"testing"

	upgrade "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/upgrade"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/framework/disruptive"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

// These assignments check only the external API shape. They do not run an
// upgrade or exercise vendor behavior.
var (
	_ func(*testing.T, *envconf.Config)                 = upgrade.Run
	_ func(disruptive.Tier, disruptive.Installer) error = upgrade.RegisterInstaller
)
