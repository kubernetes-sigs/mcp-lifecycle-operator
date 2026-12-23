# Generated from kubebuilder template:
# https://github.com/kubernetes-sigs/kubebuilder/blob/v4.11.1/pkg/plugins/golang/v4/scaffolds/internal/templates/makefile.go

# IMAGE_TAG_BASE defines the namespace and part of the image name for remote images.
IMAGE_TAG_BASE ?= mcp-lifecycle-operator

# IMAGE_TAG defines the tag for the image.
IMAGE_TAG ?= latest

# GIT_IMAGE_TAG is a date-and-commit based tag for CI/release builds.
GIT_IMAGE_TAG = v$(shell date +%Y%m%d)-$(shell git describe --always --dirty)

# Image URL to use all building/pushing image targets
IMG ?= $(IMAGE_TAG_BASE):$(IMAGE_TAG)

# Code-mode data-plane images (dispatcher and runner). They are built from the
# same module as the manager but shipped as separate images, so executions
# never run through the operator.
DISPATCHER_IMG ?= $(IMAGE_TAG_BASE)-execute-code:$(IMAGE_TAG)
RUNNER_IMG ?= $(IMAGE_TAG_BASE)-runner:$(IMAGE_TAG)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# KUSTOMIZE_DEFAULT_DIR is the kustomize directory used by build-installer,
# deploy and undeploy. Override to use a different overlay.
KUSTOMIZE_DEFAULT_DIR ?= config/default

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt" applyconfiguration:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

# Coverage profile written by `make test` (same default as kubebuilder scaffold).
COVER_PROFILE ?= cover.out
# Second profile from the e2ecoverage-tagged ./cmd run. cmd/coverage.go (the real
# coverage-flushing logic) is only compiled under that tag, so the default untagged
# run cannot cover it. Uploaded to Codecov alongside COVER_PROFILE so that logic is
# reflected without hiding the production (untagged) build from CI. See #177.
COVER_PROFILE_E2ECOVERAGE ?= cover-e2ecoverage.out
# Human-readable reports (not used by CI; see kubernetes-sigs/cluster-api `test-cover` pattern).
COVER_OUTPUT_DIR ?= out

# E2E code coverage (see #177). The coverage image is a `go build -cover` build of
# the manager on a busybox base (so `kubectl cp` can extract data), deployed via
# the config/coverage overlay. GOCOVERDIR is the local directory the raw coverage
# data (covmeta*/covcounters*) is copied into before it is converted to a Go
# coverage profile (E2E_COVER_PROFILE) that Codecov and `go tool cover` understand.
COVERAGE_IMG ?= example.com/mcp-lifecycle-operator:e2e-cover
GOCOVERDIR ?= $(COVER_OUTPUT_DIR)/e2e-gocoverdir
E2E_COVER_PROFILE ?= $(COVER_OUTPUT_DIR)/e2e-coverage.out
E2E_NAMESPACE ?= mcp-lifecycle-operator-system

KUADRANT_TEST_CRD_DIR := internal/controller/providers/kuadrant/testdata

.PHONY: kuadrant-test-crds
kuadrant-test-crds: kustomize ## Download Kuadrant CRDs for unit tests.
	$(KUSTOMIZE) build 'https://github.com/Kuadrant/mcp-gateway/config/crd?ref=$(MCP_GATEWAY_VERSION)' \
		-o $(KUADRANT_TEST_CRD_DIR)/

