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
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestWaitForAPIWrite(t *testing.T) {
	resource := schema.GroupResource{Group: "mcp.x-k8s.io", Resource: "mcpservers"}
	for _, tc := range []struct {
		name      string
		firstErr  error
		wantCalls int
	}{
		{"webhook startup", apierrors.NewInternalError(errors.New("webhook not listening")), 2},
		{"update conflict", apierrors.NewConflict(resource, "probe", errors.New("changed")), 2},
		{"forbidden", apierrors.NewForbidden(resource, "probe", errors.New("denied")), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := waitForAPIWrite(t.Context(), func(context.Context) error {
				calls++
				if calls == 1 {
					return tc.firstErr
				}
				return nil
			})
			if calls != tc.wantCalls || (err != nil) != (tc.wantCalls == 1) {
				t.Fatalf("API write calls=%d, error=%v; want calls=%d", calls, err, tc.wantCalls)
			}
		})
	}
}
