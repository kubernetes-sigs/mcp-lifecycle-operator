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

package providers

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
)

func acceptedCondition() metav1.Condition {
	return metav1.Condition{
		Type:               string(gatewayv1.RouteConditionAccepted),
		Status:             metav1.ConditionTrue,
		Reason:             "Accepted",
		LastTransitionTime: metav1.Now(),
	}
}

func TestSchemeFromAcceptedRoute(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatal(err)
	}

	ns := gatewayv1.Namespace("default")

	tests := []struct {
		name        string
		gateway     *gatewayv1.Gateway
		route       *gatewayv1.HTTPRoute
		gwName      string
		gwNamespace string
		want        string
		wantErr     bool
	}{
		{
			name: "https listener",
			gateway: &gatewayv1.Gateway{
				Name: "gw", Namespace: "default",
				Spec: gatewayv1.GatewaySpec{
					Listeners: []gatewayv1.Listener{
						{Name: "https", Protocol: gatewayv1.HTTPSProtocolType, Port: 443},
					},
				},
			},
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default",
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{{
						ParentRef:  gatewayv1.ParentReference{Name: "gw", Namespace: &ns},
						Conditions: []metav1.Condition{acceptedCondition()},
					}},
				}},
			},
			gwName: "gw", gwNamespace: "default",
			want: "https",
		},
		{
			name: "http listener",
			gateway: &gatewayv1.Gateway{
				Name: "gw", Namespace: "default",
				Spec: gatewayv1.GatewaySpec{
					Listeners: []gatewayv1.Listener{
						{Name: "http", Protocol: gatewayv1.HTTPProtocolType, Port: 80},
					},
				},
			},
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default",
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{{
						ParentRef:  gatewayv1.ParentReference{Name: "gw", Namespace: &ns},
						Conditions: []metav1.Condition{acceptedCondition()},
					}},
				}},
			},
			gwName: "gw", gwNamespace: "default",
			want: "http",
		},
		{
			name: "matches sectionName listener",
			gateway: &gatewayv1.Gateway{
				Name: "gw", Namespace: "default",
				Spec: gatewayv1.GatewaySpec{
					Listeners: []gatewayv1.Listener{
						{Name: "http", Protocol: gatewayv1.HTTPProtocolType, Port: 80},
						{Name: "secure", Protocol: gatewayv1.HTTPSProtocolType, Port: 443},
					},
				},
			},
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default",
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{{
						ParentRef: gatewayv1.ParentReference{
							Name:        "gw",
							Namespace:   &ns,
							SectionName: sectionNamePtr("secure"),
						},
						Conditions: []metav1.Condition{acceptedCondition()},
					}},
				}},
			},
			gwName: "gw", gwNamespace: "default",
			want: "https",
		},
		{
			name: "skips non-matching gateway",
			gateway: &gatewayv1.Gateway{
				Name: "other-gw", Namespace: "default",
				Spec: gatewayv1.GatewaySpec{
					Listeners: []gatewayv1.Listener{
						{Name: "https", Protocol: gatewayv1.HTTPSProtocolType, Port: 443},
					},
				},
			},
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default",
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{{
						ParentRef:  gatewayv1.ParentReference{Name: "other-gw", Namespace: &ns},
						Conditions: []metav1.Condition{acceptedCondition()},
					}},
				}},
			},
			gwName: "my-gw", gwNamespace: "default",
			want: "http",
		},
		{
			name: "skips non-matching namespace",
			gateway: &gatewayv1.Gateway{
				Name: "gw", Namespace: "other-ns",
				Spec: gatewayv1.GatewaySpec{
					Listeners: []gatewayv1.Listener{
						{Name: "https", Protocol: gatewayv1.HTTPSProtocolType, Port: 443},
					},
				},
			},
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default",
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{{
						ParentRef: gatewayv1.ParentReference{
							Name:      "gw",
							Namespace: namespacePtr("other-ns"),
						},
						Conditions: []metav1.Condition{acceptedCondition()},
					}},
				}},
			},
			gwName: "gw", gwNamespace: "default",
			want: "http",
		},
		{
			name:    "no parents returns http",
			gateway: nil,
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default",
			},
			gwName: "gw", gwNamespace: "default",
			want: "http",
		},
		{
			name: "skips non-accepted parent",
			gateway: &gatewayv1.Gateway{
				Name: "gw", Namespace: "default",
				Spec: gatewayv1.GatewaySpec{
					Listeners: []gatewayv1.Listener{
						{Name: "https", Protocol: gatewayv1.HTTPSProtocolType, Port: 443},
					},
				},
			},
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default",
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{
						{
							ParentRef: gatewayv1.ParentReference{Name: "gw", Namespace: &ns},
							Conditions: []metav1.Condition{{
								Type:               string(gatewayv1.RouteConditionAccepted),
								Status:             metav1.ConditionFalse,
								Reason:             "Pending",
								LastTransitionTime: metav1.Now(),
							}},
						},
						{
							ParentRef:  gatewayv1.ParentReference{Name: "gw", Namespace: &ns},
							Conditions: []metav1.Condition{acceptedCondition()},
						},
					},
				}},
			},
			gwName: "gw", gwNamespace: "default",
			want: "https",
		},
		{
			name:    "gateway not found returns http",
			gateway: nil,
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default",
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{{
						ParentRef:  gatewayv1.ParentReference{Name: "gw", Namespace: &ns},
						Conditions: []metav1.Condition{acceptedCondition()},
					}},
				}},
			},
			gwName: "gw", gwNamespace: "default",
			want: "http",
		},
		{
			name: "sectionName matches http listener",
			gateway: &gatewayv1.Gateway{
				Name: "gw", Namespace: "default",
				Spec: gatewayv1.GatewaySpec{
					Listeners: []gatewayv1.Listener{
						{Name: "web", Protocol: gatewayv1.HTTPProtocolType, Port: 80},
					},
				},
			},
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default",
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{{
						ParentRef: gatewayv1.ParentReference{
							Name:        "gw",
							Namespace:   &ns,
							SectionName: sectionNamePtr("web"),
						},
						Conditions: []metav1.Condition{acceptedCondition()},
					}},
				}},
			},
			gwName: "gw", gwNamespace: "default",
			want: "http",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := []runtime.Object{}
			if tt.gateway != nil {
				objs = append(objs, tt.gateway)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()

			got, err := SchemeFromAcceptedRoute(context.Background(), c, tt.route, tt.gwName, tt.gwNamespace)
			if (err != nil) != tt.wantErr {
				t.Errorf("SchemeFromAcceptedRoute() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("SchemeFromAcceptedRoute() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSchemeFromAcceptedRoute_TransientError(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatal(err)
	}

	ns := gatewayv1.Namespace("default")
	route := &gatewayv1.HTTPRoute{
		Name: "route", Namespace: "default",
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
			Parents: []gatewayv1.RouteParentStatus{{
				ParentRef:  gatewayv1.ParentReference{Name: "gw", Namespace: &ns},
				Conditions: []metav1.Condition{acceptedCondition()},
			}},
		}},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			if _, ok := obj.(*gatewayv1.Gateway); ok {
				return fmt.Errorf("transient API server error")
			}
			return nil
		},
	}).Build()

	got, err := SchemeFromAcceptedRoute(context.Background(), c, route, "gw", "default")
	if err == nil {
		t.Fatalf("expected error for transient Gateway fetch failure, got scheme %q", got)
	}
	if got != "" {
		t.Errorf("expected empty scheme on error, got %q", got)
	}
}

