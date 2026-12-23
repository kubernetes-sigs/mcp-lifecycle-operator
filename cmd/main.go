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

// Generated from kubebuilder template:
// https://github.com/kubernetes-sigs/kubebuilder/blob/v4.11.1/pkg/plugins/golang/v4/scaffolds/internal/templates/cmd/main.go

package main

import (
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"strings"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	mcpv1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1"
	mcpv1alpha1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1alpha1"
	mcpv1beta1 "github.com/kubernetes-sigs/mcp-lifecycle-operator/api/v1beta1"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/controller"
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/controller/providers"
	kuadrantapi "github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/controller/providers/kuadrant/api"
	webhookpolicy "github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/webhook"

	// Gateway integration providers register themselves via init().
	// Add new providers here as blank imports.
	// The httproute provider is imported by name (not blank) so its opt-in
	// gateway-namespace allowlist can be configured from startup flags.
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/controller/providers/httproute"
	// The kuadrant provider is imported by name (not blank) so its opt-in
	// extension-namespace allowlist can be configured from startup flags.
	"github.com/kubernetes-sigs/mcp-lifecycle-operator/internal/controller/providers/kuadrant"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(mcpv1alpha1.AddToScheme(scheme))
	utilruntime.Must(mcpv1.AddToScheme(scheme))
	utilruntime.Must(mcpv1beta1.AddToScheme(scheme))
	utilruntime.Must(gatewayv1.Install(scheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))
	utilruntime.Must(kuadrantapi.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var loggingConfigMapName string
	var loggingConfigMapNamespace string
	var loggingConfigMapKey string
	var enableWebhook bool
	var imageAllowlist string
	var requireImageDigest bool
	var maxStorageMounts int
	var requiredLabels string
	var disallowPrivilegedSecurityContext bool
	var networkPolicyDefaultPosture string
	var httprouteAllowedGatewayNamespaces string
	var kuadrantAllowedExtensionNamespaces string
	var clusterDomain string
	var dispatcherImage string
	var runnerImage string
	var codeModeNamespace, dispatcherServiceAccount, dispatcherTLSSecret string
	var openShellConfigSecret string
	var openShellSandboxNamespace string
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	flag.StringVar(&loggingConfigMapName, "logging-configmap-name", defaultLoggingConfigMapName,
		"Name of the ConfigMap to watch for runtime log level changes. Set to empty to disable.")
	flag.StringVar(&loggingConfigMapNamespace, "logging-configmap-namespace", "",
		"Namespace of the logging ConfigMap. Defaults to the operator pod namespace.")
	flag.StringVar(&loggingConfigMapKey, "logging-configmap-key", defaultLoggingConfigMapKey,
		"Key in the logging ConfigMap that holds the log level.")
	flag.BoolVar(&enableWebhook, "enable-webhook", false,
		"If set, the validating admission webhook for MCPServer is registered. "+
			"Requires TLS certificates to be available (e.g. via cert-manager).")
	flag.StringVar(&imageAllowlist, "image-allowlist", "",
		"Comma-separated list of allowed image registry prefixes for MCPServer validation webhook. "+
			"Falls back to IMAGE_ALLOWLIST env var if not set. Empty means no restriction.")
	flag.BoolVar(&requireImageDigest, "require-image-digest", false,
		"If set, the validation webhook rejects MCPServer images that do not use digest references (@sha256:...). "+
			"Falls back to REQUIRE_IMAGE_DIGEST env var if not set.")
	flag.IntVar(&maxStorageMounts, "max-storage-mounts", -1,
		"Maximum number of storage mounts allowed per MCPServer. "+
			"Falls back to MAX_STORAGE_MOUNTS env var if not set. -1 means no limit.")
	flag.StringVar(&requiredLabels, "required-labels", "",
		"Comma-separated list of labels that must be present on MCPServer resources. "+
			"Falls back to REQUIRED_LABELS env var if not set. Empty means no requirement.")
	flag.BoolVar(&disallowPrivilegedSecurityContext, "disallow-privileged-security-context", true,
		"If set (the default), the validation webhook rejects MCPServer pod/container security contexts that "+
			"request privileged, allowPrivilegeEscalation, runAsNonRoot=false, runAsUser=0, or privileged "+
			"capabilities. This guardrail is on by default (secure-by-default) and only applies when the webhook "+
			"is enabled (--enable-webhook). Opt out for the rare legitimate privileged MCP server with "+
			"--disallow-privileged-security-context=false. Falls back to the DISALLOW_PRIVILEGED_SECURITY_CONTEXT "+
			"env var (true/false) only when this flag is not explicitly provided.")
	flag.StringVar(&networkPolicyDefaultPosture, "network-policy-default-posture", "open",
		"Default NetworkPolicy posture applied to a managed workload when a network dimension is left "+
			"unconfigured. \"open\" keeps the historical default; \"restricted\" denies unconfigured ingress by "+
			"default. Under \"restricted\", set Spec.Network.IngressFrom to include peers matching the operator "+
			"pods and each required gateway source; otherwise an enforcing CNI blocks the operator handshake and "+
			"gateway traffic, so the server never becomes Verified and status.address/ServerReady are not "+
			"published. Unconfigured egress is left unmanaged. Explicit Spec.Network values are always honored.")
	flag.StringVar(&httprouteAllowedGatewayNamespaces, "httproute-allowed-gateway-namespaces", "",
		"Comma-separated allowlist of namespaces the httproute gateway provider may attach an HTTPRoute to. "+
			"The gateway namespace and name are supplied by a tenant-controlled ConfigMap and used verbatim as "+
			"the HTTPRoute ParentRef, so restricting it prevents a tenant from attaching the route to another "+
			"tenant's Gateway. Falls back to HTTPROUTE_ALLOWED_GATEWAY_NAMESPACES env var if not set. "+
			"Empty means no restriction (any namespace named in a binding's ConfigMap is trusted).")
	flag.StringVar(&kuadrantAllowedExtensionNamespaces, "kuadrant-allowed-extension-namespaces", "",
		"Comma-separated allowlist of namespaces the kuadrant gateway provider may read MCPGatewayExtension "+
			"routing config from. The extension namespace is supplied by a tenant-controlled ConfigMap, so "+
			"restricting it prevents routing config from being read out of an attacker-planted namespace. "+
			"Falls back to KUADRANT_ALLOWED_EXTENSION_NAMESPACES env var if not set. "+
			"Empty means no restriction (any namespace named in a binding's ConfigMap is trusted).")
	flag.StringVar(&clusterDomain, "cluster-domain", controller.DefaultClusterDomain,
		"Kubernetes DNS cluster domain used for MCP Service handshakes and status addresses; must be a DNS subdomain.")
	flag.StringVar(&dispatcherImage, "dispatcher-image", os.Getenv("DISPATCHER_IMAGE"),
		"Image for the code-mode execute_code dispatcher the MCPToolset controller deploys. "+
			"Falls back to the DISPATCHER_IMAGE env var. Required to reconcile MCPToolsets.")
	flag.StringVar(&runnerImage, "runner-image", os.Getenv("RUNNER_IMAGE"),
		"Image for the code-mode runner that OpenShell starts for each execution (make docker-build-runner). "+
			"Falls back to the RUNNER_IMAGE env var. Required to deploy MCPToolset dispatchers.")
	flag.StringVar(&codeModeNamespace, "code-mode-namespace", os.Getenv("CODE_MODE_NAMESPACE"),
		"Namespace the code-mode dispatchers of all MCPToolsets run in. Tenants must not have access to it, "+
			"because the dispatchers mount the OpenShell gateway identity there. Falls back to the "+
			"CODE_MODE_NAMESPACE env var, then to the operator pod namespace. Delete existing MCPToolsets "+
			"and wait for dispatcher cleanup before changing this namespace.")
	flag.StringVar(&dispatcherServiceAccount, "code-mode-dispatcher-service-account", os.Getenv("CODE_MODE_DISPATCHER_SERVICE_ACCOUNT"),
		"ServiceAccount in the Code Mode namespace that can create Kubernetes TokenReviews and SubjectAccessReviews. Required for dispatchers.")
	flag.StringVar(&dispatcherTLSSecret, "code-mode-dispatcher-tls-secret", os.Getenv("CODE_MODE_DISPATCHER_TLS_SECRET"),
		"TLS Secret in the Code Mode namespace with a certificate for dispatcher Service DNS names. Required for dispatchers.")
	flag.StringVar(&openShellConfigSecret, "openshell-config-secret", os.Getenv("OPENSHELL_CONFIG_SECRET"),
		"Name of the Secret in the code-mode namespace with the OpenShell gateway settings (keys address, "+
			"ca.crt, tls.crt, tls.key, and optional workspace). Falls back to the OPENSHELL_CONFIG_SECRET env var. "+
			"MCPToolsets report Ready=False with reason OpenShellConfigMissing while it is unset or missing.")
	flag.StringVar(&openShellSandboxNamespace, "openshell-sandbox-namespace", controller.DefaultOpenShellSandboxNamespace,
		"Namespace the OpenShell Kubernetes driver creates sandbox pods in. Under the restricted NetworkPolicy "+
			"posture, MCPServers referenced by an MCPToolset admit ingress from this namespace.")

	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	atomicLevel := extractAtomicLevel(&opts)
	opts.Level = &atomicLevel
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	clusterDomain, err := parseClusterDomain(clusterDomain)
	if err != nil {
		setupLog.Error(err, "invalid --cluster-domain value")
		os.Exit(1)
	}

	defaultPosture, err := controller.ParseDefaultPosture(networkPolicyDefaultPosture)
	if err != nil {
		setupLog.Error(err, "invalid --network-policy-default-posture value")
		os.Exit(1)
	}
	setupLog.Info("NetworkPolicy default posture configured", "posture", defaultPosture)
	if codeModeNamespace == "" {
		codeModeNamespace = detectOperatorNamespace()
	}
	for flagName, value := range map[string]string{
		"code-mode-namespace":         codeModeNamespace,
		"openshell-sandbox-namespace": openShellSandboxNamespace,
	} {
		if errs := validation.IsDNS1123Label(value); value != "" && len(errs) > 0 {
			setupLog.Error(fmt.Errorf("%s", strings.Join(errs, "; ")), "invalid --"+flagName+" value")
			os.Exit(1)
		}
	}
	// logr exposes no Warn level, so this open-posture security advisory is
	// logged at Info with a "WARNING:" prefix so it stands out in the log,
	// making the historical open default visible at startup instead of silent.
	if advisory := openPostureStartupAdvisory(defaultPosture); advisory != "" {
		setupLog.Info(advisory)
	}

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	tlsCfg, err := parseTLSSettings()
	if err != nil {
		setupLog.Error(err, "invalid TLS configuration")
		os.Exit(1)
	}
	if tlsProfile := tlsCfg.tlsConfigFunc(); tlsProfile != nil {
		tlsOpts = append(tlsOpts, tlsProfile)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	// Metrics endpoint is enabled in 'config/default/kustomization.yaml'. The Metrics options configure the server.
	// More info:
	// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.23.1/pkg/metrics/server
	// - https://book.kubebuilder.io/reference/metrics.html
	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		// FilterProvider is used to protect the metrics endpoint with authn/authz.
		// These configurations ensure that only authorized users and service accounts
		// can access the metrics endpoint. The RBAC are configured in 'config/rbac/kustomization.yaml'. More info:
		// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.23.1/pkg/metrics/filters#WithAuthenticationAndAuthorization
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	// If the certificate is not specified, controller-runtime will automatically
	// generate self-signed certificates for the metrics server. While convenient for development and testing,
	// this setup is not recommended for production.
	//
	// TODO(user): If you enable certManager, uncomment the following lines:
	// - [METRICS-WITH-CERTS] at config/default/kustomization.yaml to generate and use certificates
	// managed by cert-manager for the metrics server.
	// - [PROMETHEUS-WITH-CERTS] at config/prometheus/kustomization.yaml for TLS certification.
	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	cacheOptions, err := controller.CacheOptions(codeModeNamespace)
	if err != nil {
		setupLog.Error(err, "unable to build cache options")
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		Cache:                  cacheOptions,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "bed7462b.x-k8s.io",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	// Parse the admission policy up front (when the webhook is enabled) so the
	// reconciler can report whether admission policies are actually enforced.
	var admissionPolicy *webhookpolicy.AdmissionPolicy
	if enableWebhook {
		// Detect whether the guardrail flag was explicitly provided so an explicit
		// --disallow-privileged-security-context=false can opt out while the env
		// var is still exported (flag wins over env). The guardrail defaults ON.
		disallowPrivilegedFlagSet := false
		flag.Visit(func(f *flag.Flag) {
			if f.Name == "disallow-privileged-security-context" {
				disallowPrivilegedFlagSet = true
			}
		})
		admissionPolicy = parseAdmissionFlags(imageAllowlist, requireImageDigest, maxStorageMounts, requiredLabels,
			disallowPrivilegedSecurityContext, disallowPrivilegedFlagSet)
	}

	reconciler := &controller.MCPServerReconciler{
		Client:                      mgr.GetClient(),
		Scheme:                      mgr.GetScheme(),
		Recorder:                    mgr.GetEventRecorder("mcpserver-controller"),
		APIReader:                   mgr.GetAPIReader(),
		ClusterDomain:               clusterDomain,
		TLSProfile:                  tlsCfg.tlsConfigFunc(),
		NetworkPolicyDefaultPosture: defaultPosture,
		// Operator identity for the restricted-posture self ingress peer, so the
		// MCP verification handshake can reach an operand that declares no ingress
		// source of its own. These are the controller Deployment's own
		// selector.matchLabels (config/manager/manager.yaml): Kubernetes forbids
		// mutating a Deployment selector after creation, so the operator pod is
		// guaranteed to carry them. The podSelector matches on a label subset, so
		// extra labels added by a deployment overlay keep the match valid.
		OperatorNamespace: detectOperatorNamespace(),
		OperatorPodLabels: map[string]string{
			"control-plane":          "controller-manager",
			"app.kubernetes.io/name": "mcp-lifecycle-operator",
		},
		WebhookEnabled:        enableWebhook,
		AdmissionPolicyActive: enableWebhook && admissionPolicy.HasActiveRules(),
		CodeMode: controller.CodeModeNetworkConfig{
			Enabled:                   openShellConfigSecret != "" && codeModeNamespace != "",
			DispatcherNamespace:       codeModeNamespace,
			OpenShellSandboxNamespace: openShellSandboxNamespace,
		},
	}
	if defaultPosture == controller.PostureRestricted && reconciler.OperatorNamespace == "" {
		setupLog.Info("Restricted NetworkPolicy posture is set but the operator namespace could not be " +
			"determined; operator verification traffic to operands without an explicit ingress source will " +
			"be blocked and they may never become Ready")
	}
	if strings.EqualFold(os.Getenv("PROPAGATE_TLS_ENV_VARS"), "true") {
		reconciler.TLSEnvVars = tlsCfg.envVars()
		setupLog.Info("Propagating TLS environment variables to MCP server containers",
			"count", len(reconciler.TLSEnvVars))
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "MCPServer")
		os.Exit(1)
	}
	httprouteFlagSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "httproute-allowed-gateway-namespaces" {
			httprouteFlagSet = true
		}
	})
	if err := configureHTTPRouteProvider(httprouteAllowedGatewayNamespaces, httprouteFlagSet); err != nil {
		setupLog.Error(err, "invalid --httproute-allowed-gateway-namespaces value")
		os.Exit(1)
	}
	// Detect whether the allowlist flag was explicitly provided on the command
	// line so an explicit --kuadrant-allowed-extension-namespaces="" can disable
	// the control while the env var is still exported (flag wins over env).
	kuadrantFlagSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "kuadrant-allowed-extension-namespaces" {
			kuadrantFlagSet = true
		}
	})
	if err := configureKuadrantProvider(kuadrantAllowedExtensionNamespaces, kuadrantFlagSet); err != nil {
		setupLog.Error(err, "invalid --kuadrant-allowed-extension-namespaces value")
		os.Exit(1)
	}
	if err := providers.SetupAll(mgr); err != nil {
		setupLog.Error(err, "unable to set up gateway providers")
		os.Exit(1)
	}
	if err := (&controller.MCPToolsetReconciler{
		Recorder:                    mgr.GetEventRecorder("mcptoolset-controller"),
		Client:                      mgr.GetClient(),
		APIReader:                   mgr.GetAPIReader(),
		Scheme:                      mgr.GetScheme(),
		DispatcherImage:             dispatcherImage,
		RunnerImage:                 runnerImage,
		DispatcherNamespace:         codeModeNamespace,
		DispatcherServiceAccount:    dispatcherServiceAccount,
		DispatcherTLSSecret:         dispatcherTLSSecret,
		OpenShellConfigSecret:       openShellConfigSecret,
		NetworkPolicyDefaultPosture: defaultPosture,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "MCPToolset")
		os.Exit(1)
	}
	var v1Validator *mcpv1.MCPServerCustomValidator
	if enableWebhook {
		v1Validator = &mcpv1.MCPServerCustomValidator{Policy: admissionPolicy, Reader: mgr.GetAPIReader()}
		// Upgrade compatibility: keep the old endpoint until the v1 webhook rollout
		// is complete. Then remove this block and api/v1alpha1/mcpserver_webhook*.go
		// once supported upgrade paths no longer require the alpha endpoint.
		if err := mcpv1alpha1.SetupWebhookWithManager(mgr, admissionPolicy); err != nil {
			setupLog.Error(err, "unable to create compatibility webhook", "webhook", "MCPServer v1alpha1")
			os.Exit(1)
		}
		if !admissionPolicy.HasActiveRules() {
			// The webhook is registered but no admission rules are configured, so it
			// admits every spec unvalidated. Warn once at startup so this is not a
			// silent gap; also surfaced per MCPServer via PolicyEnforced=False.
			setupLog.Info("WARNING: validating admission webhook is enabled but no admission rules are " +
				"configured; MCPServer specs are admitted without validation. Configure an image allowlist, " +
				"digest pinning, storage-mount or securityContext policy to enforce admission.")
		}
	} else {
		// The validating admission webhook is opt-in. With it disabled the image
		// allowlist, digest pinning, storage-mount and securityContext admission
		// policies are NOT enforced and MCPServer specs are admitted unvalidated.
		// Warn once at startup so this is not a silent gap; the same state is also
		// surfaced per MCPServer via the PolicyEnforced=False status condition.
		setupLog.Info("WARNING: validating admission webhook is disabled (--enable-webhook=false); " +
			"image allowlist, digest pinning, storage-mount and securityContext admission policies are " +
			"NOT enforced. Enable the webhook in production to validate MCPServer specs.")
	}
	if err := (&mcpv1.MCPServer{}).SetupWebhookWithManager(mgr, v1Validator); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "MCPServer")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("webhook", webhookServer.StartedChecker()); err != nil {
		setupLog.Error(err, "unable to set up webhook ready check")
		os.Exit(1)
	}

	loggingNamespace := resolveLoggingNamespace(loggingConfigMapNamespace)
	if err := setupLogLevelFromConfigMap(mgr, atomicLevel, loggingNamespace, loggingConfigMapName, loggingConfigMapKey); err != nil {
		setupLog.Error(err, "unable to set up runtime log level sync")
		os.Exit(1)
	}

	// No-op in the production binary; only the coverage build (-tags e2ecoverage)
	// registers a real Runnable. See cmd/coverage.go / cmd/coverage_noop.go and #177.
	startCoverageFlushing(mgr)

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// openPostureStartupAdvisory returns the startup advisory to log when the
// operator runs with the open (default) NetworkPolicy posture. Under that
// posture an MCPServer that leaves spec.network.ingressFrom unset is reachable
// from any pod in any namespace, which permits lateral movement on a
// multi-tenant cluster. It returns the empty string for any non-open posture so
// the caller logs nothing. logr has no Warn level, so the message carries a
// "WARNING:" prefix and the caller logs it via Info.
func openPostureStartupAdvisory(posture controller.NetworkPolicyDefaultPosture) string {
	if posture != controller.PostureOpen {
		return ""
	}
	return "WARNING: NetworkPolicy default posture is \"open\": managed MCP servers that leave " +
		"spec.network.ingressFrom unset are reachable from any pod in any namespace, which permits " +
		"lateral movement on a multi-tenant cluster. Set spec.network.ingressFrom per server, or start " +
		"the operator with --network-policy-default-posture=restricted, to limit ingress. Each server " +
		"reports its effective posture in the NetworkPolicyRestricted status condition."
}

