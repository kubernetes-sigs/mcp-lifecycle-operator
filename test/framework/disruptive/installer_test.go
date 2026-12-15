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

package disruptive

import "testing"

type testInstaller struct{ name string }

func (*testInstaller) Base() Operation    { return nil }
func (*testInstaller) Disrupt() Operation { return nil }

func TestRegistryRejectsUnknownAndDuplicateTiers(t *testing.T) {
	r := &Registry{}
	fallback := &testInstaller{name: "fallback"}
	if err := r.Register(Fallback, fallback); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(Tier("unknown"), fallback); err == nil {
		t.Fatal("unknown tier was accepted")
	}
	if err := r.Register(Fallback, &testInstaller{name: "replacement"}); err == nil {
		t.Fatal("duplicate tier was accepted")
	}
	if got, err := r.Resolve(); err != nil || got != fallback {
		t.Fatalf("Resolve() = %v, %v; want original fallback", got, err)
	}
}

func TestRegistryResolvesTierOrderAndEmptyRegistry(t *testing.T) {
	r := &Registry{}
	for _, tier := range []Tier{Fallback, Platform, Explicit} {
		installer := &testInstaller{name: string(tier)}
		if err := r.Register(tier, installer); err != nil {
			t.Fatal(err)
		}
		if got, err := r.Resolve(); err != nil || got != installer {
			t.Fatalf("Resolve() = %v, %v; want %s", got, err, tier)
		}
	}
	if _, err := (&Registry{}).Resolve(); err == nil {
		t.Fatal("empty registry resolved")
	}
}
