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

package controller

import (
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func Test_ValidationError_Error(t *testing.T) {
	tt := []struct {
		name    string
		err     *ValidationError
		wantMsg string
	}{
		{
			name:    "returns message field",
			err:     &ValidationError{Reason: "Invalid", Message: "port must be positive"},
			wantMsg: "port must be positive",
		},
		{
			name:    "empty message",
			err:     &ValidationError{Reason: "Invalid", Message: ""},
			wantMsg: "",
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.err.Error()
			if got != tc.wantMsg {
				t.Errorf("Error() = %q, want %q", got, tc.wantMsg)
			}
		})
	}
}

// Test_validateNetworkPolicyPeer_FieldPathFormatting confirms that list-field
// peer validation (validateNetworkPolicyPeer) keeps the indexed "field[N]"
// format, while singular-field validation (validateNetworkPolicyPeerAtPath,
// used for MCPServer.Spec.Network.DNSEgressPeer) reports the bare field path
// without an index, since there is no array to index into.
func Test_validateNetworkPolicyPeer_FieldPathFormatting(t *testing.T) {
	emptyPeer := networkingv1.NetworkPolicyPeer{}

	t.Run("list field keeps indexed format", func(t *testing.T) {
		err := validateNetworkPolicyPeer(emptyPeer, "network.egressTo", 0)
		if err == nil {
			t.Fatal("expected a ValidationError, got nil")
		}
		if !strings.HasPrefix(err.Message, "network.egressTo[0]:") {
			t.Errorf("Message = %q, want prefix %q", err.Message, "network.egressTo[0]:")
		}
	})

	t.Run("singular field omits index", func(t *testing.T) {
		err := validateNetworkPolicyPeerAtPath(emptyPeer, "network.dnsEgressPeer")
		if err == nil {
			t.Fatal("expected a ValidationError, got nil")
		}
		if !strings.HasPrefix(err.Message, "network.dnsEgressPeer:") {
			t.Errorf("Message = %q, want prefix %q", err.Message, "network.dnsEgressPeer:")
		}
		if strings.Contains(err.Message, "dnsEgressPeer[") {
			t.Errorf("Message = %q, must not contain an index suffix", err.Message)
		}
	})

	t.Run("singular field keeps nested except index", func(t *testing.T) {
		peer := networkingv1.NetworkPolicyPeer{
			IPBlock: &networkingv1.IPBlock{
				CIDR:   "10.0.0.0/8",
				Except: []string{"not-a-cidr"},
			},
		}
		err := validateNetworkPolicyPeerAtPath(peer, "network.dnsEgressPeer")
		if err == nil {
			t.Fatal("expected a ValidationError, got nil")
		}
		if !strings.HasPrefix(err.Message, "network.dnsEgressPeer: invalid ipBlock.except[0]") {
			t.Errorf("Message = %q, want prefix %q", err.Message, "network.dnsEgressPeer: invalid ipBlock.except[0]")
		}
	})
}