.PHONY: test
# The main run is untagged, so it exercises the production build - including the
# cmd/coverage_noop.go stub that actually ships. A second run, tag-scoped and
# -run filtered to the coverage tests, then covers cmd/coverage.go (the real
# coverage-flushing logic, compiled only under the e2ecoverage tag) without
# re-running the untagged ./cmd tests (loglevel, tlsconfig, envtest, ...) that
# the first run already covered; both profiles are uploaded to Codecov. See #177.
test: manifests generate fmt vet setup-envtest kuadrant-test-crds ## Run tests.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" \
		go test $$(go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' ./...) -coverprofile $(COVER_PROFILE)
	go test -tags e2ecoverage -run 'Coverage|Flusher' ./cmd/... -coverprofile $(COVER_PROFILE_E2ECOVERAGE)

.PHONY: test-cover
test-cover: test ## Run unit tests and write text + HTML coverage reports under out/ (informational).
	mkdir -p $(COVER_OUTPUT_DIR)
	go tool cover -func=$(COVER_PROFILE) -o $(COVER_OUTPUT_DIR)/coverage.txt
	go tool cover -html=$(COVER_PROFILE) -o $(COVER_OUTPUT_DIR)/coverage.html
	@echo "Wrote $(COVER_OUTPUT_DIR)/coverage.html and $(COVER_OUTPUT_DIR)/coverage.txt"

.PHONY: cover-func
cover-func: ## Print per-function coverage to stdout (requires cover.out; run make test first).
	@test -f $(COVER_PROFILE) || { echo "missing $(COVER_PROFILE); run make test first" >&2; exit 1; }
	go tool cover -func=$(COVER_PROFILE)

.PHONY: cover-html
cover-html: ## Open HTML coverage in a browser (requires cover.out; run make test first).
	@test -f $(COVER_PROFILE) || { echo "missing $(COVER_PROFILE); run make test first" >&2; exit 1; }
	go tool cover -html=$(COVER_PROFILE)

.PHONY: cover-clean
cover-clean: ## Remove cover.out and out/coverage.{txt,html} from test-cover.
	rm -f $(COVER_PROFILE) $(COVER_PROFILE_E2ECOVERAGE) $(COVER_OUTPUT_DIR)/coverage.txt $(COVER_OUTPUT_DIR)/coverage.html

KIND_CLUSTER ?= mcp-lifecycle-operator-test-e2e
UPGRADE_KIND_CLUSTER ?= mcp-lifecycle-operator-upgrade
UPGRADE_KUBECONFIG ?= $(LOCALBIN)/upgrade.kubeconfig
CERT_MANAGER_VERSION ?= v1.17.2
ENVOY_GATEWAY_VERSION ?= v1.9.0
ISTIO_VERSION ?= 1.31.0
GATEWAY_API_VERSION ?= v1.6.2
MCP_GATEWAY_VERSION ?= v1.0.1
CLOUD_PROVIDER_KIND_VERSION ?= v0.11.1

.PHONY: deploy-certmanager
deploy-certmanager: ## Install cert-manager in the cluster (required for conversion webhooks).
	$(KUBECTL) apply -f https://github.com/cert-manager/cert-manager/releases/download/$(CERT_MANAGER_VERSION)/cert-manager.yaml
	$(KUBECTL) wait --for=condition=Available deployment --all -n cert-manager --timeout=120s

.PHONY: migrate-storage
migrate-storage: ## Rewrite stored MCPServer objects to the v1 storage version (requires a cluster storage-version-migrator).
	$(KUBECTL) apply -k config/storage-migration
	@echo "Applied StorageVersionMigration 'mcpservers-v1' (accepted, not yet complete)."
	@echo "Migration is complete only once status.conditions reports Succeeded=True."
	@echo "Check status: $(KUBECTL) get storageversionmigration.migration.k8s.io mcpservers-v1 -o yaml"
	@echo "When Succeeded, the migrator has rewritten stored objects, but the CRD"
	@echo "status.storedVersions may still list v1alpha1 and v1beta1 - see the docs:"
	@echo "  site-src/operating/storage-version-migration.md (Pruning old stored versions)"
	@echo "This object is one-shot: to retry after a Failed result, first run"
	@echo "  $(KUBECTL) delete storageversionmigration.migration.k8s.io mcpservers-v1"
	@echo "then re-run 'make migrate-storage' (re-applying alone will not re-trigger)."

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)"*) \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation."; \
			$(KIND) export kubeconfig --name $(KIND_CLUSTER) ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) ;; \
	esac

