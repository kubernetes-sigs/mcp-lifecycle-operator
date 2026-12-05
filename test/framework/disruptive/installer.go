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

import "fmt"

// Installer supplies the initial state and the disruptive operation.
type Installer interface {
	Base() Operation
	Disrupt() Operation
}

type Tier string

const (
	Explicit Tier = "Explicit"
	Platform Tier = "Platform"
	Fallback Tier = "Fallback"
)

var tierOrder = [...]Tier{Explicit, Platform, Fallback}

// Registry resolves one installer per named tier, in Explicit/Platform/Fallback order.
type Registry struct{ installers map[Tier]Installer }

func (r *Registry) Register(tier Tier, installer Installer) error {
	switch tier {
	case Explicit, Platform, Fallback:
	default:
		return fmt.Errorf("unknown disruptive installer tier %q", tier)
	}
	if installer == nil {
		return fmt.Errorf("disruptive installer for tier %q is nil", tier)
	}
	if r.installers == nil {
		r.installers = make(map[Tier]Installer)
	}
	if _, exists := r.installers[tier]; exists {
		return fmt.Errorf("disruptive installer tier %q is already registered", tier)
	}
	r.installers[tier] = installer
	return nil
}

func (r *Registry) Resolve() (Installer, error) {
	for _, tier := range tierOrder {
		if installer := r.installers[tier]; installer != nil {
			return installer, nil
		}
	}
	return nil, fmt.Errorf("no disruptive installer registered")
}
