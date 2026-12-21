# Code Mode backend credential fixture

`TestCodeModeBackendCredentials` exercises both discovery and execution against the same HTTPS MCP server with valid and invalid provider credentials. Use the existing Code Mode e2e setup with an OpenShell gateway. For a live Firecracker run, provision the gateway with sandboxd on a KVM-capable test host.

1. Build this directory's Go binary into an image with Ko. Deploy it behind a Service named `auth-backend` on port 8443. Mount a TLS certificate and key at `/tls/tls.crt` and `/tls/tls.key`, and set `MCP_TEST_BEARER_TOKEN` from a test Secret. Use a certificate with the Service DNS name. Trust the fixture CA in the supervisor's upstream trust store and in the operator's client trust store for the initial MCPServer reachability check. Apply these trust settings only to the disposable test deployment.
2. Register an `MCPServer` named `auth-backend` with that Deployment and Service as its `workloadRef` and `serviceRef`. Enable TLS under `transport.tls`. Use the supervisor trust above for this fixture.
3. Import [provider-profile.yaml](provider-profile.yaml) and create two provider instances using the profile. Give the first the fixture's test token and the second a different test token as `MCPLO_TOOL_AUTH`.
4. Create two toolsets that each list `auth-backend`. Bind the first toolset to the valid provider and the second to the invalid provider through [the gateway Secret annotation](../../../../internal/codemode/openshell/README.md#experimental-backend-credentials). Wait for both dispatchers to roll out and check that their endpoint definitions contain their respective provider references.

Set `CODEMODE_CREDENTIALS_ALLOWED_DEPLOYMENT` and `CODEMODE_CREDENTIALS_DENIED_DEPLOYMENT` to the two dispatcher Deployment names. The test discovers the operator namespace unless `CODEMODE_DISPATCHER_NAMESPACE` is set.

```sh
CODEMODE_CREDENTIALS_E2E=1 CODEMODE_DISPATCHER_CA_FILE=/path/to/dispatcher-ca.pem \
  go test -tags=e2e ./test/e2e -run '^TestCodeModeBackendCredentials$' -v -kubeconfig "$KUBECONFIG"
```

On sandboxd, correlate the test interval with the boot and deletion entries in the DaemonSet logs. The test checks the MCP results and credentials. The logs show which runtime served those requests.