# E2E_NETWORK_POLICY_POSTURE selects the operand NetworkPolicy default posture for
# e2e: "open" (historical default, allow-all ingress on the server port) or
# "restricted" (least-privilege, deny-by-default with derived ingress peers). It
# picks the deploy overlay (and therefore the manager's
# --network-policy-default-posture flag). It is exported so it ALSO acts as an
# OPTIONAL override for the Go tests. The default is intentionally EMPTY, not
# "open": an empty exported value leaves the tests on their auto-detect path (they
# read the posture from the live operator), so `make deploy-test-e2e
# E2E_NETWORK_POLICY_POSTURE=restricted` followed by a plain `make test-e2e` still
# asserts restricted. Set it explicitly only to force a specific assertion; the
# paired *-restricted targets do that for our CI, which deploys each mode too.
E2E_NETWORK_POLICY_POSTURE ?=
export E2E_NETWORK_POLICY_POSTURE
ifeq ($(E2E_NETWORK_POLICY_POSTURE),restricted)
E2E_DEPLOY_DIR := config/e2e-restricted
else ifeq ($(filter-out open,$(E2E_NETWORK_POLICY_POSTURE)),)
# empty (default, deploy open + auto-detect) or an explicit "open"
E2E_DEPLOY_DIR := config/default
else
$(error E2E_NETWORK_POLICY_POSTURE must be 'open' or 'restricted', got '$(E2E_NETWORK_POLICY_POSTURE)')
endif

.PHONY: deploy-test-e2e
deploy-test-e2e: setup-test-e2e deploy-certmanager manifests generate ## Build and deploy the operator to the Kind cluster for e2e tests (set E2E_NETWORK_POLICY_POSTURE=open|restricted; default open).
	$(MAKE) docker-build IMG=example.com/mcp-lifecycle-operator:e2e
	$(KIND) load docker-image example.com/mcp-lifecycle-operator:e2e --name $(KIND_CLUSTER)
	$(MAKE) install IMG=example.com/mcp-lifecycle-operator:e2e
	$(MAKE) deploy KUSTOMIZE_DEFAULT_DIR=$(E2E_DEPLOY_DIR) IMG=example.com/mcp-lifecycle-operator:e2e
	$(KUBECTL) rollout status deployment/mcp-lifecycle-operator-controller-manager -n mcp-lifecycle-operator-system --timeout=120s

GATEWAY_PROVIDER ?= httproute

.PHONY: deploy-cloud-provider-kind
deploy-cloud-provider-kind: cloud-provider-kind ## Start cloud-provider-kind for LoadBalancer support on KinD.
	@if [ -f /tmp/cloud-provider-kind.pid ] && \
		PID=$$(cat /tmp/cloud-provider-kind.pid) && \
		kill -0 "$$PID" 2>/dev/null && \
		ps -p "$$PID" -o args= 2>/dev/null | grep -q cloud-provider-kind; then \
		echo "cloud-provider-kind is already running (PID: $$PID). Skipping."; \
	else \
		echo "Starting cloud-provider-kind (gateway-channel=disabled)..." ;\
		nohup "$(CLOUD_PROVIDER_KIND)" --gateway-channel disabled > /tmp/cloud-provider-kind.log 2>&1 & \
		echo "$$!" > /tmp/cloud-provider-kind.pid ;\
		disown 2>/dev/null || true ;\
		echo "cloud-provider-kind started (PID: $$!)"; \
		sleep 3; \
	fi

.PHONY: stop-cloud-provider-kind
stop-cloud-provider-kind: ## Stop cloud-provider-kind if running.
	@if [ -f /tmp/cloud-provider-kind.pid ]; then \
		PID=$$(cat /tmp/cloud-provider-kind.pid) ;\
		if kill -0 "$$PID" 2>/dev/null; then \
			echo "Stopping cloud-provider-kind (PID: $$PID)..." ;\
			kill "$$PID" 2>/dev/null || true ;\
		fi ;\
		rm -f /tmp/cloud-provider-kind.pid ;\
	fi

