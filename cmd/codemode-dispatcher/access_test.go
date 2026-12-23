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

package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/auth"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

const testToken = "synthetic-token"

func TestDispatcherAccess(t *testing.T) {
	for _, tc := range []struct {
		name      string
		token     string
		rejected  bool
		audiences []string
		tokenErr  error
		authzErr  error
		allowed   bool
		denied    bool
		evalErr   string
		want      int
		sarCalls  int
	}{
		{name: "missing token", want: http.StatusUnauthorized},
		{name: "rejected token", token: testToken, rejected: true, want: http.StatusUnauthorized},
		{name: "wrong audience", token: testToken, audiences: []string{"another-service"}, want: http.StatusUnauthorized},
		{name: "missing audience", token: testToken, audiences: []string{}, want: http.StatusUnauthorized},
		{name: "token review unavailable", token: testToken, tokenErr: errors.New(testToken), want: http.StatusServiceUnavailable},
		{name: "subject review unavailable", token: testToken, authzErr: errors.New(testToken), want: http.StatusServiceUnavailable, sarCalls: 1},
		{name: "denied", token: testToken, denied: true, want: http.StatusForbidden, sarCalls: 1},
		{name: "no decision", token: testToken, want: http.StatusForbidden, sarCalls: 1},
		{name: "allowed", token: testToken, allowed: true, want: http.StatusNoContent, sarCalls: 1},
		{name: "evaluation error without decision", token: testToken, evalErr: "authorizer unavailable", want: http.StatusServiceUnavailable, sarCalls: 1},
		{name: "allowed despite evaluation error", token: testToken, allowed: true, evalErr: "authorizer unavailable", want: http.StatusNoContent, sarCalls: 1},
		{name: "denied with evaluation error", token: testToken, denied: true, evalErr: "authorizer unavailable", want: http.StatusForbidden, sarCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			user := authenticationv1.UserInfo{
				Username: "test-caller", UID: "test-caller-uid", Groups: []string{"test-group"},
				Extra: map[string]authenticationv1.ExtraValue{"example.com/team": {"test-team"}},
			}
			client.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
				request := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
				want := authenticationv1.TokenReviewSpec{Token: tc.token, Audiences: []string{codemode.DispatcherAudience}}
				if !reflect.DeepEqual(request.Spec, want) {
					t.Errorf("TokenReview did not use the received credential and dispatcher audience")
				}
				audiences := tc.audiences
				if audiences == nil {
					audiences = want.Audiences
				}
				return true, &authenticationv1.TokenReview{
					Status: authenticationv1.TokenReviewStatus{Authenticated: !tc.rejected, User: user, Audiences: audiences},
				}, tc.tokenErr
			})
			sarCalls := 0
			client.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
				sarCalls++
				request := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
				want := authorizationv1.SubjectAccessReviewSpec{
					User: user.Username, UID: user.UID, Groups: user.Groups,
					Extra: map[string]authorizationv1.ExtraValue{"example.com/team": {"test-team"}},
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Namespace: "tenant", Name: "ops", Group: "mcp.x-k8s.io", Resource: "mcptoolsets",
						Subresource: "execute", Verb: "create",
					},
				}
				if !reflect.DeepEqual(request.Spec, want) {
					t.Errorf("unexpected access review: %+v", request.Spec)
				}
				return true, &authorizationv1.SubjectAccessReview{
					Status: authorizationv1.SubjectAccessReviewStatus{Allowed: tc.allowed, Denied: tc.denied, EvaluationError: tc.evalErr},
				}, tc.authzErr
			})
			handler := dispatcherAccess(client, "tenant", "ops")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" || auth.TokenInfoFromContext(r.Context()).UserID == "" {
					t.Error("expected authenticated identity without bearer in the handler")
				}
				if _, wrapped := w.(*reviewWriter); wrapped {
					t.Error("expected the original response writer in the handler")
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			if tc.token != "" {
				request.Header.Set("Authorization", "Bearer "+tc.token)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != tc.want || sarCalls != tc.sarCalls {
				t.Errorf("status and access reviews = %d, %d; want %d, %d", response.Code, sarCalls, tc.want, tc.sarCalls)
			}
			if strings.Contains(response.Body.String(), testToken) {
				t.Error("review error exposed the caller credential")
			}
		})
	}
}