// configureHTTPRouteProvider resolves the trusted gateway-namespace allowlist
// from the flag (with env fallback) and applies it to the httproute provider
// before the providers are set up. flagSet reports whether the flag was explicitly
// provided so an explicit value (even "") wins over the env var. Invalid entries
// are dropped with a warning so a typo (or an uppercase value that can never match
// a lowercase namespace) is visible at startup. It fails closed: a non-empty
// configuration that yields no valid entries returns an error (the caller treats
// it as fatal) instead of silently reverting to the unrestricted default. When the
// allowlist is empty the control is off and gateway-namespace is unrestricted; a
// single startup advisory is logged so operators know the opt-in guardrail is
// available.
func configureHTTPRouteProvider(allowedGatewayNamespaces string, flagSet bool) error {
	allowed, invalid, err := httproute.ResolveAllowedGatewayNamespaces(allowedGatewayNamespaces, flagSet)
	if err != nil {
		return err
	}
	for _, ns := range invalid {
		setupLog.Info("Ignoring invalid entry in httproute gateway-namespace allowlist; "+
			"entries must be valid RFC 1123 namespace names", "entry", ns)
	}
	httproute.SetAllowedGatewayNamespaces(allowed)
	if len(allowed) > 0 {
		setupLog.Info("HTTPRoute provider gateway-namespace allowlist configured",
			"allowedGatewayNamespaces", allowed)
	} else {
		setupLog.Info("HTTPRoute provider gateway-namespace is unrestricted; set " +
			"--httproute-allowed-gateway-namespaces to limit which namespaces an HTTPRoute may attach to")
	}
	return nil
}

