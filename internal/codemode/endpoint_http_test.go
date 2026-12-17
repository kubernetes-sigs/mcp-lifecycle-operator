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
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type trackedRequestBody struct {
	io.Reader
	closed bool
}

func (b *trackedRequestBody) Close() error {
	b.closed = true
	return nil
}

func TestEndpointHTTPClientClosesRejectedRequestBody(t *testing.T) {
	client, err := EndpointHTTPClient("http://backend.test/mcp", 0)
	if err != nil {
		t.Fatal(err)
	}
	body := &trackedRequestBody{Reader: strings.NewReader("input")}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://backend.test/other", body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Transport.RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrEndpointOutsideAllowList) || !body.closed {
		t.Fatalf("rejected request error = %v, body closed = %t", err, body.closed)
	}
}

func TestEndpointHTTPClientRestrictsRequestsToBackendEndpoint(t *testing.T) {
	var unexpectedCalls atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		unexpectedCalls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer other.Close()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same-origin":
			http.Redirect(w, r, "/different-path", http.StatusTemporaryRedirect)
		case "/off-origin":
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		case "/mcp":
			w.WriteHeader(http.StatusNoContent)
		default:
			unexpectedCalls.Add(1)
		}
	}))
	defer backend.Close()

	endpoint := backend.URL + "/mcp"
	client, err := EndpointHTTPClient(endpoint, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(endpoint)
	if err != nil {
		t.Fatalf("requesting configured endpoint: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("configured endpoint returned status %d", resp.StatusCode)
	}
	for _, path := range []string{"/same-origin", "/off-origin"} {
		endpoint := backend.URL + path
		client, err := EndpointHTTPClient(endpoint, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Get(endpoint)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("client accepted redirect from %s", path)
		}
	}
	if calls := unexpectedCalls.Load(); calls != 0 {
		t.Fatalf("redirect targets saw %d requests", calls)
	}
}