func TestGatewayAddress(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name        string
		gateway     *gatewayv1.Gateway
		gwName      string
		gwNamespace string
		want        string
		wantErr     bool
	}{
		{
			name: "prefers Hostname over IPAddress",
			gateway: &gatewayv1.Gateway{
				Name: "gw", Namespace: "default",
				Status: gatewayv1.GatewayStatus{
					Addresses: []gatewayv1.GatewayStatusAddress{
						{Type: ptr.To(gatewayv1.IPAddressType), Value: "10.0.0.1"},
						{Type: ptr.To(gatewayv1.HostnameAddressType), Value: "gw.example.com"},
					},
				},
			},
			gwName: "gw", gwNamespace: "default",
			want: "gw.example.com",
		},
		{
			name: "falls back to IPAddress when no Hostname",
			gateway: &gatewayv1.Gateway{
				Name: "gw", Namespace: "default",
				Status: gatewayv1.GatewayStatus{
					Addresses: []gatewayv1.GatewayStatusAddress{
						{Type: ptr.To(gatewayv1.IPAddressType), Value: "10.0.0.1"},
					},
				},
			},
			gwName: "gw", gwNamespace: "default",
			want: "10.0.0.1",
		},
		{
			name: "returns empty when no addresses",
			gateway: &gatewayv1.Gateway{
				Name: "gw", Namespace: "default",
			},
			gwName: "gw", gwNamespace: "default",
			want: "",
		},
		{
			name:    "returns empty when gateway not found",
			gateway: nil,
			gwName:  "gw", gwNamespace: "default",
			want: "",
		},
		{
			name: "nil type defaults to IPAddress",
			gateway: &gatewayv1.Gateway{
				Name: "gw", Namespace: "default",
				Status: gatewayv1.GatewayStatus{
					Addresses: []gatewayv1.GatewayStatusAddress{
						{Value: "10.0.0.2"},
					},
				},
			},
			gwName: "gw", gwNamespace: "default",
			want: "10.0.0.2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := []runtime.Object{}
			if tt.gateway != nil {
				objs = append(objs, tt.gateway)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()

			got, err := GatewayAddress(context.Background(), c, tt.gwName, tt.gwNamespace)
			if (err != nil) != tt.wantErr {
				t.Errorf("GatewayAddress() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("GatewayAddress() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFormatHost(t *testing.T) {
	tests := []struct {
		name string
		host string
		want string
	}{
		{name: "hostname unchanged", host: "gw.example.com", want: "gw.example.com"},
		{name: "IPv4 unchanged", host: "10.0.0.1", want: "10.0.0.1"},
		{name: "IPv6 bracketed", host: "2001:db8::1", want: "[2001:db8::1]"},
		{name: "IPv6 full bracketed", host: "fd00:10:96::1", want: "[fd00:10:96::1]"},
		{name: "empty unchanged", host: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FormatHost(tt.host)
			if got != tt.want {
				t.Errorf("FormatHost(%q) = %q, want %q", tt.host, got, tt.want)
			}
		})
	}
}

func TestValidateHostname(t *testing.T) {
	tests := []struct {
		name    string
		host    string
		wantErr bool
	}{
		{name: "valid plain host", host: "mcp.example.com", wantErr: false},
		{name: "valid single-label is a DNS subdomain", host: "mcp", wantErr: false},
		{name: "valid wildcard host", host: "*.example.com", wantErr: false},
		{name: "empty", host: "", wantErr: true},
		{name: "whitespace only", host: "   ", wantErr: true},
		{name: "leading space", host: " mcp.example.com", wantErr: true},
		{name: "IPv4 address", host: "10.0.0.1", wantErr: true},
		{name: "IPv6 address", host: "2001:db8::1", wantErr: true},
		{name: "with port", host: "mcp.example.com:8080", wantErr: true},
		{name: "with scheme", host: "https://mcp.example.com", wantErr: true},
		{name: "with path", host: "mcp.example.com/mcp", wantErr: true},
		{name: "uppercase", host: "MCP.example.com", wantErr: true},
		{name: "invalid char underscore", host: "mcp_server.example.com", wantErr: true},
		{name: "mid-label wildcard", host: "mcp.*.example.com", wantErr: true},
		{name: "bare wildcard prefix", host: "*.", wantErr: true},
		{name: "label at 63 chars ok", host: strings.Repeat("a", 63) + ".example.com", wantErr: false},
		{name: "label over 63 chars", host: strings.Repeat("a", 64) + ".example.com", wantErr: true},
		{name: "wildcard label over 63 chars", host: "*." + strings.Repeat("a", 64) + ".example.com", wantErr: true},
		{name: "hostname over 253 chars", host: strings.Repeat("a.", 127) + "example.com", wantErr: true},
		{name: "wildcard pushing over 253 chars", host: "*." + strings.Repeat("a.", 130) + "com", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateHostname(tt.host)
			if tt.wantErr && err == nil {
				t.Errorf("ValidateHostname(%q) = nil, want error", tt.host)
			}
			if !tt.wantErr && err != nil {
				t.Errorf("ValidateHostname(%q) = %v, want nil", tt.host, err)
			}
		})
	}
}

func TestIsHTTPRouteAccepted(t *testing.T) {
	ns := gatewayv1.Namespace("default")

	resolvedRefsTrue := metav1.Condition{
		Type:               string(gatewayv1.RouteConditionResolvedRefs),
		Status:             metav1.ConditionTrue,
		Reason:             "ResolvedRefs",
		LastTransitionTime: metav1.Now(),
	}

	tests := []struct {
		name        string
		route       *gatewayv1.HTTPRoute
		gwName      string
		gwNamespace string
		want        bool
	}{
		{
			name: "accepted and resolved refs",
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default", Generation: 1,
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{{
						ParentRef: gatewayv1.ParentReference{Name: "gw", Namespace: &ns},
						Conditions: []metav1.Condition{
							{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue, ObservedGeneration: 1},
							{Type: string(gatewayv1.RouteConditionResolvedRefs), Status: metav1.ConditionTrue, ObservedGeneration: 1},
						},
					}},
				}},
			},
			gwName: "gw", gwNamespace: "default",
			want: true,
		},
		{
			name: "accepted but refs not resolved",
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default", Generation: 1,
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{{
						ParentRef: gatewayv1.ParentReference{Name: "gw", Namespace: &ns},
						Conditions: []metav1.Condition{
							{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue, ObservedGeneration: 1},
						},
					}},
				}},
			},
			gwName: "gw", gwNamespace: "default",
			want: false,
		},
		{
			name: "not accepted",
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default", Generation: 1,
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{{
						ParentRef: gatewayv1.ParentReference{Name: "gw", Namespace: &ns},
						Conditions: []metav1.Condition{
							{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionFalse, ObservedGeneration: 1},
							resolvedRefsTrue,
						},
					}},
				}},
			},
			gwName: "gw", gwNamespace: "default",
			want: false,
		},
		{
			name: "stale generation ignored",
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default", Generation: 2,
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{{
						ParentRef: gatewayv1.ParentReference{Name: "gw", Namespace: &ns},
						Conditions: []metav1.Condition{
							{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue, ObservedGeneration: 1},
							{Type: string(gatewayv1.RouteConditionResolvedRefs), Status: metav1.ConditionTrue, ObservedGeneration: 1},
						},
					}},
				}},
			},
			gwName: "gw", gwNamespace: "default",
			want: false,
		},
		{
			name: "different gateway name",
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default", Generation: 1,
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{{
						ParentRef: gatewayv1.ParentReference{Name: "other-gw", Namespace: &ns},
						Conditions: []metav1.Condition{
							{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue, ObservedGeneration: 1},
							{Type: string(gatewayv1.RouteConditionResolvedRefs), Status: metav1.ConditionTrue, ObservedGeneration: 1},
						},
					}},
				}},
			},
			gwName: "gw", gwNamespace: "default",
			want: false,
		},
		{
			name: "different gateway namespace",
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default", Generation: 1,
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{{
						ParentRef: gatewayv1.ParentReference{Name: "gw", Namespace: namespacePtr("other-ns")},
						Conditions: []metav1.Condition{
							{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue, ObservedGeneration: 1},
							{Type: string(gatewayv1.RouteConditionResolvedRefs), Status: metav1.ConditionTrue, ObservedGeneration: 1},
						},
					}},
				}},
			},
			gwName: "gw", gwNamespace: "default",
			want: false,
		},
		{
			name: "no parents",
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default",
			},
			gwName: "gw", gwNamespace: "default",
			want: false,
		},
		{
			name: "nil namespace defaults to route namespace",
			route: &gatewayv1.HTTPRoute{
				Name: "route", Namespace: "default", Generation: 1,
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{
					Parents: []gatewayv1.RouteParentStatus{{
						ParentRef: gatewayv1.ParentReference{Name: "gw"},
						Conditions: []metav1.Condition{
							{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue, ObservedGeneration: 1},
							{Type: string(gatewayv1.RouteConditionResolvedRefs), Status: metav1.ConditionTrue, ObservedGeneration: 1},
						},
					}},
				}},
			},
			gwName: "gw", gwNamespace: "default",
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IsHTTPRouteAccepted(tt.route, tt.gwName, tt.gwNamespace)
			if got != tt.want {
				t.Errorf("IsHTTPRouteAccepted() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestUpdateBindingStatus(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := mcpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	t.Run("sets condition and URL", func(t *testing.T) {
		binding := &mcpv1alpha1.MCPGatewayBinding{
			Name: "b", Namespace: "default", Generation: 1,
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(binding).WithObjects(binding).Build()

		err := UpdateBindingStatus(context.Background(), c.Status(), binding, metav1.ConditionTrue, "Ready", "all good", "http://example.com/mcp", nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if binding.Status.URL != "http://example.com/mcp" {
			t.Errorf("URL = %q, want %q", binding.Status.URL, "http://example.com/mcp")
		}
		if len(binding.Status.Conditions) != 1 {
			t.Fatalf("expected 1 condition, got %d", len(binding.Status.Conditions))
		}
		cond := binding.Status.Conditions[0]
		if cond.Status != metav1.ConditionTrue || cond.Reason != "Ready" {
			t.Errorf("condition = %v/%v, want True/Ready", cond.Status, cond.Reason)
		}
	})

	t.Run("skips update when unchanged", func(t *testing.T) {
		binding := &mcpv1alpha1.MCPGatewayBinding{
			Name: "b", Namespace: "default", Generation: 1,
			Status: mcpv1alpha1.MCPGatewayBindingStatus{
				URL: "http://example.com/mcp",
				Conditions: []metav1.Condition{{
					Type:               "Registered",
					Status:             metav1.ConditionTrue,
					Reason:             "Ready",
					Message:            "all good",
					ObservedGeneration: 1,
				}},
			},
		}
		calls := 0
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(binding).WithObjects(binding).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					calls++
					return client.Status().Update(ctx, obj, opts...)
				},
			}).Build()

		err := UpdateBindingStatus(context.Background(), c.Status(), binding, metav1.ConditionTrue, "Ready", "all good", "http://example.com/mcp", nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 0 {
			t.Errorf("expected 0 status updates (no-op), got %d", calls)
		}
	})

	registered := func() mcpv1alpha1.MCPGatewayBindingStatus {
		return mcpv1alpha1.MCPGatewayBindingStatus{
			URL: "http://example.com/mcp",
			Conditions: []metav1.Condition{{
				Type:               "Registered",
				Status:             metav1.ConditionTrue,
				Reason:             "Ready",
				Message:            "all good",
				ObservedGeneration: 1,
			}},
		}
	}

	t.Run("updates when only the ingress sources change", func(t *testing.T) {
		binding := &mcpv1alpha1.MCPGatewayBinding{
			Name: "b", Namespace: "default", Generation: 1,
			Status: registered(),
		}
		calls := 0
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(binding).WithObjects(binding).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, client client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					calls++
					return client.Status().Update(ctx, obj, opts...)
				},
			}).Build()

		sources := NamespaceIngressSources("mcp-system", "gateway-system")
		err := UpdateBindingStatus(context.Background(), c.Status(), binding, metav1.ConditionTrue, "Ready", "all good", "http://example.com/mcp", sources)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if calls != 1 {
			t.Errorf("expected 1 status update, got %d", calls)
		}
		persisted := &mcpv1alpha1.MCPGatewayBinding{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(binding), persisted); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(persisted.Status.IngressSources, sources) {
			t.Errorf("persisted ingressSources = %#v, want %#v", persisted.Status.IngressSources, sources)
		}
	})

	t.Run("clears the ingress sources", func(t *testing.T) {
		status := registered()
		status.IngressSources = NamespaceIngressSources("gateway-system")
		binding := &mcpv1alpha1.MCPGatewayBinding{
			Name: "b", Namespace: "default", Generation: 1,
			Status: status,
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(binding).WithObjects(binding).Build()

		err := UpdateBindingStatus(context.Background(), c.Status(), binding, metav1.ConditionTrue, "Ready", "all good", "http://example.com/mcp", nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		persisted := &mcpv1alpha1.MCPGatewayBinding{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(binding), persisted); err != nil {
			t.Fatal(err)
		}
		if len(persisted.Status.IngressSources) != 0 {
			t.Errorf("persisted ingressSources = %#v, want none", persisted.Status.IngressSources)
		}
	})
}

func TestNamespaceIngressSources(t *testing.T) {
	peer := func(ns string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"kubernetes.io/metadata.name": ns},
			},
		}
	}
	tests := []struct {
		name       string
		namespaces []string
		want       []networkingv1.NetworkPolicyPeer
	}{
		{name: "one peer per namespace in order", namespaces: []string{"mcp-system", "gateway-system"}, want: []networkingv1.NetworkPolicyPeer{peer("mcp-system"), peer("gateway-system")}},
		{name: "deduplicates", namespaces: []string{"gateway-system", "gateway-system"}, want: []networkingv1.NetworkPolicyPeer{peer("gateway-system")}},
		{name: "skips empty namespaces", namespaces: []string{"", "gateway-system"}, want: []networkingv1.NetworkPolicyPeer{peer("gateway-system")}},
		{name: "no namespaces", namespaces: nil, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NamespaceIngressSources(tt.namespaces...); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("NamespaceIngressSources() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestRefKey(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		refName   string
		want      string
	}{
		{name: "namespace and name", namespace: "ns", refName: "gw", want: "ns/gw"},
		{name: "empty namespace", namespace: "", refName: "gw", want: "/gw"},
		{name: "empty name", namespace: "ns", refName: "", want: "ns/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RefKey(tt.namespace, tt.refName); got != tt.want {
				t.Errorf("RefKey(%q, %q) = %q, want %q", tt.namespace, tt.refName, got, tt.want)
			}
		})
	}
}