// configureKuadrantProvider resolves the trusted extension-namespace allowlist
// from the flag (with env fallback) and applies it to the kuadrant provider
// before the providers are set up. flagSet reports whether the flag was explicitly
// provided so an explicit value (even "") wins over the env var. Invalid entries
// are dropped with a warning so a typo (or an uppercase value that can never match
// a lowercase namespace) is visible at startup. It fails closed: a non-empty
// configuration that yields no valid entries returns an error (the caller treats
// it as fatal) instead of silently reverting to the unrestricted default. When the
// allowlist is empty the control is off and extension-namespace is unrestricted; a
// single startup advisory is logged so operators know the opt-in guardrail is
// available.
func configureKuadrantProvider(allowedExtensionNamespaces string, flagSet bool) error {
	allowed, invalid, err := kuadrant.ResolveAllowedExtensionNamespaces(allowedExtensionNamespaces, flagSet)
	if err != nil {
		return err
	}
	for _, ns := range invalid {
		setupLog.Info("Ignoring invalid entry in kuadrant extension-namespace allowlist; "+
			"entries must be valid RFC 1123 namespace names", "entry", ns)
	}
	kuadrant.SetAllowedExtensionNamespaces(allowed)
	if len(allowed) > 0 {
		setupLog.Info("Kuadrant provider extension-namespace allowlist configured",
			"allowedExtensionNamespaces", allowed)
	} else {
		setupLog.Info("Kuadrant provider extension-namespace is unrestricted; set " +
			"--kuadrant-allowed-extension-namespaces to limit which namespaces MCPGatewayExtension " +
			"routing config may be read from")
	}
	return nil
}

func parseAdmissionFlags(imageAllowlist string, requireImageDigest bool, maxStorageMounts int, requiredLabels string, disallowPrivilegedSecurityContext, disallowPrivilegedSecurityContextSet bool) *webhookpolicy.AdmissionPolicy {
	policy := webhookpolicy.ParseAdmissionPolicy(setupLog, webhookpolicy.PolicyFlags{
		ImageAllowlist:                       imageAllowlist,
		RequireImageDigest:                   requireImageDigest,
		MaxStorageMounts:                     maxStorageMounts,
		RequiredLabels:                       requiredLabels,
		DisallowPrivilegedSecurityContext:    disallowPrivilegedSecurityContext,
		DisallowPrivilegedSecurityContextSet: disallowPrivilegedSecurityContextSet,
	})
	if policy.HasActiveRules() {
		setupLog.Info("Admission webhook policy configured",
			"imageAllowlist", policy.ImageAllowlist,
			"requireImageDigest", policy.RequireImageDigest,
			"maxStorageMounts", policy.MaxStorageMounts,
			"requiredLabels", policy.RequiredLabels,
			"disallowPrivilegedSecurityContext", policy.DisallowPrivilegedSecurityContext)
	}
	return policy
}