.PHONY: test-e2e
test-e2e: ## Run the e2e tests (requires operator already deployed, see deploy-test-e2e).
	go test -tags=e2e ./test/e2e/ -count=1 -timeout 1h

.PHONY: setup-test-upgrade
setup-test-upgrade test-upgrade: export KIND_EXPERIMENTAL_PROVIDER := $(or $(KIND_EXPERIMENTAL_PROVIDER),$(if $(filter environment% command%,$(origin CONTAINER_TOOL)),$(filter docker podman nerdctl,$(CONTAINER_TOOL))))
setup-test-upgrade: ## Create a fresh dedicated Kind cluster with an isolated kubeconfig for upgrade tests.
	@command -v $(KIND) >/dev/null 2>&1 || { echo "Kind is not installed."; exit 1; }
	@clusters="$$($(KIND) get clusters)"; \
	if printf '%s\n' "$$clusters" | grep -Fxq '$(UPGRADE_KIND_CLUSTER)'; then \
		echo "Upgrade tests require a fresh cluster. Remove '$(UPGRADE_KIND_CLUSTER)' or choose another UPGRADE_KIND_CLUSTER."; \
		exit 1; \
	fi
	@mkdir -p "$(dir $(abspath $(UPGRADE_KUBECONFIG)))"
	$(KIND) create cluster --name $(UPGRADE_KIND_CLUSTER) --kubeconfig "$(abspath $(UPGRADE_KUBECONFIG))"

.PHONY: test-upgrade
test-upgrade: setup-test-upgrade ## Run the opt-in disruptive upgrade suite against a fresh dedicated Kind cluster.
	KUBECONFIG="$(abspath $(UPGRADE_KUBECONFIG))" $(MAKE) deploy-certmanager KUBECTL='$(KUBECTL) --context=kind-$(UPGRADE_KIND_CLUSTER)'
	KUBECONFIG="$(abspath $(UPGRADE_KUBECONFIG))" KIND_CLUSTER=$(UPGRADE_KIND_CLUSTER) go test -tags=e2e ./test/e2e/upgrade/ -count=1 -parallel=8 -timeout 1h -profile=upgrade

.PHONY: test-e2e-networkpolicy
test-e2e-networkpolicy: ## Run only the NetworkPolicy e2e tests (honors E2E_NETWORK_POLICY_POSTURE; requires a matching deploy).
	go test -tags=e2e ./test/e2e/ -run 'TestNetworkPolicy' -count=1 -timeout 1h

.PHONY: deploy-test-e2e-restricted
deploy-test-e2e-restricted: ## Deploy the operator with the restricted NetworkPolicy posture for e2e.
	$(MAKE) deploy-test-e2e E2E_NETWORK_POLICY_POSTURE=restricted

# The restricted run is scoped to the TestNetworkPolicy* tests on purpose: it
# covers the default posture the product ships with. It deliberately does not run
# the MCP handshake/proxy suite (TestMCPHandshake), whose restricted-posture
# behavior is a separate, deferred design decision.
.PHONY: test-e2e-networkpolicy-restricted
test-e2e-networkpolicy-restricted: ## Run the NetworkPolicy e2e tests against a restricted-posture operator.
	$(MAKE) test-e2e-networkpolicy E2E_NETWORK_POLICY_POSTURE=restricted

.PHONY: deploy-test-e2e-cover
deploy-test-e2e-cover: setup-test-e2e deploy-certmanager manifests generate ## Build and deploy the coverage-instrumented operator to Kind for E2E code coverage (see #177).
	$(MAKE) docker-build-cover
	$(KIND) load docker-image $(COVERAGE_IMG) --name $(KIND_CLUSTER)
	$(MAKE) install
	$(MAKE) deploy KUSTOMIZE_DEFAULT_DIR=config/coverage IMG=$(COVERAGE_IMG)
	$(KUBECTL) rollout status deployment/mcp-lifecycle-operator-controller-manager -n $(E2E_NAMESPACE) --timeout=120s