func TestEnsureBindingAnnotations(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := mcpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	t.Run("patches when annotation is absent", func(t *testing.T) {
		binding := &mcpv1alpha1.MCPGatewayBinding{
			Name: "b", Namespace: "default",
		}
		patches := 0
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(binding).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).Build()

		err := EnsureBindingAnnotations(context.Background(), c, binding,
			map[string]string{AnnotationGatewayRef: "ns/gw"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if patches != 1 {
			t.Errorf("expected 1 patch, got %d", patches)
		}
		if binding.Annotations[AnnotationGatewayRef] != "ns/gw" {
			t.Errorf("annotation = %q, want %q", binding.Annotations[AnnotationGatewayRef], "ns/gw")
		}
		persisted := &mcpv1alpha1.MCPGatewayBinding{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(binding), persisted); err != nil {
			t.Fatalf("get after patch: %v", err)
		}
		if persisted.Annotations[AnnotationGatewayRef] != "ns/gw" {
			t.Errorf("persisted annotation = %q, want %q", persisted.Annotations[AnnotationGatewayRef], "ns/gw")
		}
	})

	t.Run("patches when annotation value differs", func(t *testing.T) {
		binding := &mcpv1alpha1.MCPGatewayBinding{
			Name:        "b",
			Namespace:   "default",
			Annotations: map[string]string{AnnotationGatewayRef: "old-ns/old-gw"},
		}
		patches := 0
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(binding).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).Build()

		err := EnsureBindingAnnotations(context.Background(), c, binding,
			map[string]string{AnnotationGatewayRef: "ns/gw"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if patches != 1 {
			t.Errorf("expected 1 patch, got %d", patches)
		}
		if binding.Annotations[AnnotationGatewayRef] != "ns/gw" {
			t.Errorf("annotation = %q, want %q", binding.Annotations[AnnotationGatewayRef], "ns/gw")
		}
	})

	t.Run("no-op when annotations already match", func(t *testing.T) {
		binding := &mcpv1alpha1.MCPGatewayBinding{
			Name:      "b",
			Namespace: "default",
			Annotations: map[string]string{
				AnnotationGatewayRef:   "ns/gw",
				AnnotationExtensionRef: "ns/ext",
			},
		}
		patches := 0
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(binding).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, cl client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					return cl.Patch(ctx, obj, patch, opts...)
				},
			}).Build()

		err := EnsureBindingAnnotations(context.Background(), c, binding,
			map[string]string{AnnotationGatewayRef: "ns/gw"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if patches != 0 {
			t.Errorf("expected 0 patches (no-op), got %d", patches)
		}
	})

	t.Run("returns error when patch fails", func(t *testing.T) {
		binding := &mcpv1alpha1.MCPGatewayBinding{
			Name: "b", Namespace: "default",
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(binding).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
					return fmt.Errorf("transient API server error")
				},
			}).Build()

		err := EnsureBindingAnnotations(context.Background(), c, binding,
			map[string]string{AnnotationGatewayRef: "ns/gw"})
		if err == nil {
			t.Fatal("expected error when patch fails, got nil")
		}
	})
}

