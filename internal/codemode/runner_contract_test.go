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

package codemode

import (
	"slices"
	"testing"
	"time"
)

func TestEndpointWireFormat(t *testing.T) {
	endpoints := []Endpoint{
		{Server: "ops", URL: "http://ops.tenant.svc:8080/mcp"},
		{Server: "audit", URL: "https://audit.tenant.svc/mcp"},
	}
	const want = `[{"server":"ops","url":"http://ops.tenant.svc:8080/mcp"},{"server":"audit","url":"https://audit.tenant.svc/mcp"}]`
	encoded, err := MarshalEndpoints(endpoints)
	if err != nil {
		t.Fatal(err)
	}
	if encoded != want {
		t.Fatalf("wire data = %s, want %s", encoded, want)
	}
	got, err := UnmarshalEndpoints(want)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, endpoints) {
		t.Fatalf("decoded endpoints = %v, want %v", got, endpoints)
	}
}

func TestUnmarshalEndpointsMissingOrMalformed(t *testing.T) {
	if endpoints, err := UnmarshalEndpoints(""); err != nil || len(endpoints) != 0 {
		t.Fatalf("empty input gave endpoints %v and error %v", endpoints, err)
	}
	if endpoints, err := UnmarshalEndpoints(`{"server":"ops"}`); err == nil || endpoints != nil {
		t.Fatalf("malformed input gave endpoints %v and error %v", endpoints, err)
	}
}
func TestRunnerSpecValidateTimeout(t *testing.T) {
	for _, tc := range []struct {
		timeout time.Duration
		wantErr bool
	}{
		{timeout: -time.Second, wantErr: true},
		{wantErr: true},
		{timeout: time.Second - time.Millisecond, wantErr: true},
		{timeout: time.Second},
		{timeout: time.Second + time.Millisecond, wantErr: true},
		{timeout: time.Hour},
		{timeout: time.Hour + time.Second, wantErr: true},
	} {
		t.Run(tc.timeout.String(), func(t *testing.T) {
			if err := (RunnerSpec{Timeout: tc.timeout}).Validate(); (err != nil) != tc.wantErr {
				t.Fatalf("Validate() = %v, want error %t", err, tc.wantErr)
			}
		})
	}
}
