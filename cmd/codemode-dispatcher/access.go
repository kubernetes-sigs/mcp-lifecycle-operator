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
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/auth"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

const executePermission = "execute"
const dispatcherAPIGroup = "mcp.x-k8s.io"

const unavailableReview = "dispatcher access could not be verified"

// dispatcherAccess checks each HTTP request, including discovery and session
// requests, before the MCP server handles it. Only the authenticated identity
// reaches the authorization review. The bearer never reaches tool handlers.
func dispatcherAccess(reviewer kubernetes.Interface, namespace, toolset string) func(http.Handler) http.Handler {
	verify := auth.RequireBearerToken(func(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		review, err := reviewer.AuthenticationV1().TokenReviews().Create(ctx, &authenticationv1.TokenReview{
			Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{codemode.DispatcherAudience}},
		}, metav1.CreateOptions{})
		if err != nil || review == nil {
			if w, ok := reviewWriterFrom(ctx); ok {
				w.unavailable = true
			}
			return nil, fmt.Errorf("%s", unavailableReview)
		}
		status := review.Status
		if status.Error != "" || !status.Authenticated || status.User.Username == "" ||
			!slices.Contains(status.Audiences, codemode.DispatcherAudience) {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{
			UserID: fmt.Sprintf("%q/%q", status.User.Username, status.User.UID),
			Extra:  map[string]any{"kubernetesUser": status.User},
		}, nil
	}, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})

	return func(next http.Handler) http.Handler {
		authorize := verify(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Authentication succeeded, so the rest of the request uses the
			// original writer, which supports streaming.
			if reviewing, ok := w.(*reviewWriter); ok {
				w = reviewing.ResponseWriter
			}
			token := auth.TokenInfoFromContext(r.Context())
			user := token.Extra["kubernetesUser"].(authenticationv1.UserInfo)
			extra := make(map[string]authorizationv1.ExtraValue, len(user.Extra))
			for key, values := range user.Extra {
				extra[key] = authorizationv1.ExtraValue(values)
			}
			review, err := reviewer.AuthorizationV1().SubjectAccessReviews().Create(r.Context(), &authorizationv1.SubjectAccessReview{
				Spec: authorizationv1.SubjectAccessReviewSpec{
					User: user.Username, UID: user.UID, Groups: user.Groups, Extra: extra,
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Group: dispatcherAPIGroup, Resource: "mcptoolsets", Subresource: executePermission,
						Verb: "create", Namespace: namespace, Name: toolset,
					},
				},
			}, metav1.CreateOptions{})
			if err != nil || review == nil {
				http.Error(w, unavailableReview, http.StatusServiceUnavailable)
				return
			}
			// An authorizer can return a decision together with an evaluation
			// error from another authorizer in the chain. Only a missing
			// decision with an evaluation error is a transient failure.
			status := review.Status
			if !status.Allowed && !status.Denied && status.EvaluationError != "" {
				http.Error(w, unavailableReview, http.StatusServiceUnavailable)
				return
			}
			if !status.Allowed || status.Denied {
				http.Error(w, "caller is not allowed to use this toolset", http.StatusForbidden)
				return
			}
			r.Header.Del("Authorization")
			next.ServeHTTP(w, r)
		}))
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reviewing := &reviewWriter{ResponseWriter: w}
			authorize.ServeHTTP(reviewing, r.WithContext(context.WithValue(r.Context(), reviewWriterKey{}, reviewing)))
		})
	}
}

// reviewWriter reports a TokenReview that could not run as 503, like a failed
// SubjectAccessReview, so callers retry an API server outage. The bearer
// middleware answers every verifier error other than an invalid token with 500.
type reviewWriter struct {
	http.ResponseWriter
	unavailable bool
}

type reviewWriterKey struct{}

func reviewWriterFrom(ctx context.Context) (*reviewWriter, bool) {
	w, ok := ctx.Value(reviewWriterKey{}).(*reviewWriter)
	return w, ok
}

func (w *reviewWriter) WriteHeader(code int) {
	if w.unavailable && code == http.StatusInternalServerError {
		code = http.StatusServiceUnavailable
	}
	w.ResponseWriter.WriteHeader(code)
}
