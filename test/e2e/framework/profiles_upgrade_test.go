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

package framework

import (
	"context"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/pkg/env"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"
)

func TestUpgradeProfilesSelectOnlyTheirMode(t *testing.T) {
	modes := []string{"upgrade", "pre-upgrade", "post-upgrade"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			profile, ok := LookupProfile(mode)
			want := map[string][]string{UpgradeModeLabel: {mode}}
			if !ok || !reflect.DeepEqual(profile.Labels, want) {
				t.Fatalf("profile %q: got %+v, want labels %v", mode, profile, want)
			}
			client := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()
			cfg := envconf.New().WithClient(klient.NewFromCRClient(client)).WithLabels(profile.Labels)
			var entered []string
			operations := make([]features.Feature, 0, len(modes))
			for _, name := range modes {
				operations = append(operations, features.New(name).
					WithLabel(UpgradeModeLabel, name).
					Assess("selected operation", func(ctx context.Context, _ *testing.T, _ *envconf.Config) context.Context {
						entered = append(entered, name)
						return ctx
					}).Feature())
			}
			env.NewWithConfig(cfg).Test(t, operations...)
			if !reflect.DeepEqual(entered, []string{mode}) {
				t.Fatalf("entered %v, want only %q", entered, mode)
			}
		})
	}
}