.PHONY: test-e2e-cover
test-e2e-cover: ## Run the e2e tests then collect code coverage from the running operator (requires deploy-test-e2e-cover).
	$(MAKE) test-e2e
	$(MAKE) cover-collect-e2e

.PHONY: cover-collect-e2e
cover-collect-e2e: ## Copy Go coverage data out of the running operator pod and convert it to a profile (see #177).
	@rm -rf $(GOCOVERDIR) && mkdir -p $(GOCOVERDIR)
	@pod=$$($(KUBECTL) get pods -n $(E2E_NAMESPACE) -l control-plane=controller-manager --field-selector=status.phase=Running -o jsonpath='{.items[0].metadata.name}'); \
	if [ -z "$$pod" ]; then echo "no controller-manager pod found in $(E2E_NAMESPACE)" >&2; exit 1; fi; \
	echo "Collecting coverage from pod $$pod"; \
	$(KUBECTL) cp -n $(E2E_NAMESPACE) -c manager "$$pod:/coverage" "$(GOCOVERDIR)" || { echo "kubectl cp of /coverage from pod $$pod failed" >&2; exit 1; }; \
	counters=$$(find "$(GOCOVERDIR)" -name 'covcounters.*' -print -quit); \
	if [ -z "$$counters" ]; then echo "no Go coverage counters (covcounters.*) found under $(GOCOVERDIR); the operator may not have flushed yet (counters are written at startup and on an interval, and covdata needs them alongside covmeta.*)" >&2; exit 1; fi; \
	covdir=$$(dirname "$$counters"); \
	echo "Found coverage data in $$covdir"; \
	go tool covdata textfmt -i="$$covdir" -o $(E2E_COVER_PROFILE); \
	go tool covdata percent -i="$$covdir"
	@echo "Wrote E2E coverage profile to $(E2E_COVER_PROFILE)"

.PHONY: deploy-test-e2e-gateway
deploy-test-e2e-gateway: deploy-test-e2e deploy-cloud-provider-kind ## Deploy operator and cloud-provider-kind for gateway e2e tests.

.PHONY: test-e2e-gateway
test-e2e-gateway: ## Run gateway e2e tests for a specific provider (set GATEWAY_PROVIDER=httproute|kuadrant).
	go test -tags=e2e ./test/e2e/gateway/$(GATEWAY_PROVIDER)/... -count=1 -timeout 1h -profile gateway-$(GATEWAY_PROVIDER)

.PHONY: cleanup-test-e2e
cleanup-test-e2e: stop-cloud-provider-kind ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

GOVULNCHECK_VERSION ?= v1.3.0

.PHONY: govulncheck
govulncheck: ## Run govulncheck (https://go.dev/doc/security/vuln/) against the module.
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

.PHONY: verify
verify: manifests generate fmt ## Verify generated code and formatting are up-to-date.
	@if [ -n "$$(git status --porcelain)" ]; then \
		echo "ERROR: generated files are out of date. Run 'make manifests generate fmt' and commit the result."; \
		git status --porcelain; \
		git diff; \
		exit 1; \
	else \
		echo "Generated code and formatting are up-to-date."; \
	fi

.PHONY: verify-go-version
verify-go-version: ## Verify the Dockerfile's Go version is not older than go.mod requires.
	./hack/verify-go-version.sh

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	"$(GOLANGCI_LINT)" run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager ./cmd/

.PHONY: build-runner
build-runner: ## Build the Code Mode runner binary.
	go build -o bin/runner ./runner

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build --target production -t ${IMG} .

.PHONY: docker-build-debug
docker-build-debug: ## Build docker image with Delve for remote debugging.
	$(CONTAINER_TOOL) build --target debug -t ${IMG} .

.PHONY: docker-build-cover
docker-build-cover: ## Build a coverage-instrumented manager image for E2E code coverage (see #177).
	$(CONTAINER_TOOL) build --target coverage -t $(COVERAGE_IMG) .

