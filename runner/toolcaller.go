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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/codemode"
)

// ToolCaller forwards a single MCP tools/call to a named server and returns the
// decoded result. Implementations enforce nothing about the allow-list; the
// engine performs containment before dispatching here.
type ToolCaller interface {
	Call(ctx context.Context, server, tool string, args map[string]any) (any, error)
}

const (
	runnerClientName    = "mcp-code-mode-runner"
	runnerClientVersion = "v0.1.0"
)

// mcpToolCaller forwards tool calls to allow-listed MCPServer endpoints over the
// MCP protocol using the go-sdk client. Sessions are established lazily and
// reused across calls within a single execution.
type mcpToolCaller struct {
	endpoints map[string]codemode.Endpoint

	mu       sync.Mutex
	sessions map[string]*backendSession
	closing  sync.WaitGroup
}

type backendSession struct {
	*mcp.ClientSession
	httpClient *http.Client
}

// temporaryBackendTransport surfaces transient HTTP rejections as transport
// failures before the MCP SDK discards their status. The runner lets scripts
// catch these failures and never resends the request itself.
type temporaryBackendTransport struct{ http.RoundTripper }

func (t temporaryBackendTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	response, err := t.RoundTripper.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	switch response.StatusCode {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		_ = response.Body.Close()
		return nil, fmt.Errorf("backend HTTP %d %s", response.StatusCode, http.StatusText(response.StatusCode))
	default:
		return response, nil
	}
}

func (s *backendSession) close() {
	_ = s.Close()
	s.httpClient.CloseIdleConnections()
}

// newMCPToolCaller builds a caller for the given allow-listed endpoints.
func newMCPToolCaller(endpoints []codemode.Endpoint) *mcpToolCaller {
	m := &mcpToolCaller{
		endpoints: make(map[string]codemode.Endpoint, len(endpoints)),
		sessions:  make(map[string]*backendSession),
	}
	for _, e := range endpoints {
		m.endpoints[e.Server] = e
	}
	return m
}

// Call forwards to MCP tools/call on the named server. A connection or transport
// failure is reported as ToolUnavailable; a tool that reports its own failure is
// surfaced as a ScriptError so the script author sees it as a logic error.
func (m *mcpToolCaller) Call(ctx context.Context, server, tool string, args map[string]any) (any, error) {
	session, err := m.session(ctx, server)
	if err != nil {
		return nil, m.backendCallError(ctx, server, "connecting", err)
	}

	if args == nil {
		args = map[string]any{}
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		re := m.backendCallError(ctx, server, "calling "+tool, err)
		if re.Type == ErrorTypeToolUnavailable {
			// The session may be unusable after a transport failure. Drop it so
			// that a script which catches ToolUnavailable and retries reconnects.
			m.dropSession(server, session)
		}
		return nil, re
	}
	if res.IsError {
		if m.endpoints[server].Credential != nil {
			return nil, scriptError("tool %s/%s returned an error", server, tool)
		}
		return nil, scriptError("tool %s/%s returned an error: %s", server, tool, contentText(res.Content))
	}

	return decodeResult(res), nil
}

// listTools is only used by the runner's trusted discovery operation.
func (m *mcpToolCaller) listTools(ctx context.Context, server, name string) ([]codemode.BackendTool, error) {
	session, err := m.session(ctx, server)
	if err != nil {
		return nil, m.backendCallError(ctx, server, "connecting", err)
	}
	tools := []codemode.BackendTool{}
	for tool, err := range session.Tools(ctx, nil) {
		if err != nil {
			return nil, m.backendCallError(ctx, server, "listing tools", err)
		}
		switch name {
		case "":
			tools = append(tools, codemode.BackendTool{Name: tool.Name, Description: tool.Description})
		case tool.Name:
			return []codemode.BackendTool{{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema}}, nil
		}
	}
	return tools, nil
}

func (m *mcpToolCaller) backendCallError(ctx context.Context, server, operation string, err error) *RunnerError {
	failure := toolCallError(ctx, server, operation, err)
	if m.endpoints[server].Credential != nil {
		// An authenticated backend's diagnostics can reflect request headers.
		// Keep the classification without exposing those diagnostics to JS.
		failure.Message = fmt.Sprintf("%s credentialed server %q failed", operation, server)
	}
	return failure
}

// toolCallError classifies a failed connect or tools/call. When the execution
// context has ended, the failure is the context's: an expired deadline becomes a
// TimeoutError and a cancellation stays fatal, so a script cannot catch either
// as ToolUnavailable. While the context is live, a deadline in the error chain
// comes from a transport timeout, such as a dial timeout, and means the server
// is unreachable. A server that lost the session, for example after a restart,
// is unavailable until the runner reconnects.
func toolCallError(ctx context.Context, server, operation string, err error) *RunnerError {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return timeoutError("%s server %q: %v", operation, server, err)
		}
		return backendError("%s server %q: %v", operation, server, err)
	}
	if !errors.Is(err, codemode.ErrEndpointOutsideAllowList) && !errors.Is(err, context.Canceled) {
		_, transportFailed := errors.AsType[*url.Error](err)
		if transportFailed || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
			errors.Is(err, net.ErrClosed) || errors.Is(err, mcp.ErrSessionMissing) {
			return &RunnerError{Type: ErrorTypeToolUnavailable, Message: fmt.Sprintf("%s server %q: %v", operation, server, err)}
		}
	}
	return backendError("%s server %q: %v", operation, server, err)
}

