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
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// ErrEndpointOutsideAllowList marks a request that would escape the approved endpoint.
var ErrEndpointOutsideAllowList = errors.New("backend request leaves the permitted endpoint")

// CertificatePEM returns the parseable certificate blocks in bundle as PEM.
// Other blocks and surrounding text must stay out of endpoint configuration.
func CertificatePEM(bundle []byte) (string, error) {
	var certificates bytes.Buffer
	for {
		block, rest := pem.Decode(bundle)
		if block == nil {
			break
		}
		bundle = rest
		if block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err == nil {
			certificates.Write(pem.EncodeToMemory(block))
		}
	}
	if certificates.Len() == 0 {
		return "", errors.New("CA bundle contains no valid PEM certificates")
	}
	return certificates.String(), nil
}

// EndpointHTTPClient keeps MCP traffic on the configured backend endpoint,
// including when the backend returns a redirect. An explicit CA bundle
// replaces the system roots while retaining normal hostname verification.
func EndpointHTTPClient(endpoint Endpoint, timeout time.Duration) (*http.Client, error) {
	origin, err := url.Parse(endpoint.URL)
	if err != nil {
		return nil, fmt.Errorf("parsing backend endpoint: %w", err)
	}
	if (origin.Scheme != "http" && origin.Scheme != "https") || origin.Hostname() == "" {
		return nil, fmt.Errorf("backend endpoint must be an absolute HTTP(S) URL")
	}
	transport := endpointTransport{endpoint: origin}
	if endpoint.CABundle != "" {
		if origin.Scheme != "https" {
			return nil, errors.New("backend CA bundle requires an HTTPS endpoint")
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(endpoint.CABundle)) {
			return nil, errors.New("backend CA bundle contains no valid PEM certificates")
		}
		transport.tlsTransport = http.DefaultTransport.(*http.Transport).Clone()
		transport.tlsTransport.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    roots,
		}
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
	}, nil
}

type endpointTransport struct {
	endpoint     *url.URL
	tlsTransport *http.Transport
}

func (t endpointTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != t.endpoint.Scheme || req.URL.Host != t.endpoint.Host ||
		req.URL.EscapedPath() != t.endpoint.EscapedPath() || req.URL.RawQuery != t.endpoint.RawQuery {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, ErrEndpointOutsideAllowList
	}
	if t.tlsTransport != nil {
		return t.tlsTransport.RoundTrip(req)
	}
	return http.DefaultTransport.RoundTrip(req)
}

func (t endpointTransport) CloseIdleConnections() {
	if t.tlsTransport != nil {
		t.tlsTransport.CloseIdleConnections()
	}
}
