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
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// ErrEndpointOutsideAllowList marks a request that would escape the approved endpoint.
var ErrEndpointOutsideAllowList = errors.New("backend request leaves the permitted endpoint")

// EndpointHTTPClient keeps MCP traffic on the configured backend endpoint,
// including when the backend returns a redirect.
func EndpointHTTPClient(endpoint string, timeout time.Duration) (*http.Client, error) {
	origin, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("parsing backend endpoint: %w", err)
	}
	if (origin.Scheme != "http" && origin.Scheme != "https") || origin.Hostname() == "" {
		return nil, fmt.Errorf("backend endpoint must be an absolute HTTP(S) URL")
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: endpointTransport{endpoint: origin},
	}, nil
}

type endpointTransport struct {
	endpoint *url.URL
}

func (t endpointTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != t.endpoint.Scheme || req.URL.Host != t.endpoint.Host ||
		req.URL.EscapedPath() != t.endpoint.EscapedPath() || req.URL.RawQuery != t.endpoint.RawQuery {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, ErrEndpointOutsideAllowList
	}
	return http.DefaultTransport.RoundTrip(req)
}