func Test_validateNetworkPolicyPort(t *testing.T) {
	tcp := corev1.ProtocolTCP
	badProto := corev1.Protocol("ICMP")
	port80 := intstr.FromInt(80)
	port0 := intstr.FromInt(0)
	portTooHigh := intstr.FromInt(70000)
	named := intstr.FromString("http")
	badName := intstr.FromString("HTTP")
	endOK := int32(90)
	endLow := int32(70)
	endOOR := int32(70000)

	tests := []struct {
		name    string
		port    networkingv1.NetworkPolicyPort
		wantErr string
	}{
		{
			name: "valid tcp range",
			port: networkingv1.NetworkPolicyPort{
				Protocol: &tcp,
				Port:     &port80,
				EndPort:  &endOK,
			},
		},
		{
			name: "unsupported protocol",
			port: networkingv1.NetworkPolicyPort{
				Protocol: &badProto,
				Port:     &port80,
			},
			wantErr: `unsupported protocol "ICMP"`,
		},
		{
			name: "port zero",
			port: networkingv1.NetworkPolicyPort{
				Port: &port0,
			},
			wantErr: "port 0 out of range 1-65535",
		},
		{
			name: "port above max",
			port: networkingv1.NetworkPolicyPort{
				Port: &portTooHigh,
			},
			wantErr: "port 70000 out of range 1-65535",
		},
		{
			name: "invalid named port",
			port: networkingv1.NetworkPolicyPort{
				Port: &badName,
			},
			wantErr: `invalid port name "HTTP"`,
		},
		{
			name: "endPort without port",
			port: networkingv1.NetworkPolicyPort{
				EndPort: &endOK,
			},
			wantErr: "endPort requires port to be set",
		},
		{
			name: "endPort with named port",
			port: networkingv1.NetworkPolicyPort{
				Port:    &named,
				EndPort: &endOK,
			},
			wantErr: `endPort requires a numeric port, not "http"`,
		},
		{
			name: "endPort less than port",
			port: networkingv1.NetworkPolicyPort{
				Port:    &port80,
				EndPort: &endLow,
			},
			wantErr: "endPort 70 must be >= port 80",
		},
		{
			name: "endPort out of range",
			port: networkingv1.NetworkPolicyPort{
				Port:    &port80,
				EndPort: &endOOR,
			},
			wantErr: "endPort 70000 out of range 1-65535",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateNetworkPolicyPort(tc.port, "network.egressPorts", 0)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Message, tc.wantErr) {
				t.Fatalf("Message = %q, want substring %q", err.Message, tc.wantErr)
			}
			if err.Reason != ReasonInvalid {
				t.Fatalf("Reason = %q, want %q", err.Reason, ReasonInvalid)
			}
		})
	}
}

func Test_classifyAPIError(t *testing.T) {
	notFound := apierrors.NewNotFound(schema.GroupResource{Group: "", Resource: "secrets"}, "ca")
	badRequest := apierrors.NewBadRequest("bad ref")
	forbidden := apierrors.NewForbidden(schema.GroupResource{Group: "", Resource: "secrets"}, "ca", errors.New("denied"))

	t.Run("not found is permanent validation error", func(t *testing.T) {
		err := classifyAPIError("Secret ca", "default", notFound)
		ve, ok := err.(*ValidationError)
		if !ok {
			t.Fatalf("got %T, want *ValidationError", err)
		}
		if ve.Reason != ReasonInvalid {
			t.Fatalf("Reason = %q, want %q", ve.Reason, ReasonInvalid)
		}
		if !strings.Contains(ve.Message, "Secret ca not found in namespace 'default'") {
			t.Fatalf("Message = %q", ve.Message)
		}
	})

	t.Run("bad request is permanent validation error", func(t *testing.T) {
		err := classifyAPIError("Secret ca", "default", badRequest)
		ve, ok := err.(*ValidationError)
		if !ok {
			t.Fatalf("got %T, want *ValidationError", err)
		}
		if !strings.Contains(ve.Message, "Invalid Secret ca reference") {
			t.Fatalf("Message = %q", ve.Message)
		}
	})

	t.Run("forbidden is transient", func(t *testing.T) {
		err := classifyAPIError("Secret ca", "default", forbidden)
		if _, ok := err.(*ValidationError); ok {
			t.Fatalf("got ValidationError, want transient wrap: %v", err)
		}
		if !strings.Contains(err.Error(), "transient error validating Secret ca") {
			t.Fatalf("Error() = %q", err.Error())
		}
		if !apierrors.IsForbidden(err) && !errors.Is(err, forbidden) {
			// Ensure the original API error remains unwrap-able.
			var status apierrors.APIStatus
			if !errors.As(err, &status) {
				t.Fatalf("expected wrapped API error, got %v", err)
			}
			if status.Status().Reason != metav1.StatusReasonForbidden {
				t.Fatalf("Status.Reason = %q, want Forbidden", status.Status().Reason)
			}
		}
	})
}