.PHONY: docker-build-dispatcher
docker-build-dispatcher: ## Build the code-mode dispatcher (execute_code) image.
	$(CONTAINER_TOOL) build --target dispatcher -t $(DISPATCHER_IMG) .

.PHONY: docker-build-runner
docker-build-runner: ## Build the code-mode runner image that OpenShell starts for each execution.
	$(CONTAINER_TOOL) build --target runner -t $(RUNNER_IMG) .

.PHONY: docker-push-dispatcher
docker-push-dispatcher: ## Push the code-mode dispatcher (execute_code) image.
	$(CONTAINER_TOOL) push $(DISPATCHER_IMG)

.PHONY: docker-push-runner
docker-push-runner: ## Push the Code Mode runner image.
	$(CONTAINER_TOOL) push $(RUNNER_IMG)

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	- $(CONTAINER_TOOL) buildx create --name mcp-lifecycle-operator-builder
	$(CONTAINER_TOOL) buildx use mcp-lifecycle-operator-builder
	$(CONTAINER_TOOL) buildx build --push --target production --platform=$(PLATFORMS) --tag ${IMG} $(foreach tag,$(EXTRA_TAGS),-t $(IMAGE_TAG_BASE):$(tag)) .
	- $(CONTAINER_TOOL) buildx rm mcp-lifecycle-operator-builder

# Podman's --manifest appends to an existing local manifest list, so the
# podman branches remove the list first to keep a rerun from pushing stale
# entries.
.PHONY: docker-buildx-dispatcher
docker-buildx-dispatcher: ## Build and push the code-mode dispatcher (execute_code) image for multiple platforms.
ifeq ($(notdir $(CONTAINER_TOOL)),podman)
	-$(CONTAINER_TOOL) manifest rm $(DISPATCHER_IMG) >/dev/null 2>&1
	$(CONTAINER_TOOL) build --target dispatcher --platform=$(PLATFORMS) --manifest $(DISPATCHER_IMG) .
	$(CONTAINER_TOOL) manifest push --all $(DISPATCHER_IMG) docker://$(DISPATCHER_IMG)
else
	@builder=$$($(CONTAINER_TOOL) buildx create) && \
		trap '$(CONTAINER_TOOL) buildx rm "$$builder" >/dev/null' EXIT && \
		$(CONTAINER_TOOL) buildx build --builder "$$builder" --push --target dispatcher --platform=$(PLATFORMS) --tag $(DISPATCHER_IMG) .
endif

.PHONY: docker-buildx-runner
docker-buildx-runner: ## Build and push the Code Mode runner image for multiple platforms.
ifeq ($(notdir $(CONTAINER_TOOL)),podman)
	-$(CONTAINER_TOOL) manifest rm $(RUNNER_IMG) >/dev/null 2>&1
	$(CONTAINER_TOOL) build --target runner --platform=$(PLATFORMS) --manifest $(RUNNER_IMG) .
	$(CONTAINER_TOOL) manifest push --all $(RUNNER_IMG) docker://$(RUNNER_IMG)
else
	@builder=$$($(CONTAINER_TOOL) buildx create) && \
		trap '$(CONTAINER_TOOL) buildx rm "$$builder" >/dev/null' EXIT && \
		$(CONTAINER_TOOL) buildx build --builder "$$builder" --push --target runner --platform=$(PLATFORMS) --tag $(RUNNER_IMG) .
endif

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build $(KUSTOMIZE_DEFAULT_DIR) > dist/install.yaml

##@ Documentation

.PHONY: api-ref-docs
api-ref-docs: ## Generate API reference documentation
	./hack/mkdocs/generate.sh

.PHONY: build-docs
build-docs: api-ref-docs ## Build documentation site using Docker
	$(CONTAINER_TOOL) build -t mkdocs-builder -f hack/mkdocs/image/Dockerfile hack/mkdocs/image
	$(CONTAINER_TOOL) run --rm -v $(shell pwd):/work -w /work mkdocs-builder build