// session returns a connected session for the server, dialing on first use.
func (m *mcpToolCaller) session(ctx context.Context, server string) (*backendSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if s, ok := m.sessions[server]; ok {
		return s, nil
	}

	endpoint, ok := m.endpoints[server]
	if !ok {
		// Should not happen: the engine enforces containment before dispatching.
		return nil, fmt.Errorf("server %q is not in the allow-list", server)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: runnerClientName, Version: runnerClientVersion}, nil)
	// Connect and CallTool use the execution context. The SDK separately bounds
	// session cleanup, so the HTTP client needs no shorter request timeout.
	httpClient, err := backendHTTPClient(endpoint)
	if err != nil {
		return nil, err
	}
	// Retain the original client so CloseIdleConnections reaches the scoped
	// transport, including its endpoint-specific TLS connection pool.
	mcpHTTPClient := *httpClient
	mcpHTTPClient.Transport = temporaryBackendTransport{httpClient.Transport}
	transport := &mcp.StreamableClientTransport{
		Endpoint:             endpoint.URL,
		HTTPClient:           &mcpHTTPClient,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}

	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		httpClient.CloseIdleConnections()
		return nil, err
	}
	backend := &backendSession{ClientSession: session, httpClient: httpClient}
	m.sessions[server] = backend
	return backend, nil
}

// backendHTTPClient wraps the exact-endpoint guard so the bearer placeholder
// applies to every MCP request, including initialization and session deletion.
func backendHTTPClient(endpoint codemode.Endpoint) (*http.Client, error) {
	client, err := codemode.EndpointHTTPClient(endpoint, 0)
	if err != nil || endpoint.Credential == nil {
		return client, err
	}
	if err := endpoint.Credential.Validate(); err != nil {
		return nil, err
	}
	target, err := url.Parse(endpoint.URL)
	if err != nil || target.Scheme != "https" || target.User != nil || endpoint.CABundle != "" {
		return nil, errors.New("provider credentials require HTTPS with OpenShell proxy trust")
	}

	key := endpoint.Credential.TokenEnv
	placeholder := os.Getenv(key)
	if !isProviderPlaceholder(placeholder, key) {
		return nil, errors.New("OpenShell provider placeholder is missing or invalid")
	}
	client.Transport = providerTransport{RoundTripper: client.Transport, placeholder: placeholder}
	return client, nil
}

// OpenShell emits bare, revisioned and stable placeholders. The value must
// name the configured environment key and be safe to use as an HTTP header.
var providerPlaceholderRevision = regexp.MustCompile(`^(v[0-9]+|s[0-9a-f]{64})_$`)

func isProviderPlaceholder(value, key string) bool {
	suffix, ok := strings.CutPrefix(value, "openshell:resolve:env:")
	if !ok || key == "" {
		return false
	}
	revision, ok := strings.CutSuffix(suffix, key)
	return ok && (revision == "" || providerPlaceholderRevision.MatchString(revision))
}

type providerTransport struct {
	http.RoundTripper
	placeholder string
}

func (t providerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	request := req.Clone(req.Context())
	request.Header.Set("Authorization", "Bearer "+t.placeholder)
	return t.RoundTripper.RoundTrip(request)
}

func (t providerTransport) CloseIdleConnections() {
	if closer, ok := t.RoundTripper.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// dropSession removes the cached session for server, if it is still the given
// one, and closes it. The next call to the server dials a new session.
func (m *mcpToolCaller) dropSession(server string, session *backendSession) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessions[server] == session {
		delete(m.sessions, server)
		// The SDK bounds the DELETE. Keep that wait out of the script's
		// retry path, but include it in final cleanup.
		m.closing.Go(session.close)
	}
}

// closeAll tears down every open session after execution. Closing concurrently
// keeps the SDK's per-session DELETE timeouts from accumulating.
func (m *mcpToolCaller) closeAll() {
	m.mu.Lock()
	for _, session := range m.sessions {
		m.closing.Go(session.close)
	}
	clear(m.sessions)
	m.mu.Unlock()
	m.closing.Wait()
}

// decodeResult prefers structured content when present. Otherwise it
// joins text blocks in order without a separator, then parses the combined
// text as JSON or returns it as a string. Non-text blocks are ignored. An
// empty text result becomes nil.
func decodeResult(res *mcp.CallToolResult) any {
	if res.StructuredContent != nil {
		return structuredValue(res.StructuredContent)
	}
	text := contentText(res.Content)
	if text == "" {
		return nil
	}
	var v any
	if err := json.Unmarshal([]byte(text), &v); err == nil {
		return v
	}
	return text
}

// structuredValue converts the SDK's JSON number representation at the
// JavaScript boundary. JSON values returned by the tool call are owned here. A
// number outside the float64 range stays its JSON text as a string, because
// +Inf or -Inf could not be serialized in the final result.
func structuredValue(value any) any {
	switch v := value.(type) {
	case json.Number:
		number, err := v.Float64()
		if err != nil {
			return v.String()
		}
		return number
	case json.RawMessage:
		// The SDK preserves a present structured null as RawMessage("null").
		if string(v) == "null" {
			return nil
		}
	case map[string]any:
		for name, child := range v {
			v[name] = structuredValue(child)
		}
	case []any:
		for i, child := range v {
			v[i] = structuredValue(child)
		}
	}
	return value
}

// contentText concatenates the text of all TextContent parts.
func contentText(content []mcp.Content) string {
	var b strings.Builder
	for _, c := range content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}