func sectionNamePtr(s string) *gatewayv1.SectionName {
	sn := gatewayv1.SectionName(s)
	return &sn
}

func namespacePtr(s string) *gatewayv1.Namespace {
	ns := gatewayv1.Namespace(s)
	return &ns
}

func TestFindBindingsForService(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := mcpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	binding := func(name, namespace, provider, service string) client.Object {
		return &mcpv1alpha1.MCPGatewayBinding{
			Name: name, Namespace: namespace, Annotations: map[string]string{AnnotationServiceRef: service},
			Spec: mcpv1alpha1.MCPGatewayBindingSpec{Provider: provider},
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		binding("matching", "tenant", "httproute", "tenant/backend"),
		binding("other-provider", "tenant", "kuadrant", "tenant/backend"),
		binding("other-service", "tenant", "httproute", "tenant/other"),
		binding("other-namespace", "other", "httproute", "tenant/backend"),
	).Build()
	// WatchesMetadata delivers this type, not a typed Service.
	service := &metav1.PartialObjectMetadata{Name: "backend", Namespace: "tenant"}
	requests := FindBindingsForService(context.Background(), c, "httproute", service)
	if len(requests) != 1 || requests[0].Name != "matching" || requests[0].Namespace != "tenant" {
		t.Fatalf("expected only matching tenant/provider binding, got %v", requests)
	}
}

// A missing backend must remain discoverable by the Service watch so creation
// can recover the binding without an MCPServer spec change.
func TestResolveAndRecordBackendServiceMissingDependency(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := mcpv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	binding := &mcpv1alpha1.MCPGatewayBinding{
		Name: "binding", Namespace: "default",
		Spec: mcpv1alpha1.MCPGatewayBindingSpec{Provider: "httproute"},
	}
	server := &mcpv1.MCPServer{
		Name: "server", Namespace: "default",
		Spec: mcpv1.MCPServerSpec{ServiceRef: &mcpv1.ServiceReference{Name: "backend"}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(binding).Build()
	endpoint, err := ResolveAndRecordBackendService(ctx, c, c, binding, server)
	if err == nil {
		t.Fatal("expected resolution to fail for missing Service")
	}
	if endpoint.Name != "backend" {
		t.Fatalf("lost Service identity: %+v", endpoint)
	}
	svc := &corev1.Service{
		Name: "backend", Namespace: "default",
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "mcp", Port: 9090}}},
	}
	requests := FindBindingsForService(ctx, c, "httproute", svc)
	if len(requests) != 1 || requests[0].NamespacedName != client.ObjectKeyFromObject(binding) {
		t.Fatalf("missing Service dependency was not persisted: %v", requests)
	}
	if err := c.Create(ctx, svc); err != nil {
		t.Fatal(err)
	}
	endpoint, err = ResolveAndRecordBackendService(ctx, c, c, binding, server)
	if err != nil {
		t.Fatal(err)
	}
	if endpoint.Name != "backend" || endpoint.Port != 9090 {
		t.Fatalf("unexpected endpoint: %+v", endpoint)
	}
}