.PHONY: build-docs-netlify
build-docs-netlify: api-ref-docs ## Build documentation site locally (same as mkdocs build)
	pip3 install --user --break-system-packages -r hack/mkdocs/image/requirements.txt
	python3 -m mkdocs build

.PHONY: deploy-docs-main
deploy-docs-main: ## Deploy main-branch docs preview to gh-pages via mike
	./hack/mkdocs/deploy.sh main --title "main (preview)"

.PHONY: deploy-docs-release
deploy-docs-release: ## Deploy release docs to gh-pages (VERSION=v0.3.0); optional SOURCE_REF; ALLOW_DIRTY_DOCS_SOURCES=1 to override dirty tree guard
	@test -n "$(VERSION)" || (echo "VERSION is required, e.g. make deploy-docs-release VERSION=v0.3.0" && exit 1)
	./hack/mkdocs/prepare-version-sources.sh "$(VERSION)" "$(or $(SOURCE_REF),$(VERSION))"
	./hack/mkdocs/deploy.sh $(VERSION) latest --set-default

.PHONY: live-docs
live-docs: api-ref-docs ## Run live documentation server using Docker
	$(CONTAINER_TOOL) build -t mkdocs-builder -f hack/mkdocs/image/Dockerfile hack/mkdocs/image
	$(CONTAINER_TOOL) run --rm -it -v $(shell pwd):/work -w /work -p 3000:3000 mkdocs-builder serve --dev-addr=0.0.0.0:3000

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" apply --server-side --force-conflicts -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	$(call kustomize-set-image,$(KUSTOMIZE_DEFAULT_DIR),${IMG})

.PHONY: deploy-debug
deploy-debug: manifests kustomize ## Deploy controller with Delve for remote debugging.
	$(call kustomize-set-image,config/manager-debug,${IMG})

define kustomize-set-image
set -euo pipefail; \
dir=$$(mktemp -d); \
trap 'rm -rf "$$dir"' EXIT; \
ln -s $(CURDIR)/$(1) $$dir/base && \
printf 'resources:\n- base\n' > $$dir/kustomization.yaml && \
cd $$dir && "$(KUSTOMIZE)" edit set image controller=$(2) && \
"$(KUSTOMIZE)" build $$dir | "$(KUBECTL)" apply --server-side --force-conflicts -f -
endef

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build $(KUSTOMIZE_DEFAULT_DIR) | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
CLOUD_PROVIDER_KIND ?= $(LOCALBIN)/cloud-provider-kind

## Tool Versions
KUSTOMIZE_VERSION ?= v5.7.1
CONTROLLER_TOOLS_VERSION ?= v0.21.0

#ENVTEST_VERSION is the version of controller-runtime release branch to fetch the envtest setup script (i.e. release-0.20)
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?([0-9]+)\.([0-9]+).*/release-\1.\2/')

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.14.0

# GO_TOOLCHAIN is the toolchain declared in go.mod. Tools installed via
# go-install-tool are built with it so their bundled go/types can parse the
# project's Go version. Without this, 'go install' picks the minimum toolchain
# satisfying the tool's own go directive (e.g. go1.26.x for controller-tools),
# whose go/types cannot parse newer stdlib source and fails 'make generate'.
GO_TOOLCHAIN ?= $(shell awk '/^toolchain /{print $$2; exit}' go.mod)
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

.PHONY: cloud-provider-kind
cloud-provider-kind: $(CLOUD_PROVIDER_KIND) ## Download cloud-provider-kind locally if necessary.
$(CLOUD_PROVIDER_KIND): $(LOCALBIN)
	$(call go-install-tool,$(CLOUD_PROVIDER_KIND),sigs.k8s.io/cloud-provider-kind,$(CLOUD_PROVIDER_KIND_VERSION))

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" $(if $(GO_TOOLCHAIN),GOTOOLCHAIN=$(GO_TOOLCHAIN)) go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef
