//go:build e2e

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

package upgrade

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/klient/conf"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/features"

	"github.com/kubernetes-sigs/mcp-lifecycle-operator/test/framework/disruptive"
)

const (
	operatorNamespace           = "mcp-lifecycle-operator-system"
	operatorDeployment          = "mcp-lifecycle-operator-controller-manager"
	operatorContainer           = "manager"
	latestStableManifestTimeout = 30 * time.Second
)

type upstreamInstaller struct {
	cluster      string
	baseImage    string
	baseImageID  string
	upgradeImage string
	manifests    []byte
}

func newUpstreamInstaller(cluster string) *upstreamInstaller {
	return &upstreamInstaller{cluster: cluster}
}
func (i *upstreamInstaller) Base() disruptive.Operation {
	return func(string) features.Feature {
		return features.New("install latest stable operator").Assess("install and record base image", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			if err := i.installLatest(ctx, t, cfg, ""); err != nil {
				t.Fatal(err)
			}
			return ctx
		}).Feature()
	}
}

func (i *upstreamInstaller) Disrupt() disruptive.Operation {
	return func(string) features.Feature {
		return features.New("upgrade operator to current working tree").Assess("apply and verify actual image transition", func(ctx context.Context, t *testing.T, cfg *envconf.Config) context.Context {
			if err := i.upgradeCurrent(ctx, t, cfg, ""); err != nil {
				t.Fatal(err)
			}
			return ctx
		}).Feature()
	}
}

func (i *upstreamInstaller) installLatest(ctx context.Context, _ *testing.T, cfg *envconf.Config, _ string) error {
	manifest, err := latestStableManifest(ctx, http.DefaultClient)
	if err != nil {
		return err
	}
	if _, err := runCluster(ctx, cfg, i.cluster, "apply", "--server-side", "--force-conflicts", "-f", manifest); err != nil {
		return fmt.Errorf("install latest stable release: %w", err)
	}
	if _, err := runCluster(ctx, cfg, i.cluster, "rollout", "status", "deployment/"+operatorDeployment, "-n", operatorNamespace, "--timeout=5m"); err != nil {
		return fmt.Errorf("wait for base operator: %w", err)
	}
	dep, err := getDeployment(ctx, cfg)
	if err != nil {
		return err
	}
	i.baseImage, err = deploymentImage(dep)
	if err != nil {
		return err
	}
	i.baseImageID, err = deploymentImageID(ctx, cfg, dep)
	if err != nil {
		return err
	}
	return i.prepareUpgrade(ctx, cfg)
}

func (i *upstreamInstaller) prepareUpgrade(ctx context.Context, cfg *envconf.Config) error {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Errorf("create unique image tag: %w", err)
	}
	i.upgradeImage = "example.com/mcp-lifecycle-operator:upgrade-" + hex.EncodeToString(suffix[:])
	root, err := run(ctx, "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("locate current working tree: %w", err)
	}
	repoRoot := strings.TrimSpace(string(root))
	if err := buildAndLoadOperatorImage(ctx, i.cluster, i.upgradeImage, repoRoot); err != nil {
		return fmt.Errorf("prepare current operator image: %w", err)
	}
	manifests, err := runCluster(ctx, cfg, i.cluster, "kustomize", filepath.Join(repoRoot, "config/default"))
	if err != nil {
		return fmt.Errorf("render current manifests: %w", err)
	}
	i.manifests, err = transformManagerImage(manifests, i.upgradeImage)
	if err != nil {
		return fmt.Errorf("set current manager image in rendered manifests: %w", err)
	}
	return nil
}

func (i *upstreamInstaller) upgradeCurrent(ctx context.Context, _ *testing.T, cfg *envconf.Config, _ string) error {
	if i.baseImage == "" || i.baseImageID == "" || len(i.manifests) == 0 {
		return fmt.Errorf("base release or prepared upgrade image was not observed")
	}
	if _, err := runInputCluster(ctx, cfg, i.cluster, i.manifests, "apply", "--server-side", "--force-conflicts", "-f", "-"); err != nil {
		return fmt.Errorf("apply current manifests: %w", err)
	}
	if _, err := runCluster(ctx, cfg, i.cluster, "rollout", "status", "deployment/"+operatorDeployment, "-n", operatorNamespace, "--timeout=5m"); err != nil {
		return fmt.Errorf("wait for upgraded operator: %w", err)
	}

	dep, err := getDeployment(ctx, cfg)
	if err != nil {
		return err
	}
	observedImage, err := deploymentImage(dep)
	if err != nil {
		return err
	}
	if err := ValidateObservedUpgradeImage(i.baseImage, i.upgradeImage, observedImage); err != nil {
		return err
	}
	imageID, err := deploymentImageID(ctx, cfg, dep)
	if err != nil {
		return err
	}
	if err := ValidateImageContentTransition(i.baseImageID, imageID); err != nil {
		return err
	}
	return nil
}

func ValidateImageContentTransition(baseID, upgradedID string) error {
	if strings.TrimSpace(baseID) == "" || strings.TrimSpace(upgradedID) == "" {
		return fmt.Errorf("operator image IDs must not be empty")
	}
	if baseID == upgradedID {
		return fmt.Errorf("operator image content did not change: base and upgraded pod image ID are %q", upgradedID)
	}
	return nil
}

func ValidateObservedUpgradeImage(base, expected, observed string) error {
	if err := ValidateImageTransition(base, expected); err != nil {
		return err
	}
	if observed != expected {
		return fmt.Errorf("observed operator image %q does not match requested upgrade image %q", observed, expected)
	}
	return nil
}

func ValidateImageTransition(base, upgraded string) error {
	if strings.TrimSpace(base) == "" || strings.TrimSpace(upgraded) == "" {
		return fmt.Errorf("operator image references must not be empty")
	}
	if base == upgraded {
		return fmt.Errorf("operator image did not change: %q", base)
	}
	return nil
}

// githubReleasesURL is the web (non-API) releases page of the upstream
// repository. It is a variable so tests can point it at a local server.
var githubReleasesURL = "https://github.com/kubernetes-sigs/mcp-lifecycle-operator/releases"

// stableReleaseTag matches the plain vMAJOR.MINOR.PATCH tags of stable releases.
var stableReleaseTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// latestStableManifest returns the install manifest URL of the latest stable
// upstream release, pinned to its tag. It resolves the tag from the redirect
// of the web releases/latest page instead of the GitHub REST API, which is
// rate limited per IP for unauthenticated clients and shared by CI runners.
// GitHub's latest release is never a draft or a prerelease.
func latestStableManifest(ctx context.Context, client *http.Client) (string, error) {
	requestCtx, cancel := context.WithTimeout(ctx, latestStableManifestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, githubReleasesURL+"/latest", nil)
	if err != nil {
		return "", err
	}
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := noRedirect.Do(req)
	if err != nil {
		return "", fmt.Errorf("get latest stable release: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 3 {
		return "", fmt.Errorf("get latest stable release: GitHub returned %s, want a redirect to the release tag", resp.Status)
	}
	location, err := resp.Location()
	if err != nil {
		return "", fmt.Errorf("get latest stable release: %w", err)
	}
	location.RawQuery, location.Fragment = "", ""
	tag, ok := strings.CutPrefix(location.String(), githubReleasesURL+"/tag/")
	if !ok || !stableReleaseTag.MatchString(tag) {
		return "", fmt.Errorf("get latest stable release: redirect %q does not point at a stable release tag", location)
	}
	return githubReleasesURL + "/download/" + tag + "/install.yaml", nil
}

func pinFreshKindClient(ctx context.Context, cfg *envconf.Config, cluster string) error {
	listed, err := run(ctx, "kind", "get", "clusters")
	if err != nil {
		return fmt.Errorf("list Kind clusters: %w", err)
	}
	found := false
	for name := range strings.FieldsSeq(string(listed)) {
		found = found || name == cluster
	}
	if !found {
		return fmt.Errorf("dedicated Kind cluster %q does not exist; create a fresh cluster with `kind create cluster --name %s`", cluster, cluster)
	}
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	kubeconfigPath := cfg.KubeconfigFile()
	if kubeconfigPath == "" {
		kubeconfigPath = conf.ResolveKubeConfigFile()
	}
	if kubeconfigPath != "" {
		loadingRules.ExplicitPath = kubeconfigPath
		cfg.WithKubeconfigFile(kubeconfigPath)
	}
	contextName := "kind-" + cluster
	raw, err := loadingRules.Load()
	if err != nil {
		return fmt.Errorf("load kubeconfig for dedicated Kind context %q: %w", contextName, err)
	}
	if _, ok := raw.Contexts[contextName]; !ok {
		return fmt.Errorf("kubeconfig %q has no context %q for Kind cluster %q", loadingRules.GetDefaultFilename(), contextName, cluster)
	}
	clientConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{CurrentContext: contextName})
	restConfig, err := clientConfig.ClientConfig()
	if err != nil {
		return fmt.Errorf("resolve dedicated Kind context %q: %w", contextName, err)
	}
	kindData, err := run(ctx, "kind", "get", "kubeconfig", "--name", cluster)
	if err != nil {
		return fmt.Errorf("get kubeconfig for Kind cluster %q: %w", cluster, err)
	}
	kindRaw, err := clientcmd.Load(kindData)
	if err != nil {
		return fmt.Errorf("parse kubeconfig for Kind cluster %q: %w", cluster, err)
	}
	kindContext := kindRaw.Contexts[kindRaw.CurrentContext]
	if kindContext == nil || kindRaw.Clusters[kindContext.Cluster] == nil {
		return fmt.Errorf("kind cluster %q returned an incomplete kubeconfig", cluster)
	}
	kindConfig, err := clientcmd.NewDefaultClientConfig(*kindRaw, &clientcmd.ConfigOverrides{CurrentContext: kindRaw.CurrentContext}).ClientConfig()
	if err != nil {
		return fmt.Errorf("resolve Kind cluster %q kubeconfig: %w", cluster, err)
	}
	if err := validateKindRESTConfig(restConfig, kindConfig); err != nil {
		return fmt.Errorf("kubeconfig context %q is not connected to Kind cluster %q: %w", contextName, cluster, err)
	}
	client, err := klient.New(restConfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes client pinned to %q: %w", contextName, err)
	}
	cfg.WithClient(client)

	kube, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}
	_, err = kube.CoreV1().Namespaces().Get(ctx, operatorNamespace, metav1.GetOptions{})
	if err == nil {
		return freshClusterError(cluster, "operator namespace already exists")
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("check baseline operator namespace: %w", err)
	}
	apiextensions, err := apiextensionsclient.NewForConfig(restConfig)
	if err != nil {
		return err
	}
	_, err = apiextensions.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, "mcpservers.mcp.x-k8s.io", metav1.GetOptions{})
	if err == nil {
		return freshClusterError(cluster, "MCPServer CRD is already installed")
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("check baseline MCPServer CRD: %w", err)
	}
	return nil
}

func validateKindRESTConfig(selected, expected *rest.Config) error {
	if selected.Host != expected.Host || !bytes.Equal(selected.CAData, expected.CAData) {
		return fmt.Errorf("API server or certificate authority does not match the Kind-generated kubeconfig")
	}
	return nil
}

func freshClusterError(cluster, reason string) error {
	return fmt.Errorf("refusing upgrade test: %s. Recreate the dedicated cluster before rerunning: `kind delete cluster --name %s && kind create cluster --name %s`", reason, cluster, cluster)
}

func runCluster(ctx context.Context, cfg *envconf.Config, cluster string, args ...string) ([]byte, error) {
	kubectlArgs := []string{"--context", "kind-" + cluster}
	if cfg.KubeconfigFile() != "" {
		kubectlArgs = append(kubectlArgs, "--kubeconfig", cfg.KubeconfigFile())
	}
	return run(ctx, "kubectl", append(kubectlArgs, args...)...)
}

func runInputCluster(ctx context.Context, cfg *envconf.Config, cluster string, input []byte, args ...string) ([]byte, error) {
	kubectlArgs := []string{"--context", "kind-" + cluster}
	if cfg.KubeconfigFile() != "" {
		kubectlArgs = append(kubectlArgs, "--kubeconfig", cfg.KubeconfigFile())
	}
	return runInput(ctx, input, "kubectl", append(kubectlArgs, args...)...)
}

func buildAndLoadOperatorImage(ctx context.Context, cluster, image, repoRoot string) error {
	tool, err := resolveContainerTool()
	if err != nil {
		return err
	}
	if _, err := run(ctx, tool, "build", "--target", "production", "-t", image, repoRoot); err != nil {
		return fmt.Errorf("build image: %w", err)
	}

	archiveDir, err := os.MkdirTemp("", "mcp-lifecycle-operator-image-")
	if err != nil {
		return fmt.Errorf("create image archive directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(archiveDir) }()
	archive := filepath.Join(archiveDir, "image.tar")
	if _, err := run(ctx, tool, "save", "--output", archive, image); err != nil {
		return fmt.Errorf("export image: %w", err)
	}
	if _, err := run(ctx, "kind", "load", "image-archive", archive, "--name", cluster); err != nil {
		return fmt.Errorf("load image archive into Kind: %w", err)
	}
	return nil
}

func resolveContainerTool() (string, error) {
	if tool := os.Getenv("CONTAINER_TOOL"); tool != "" {
		return tool, nil
	}
	for _, tool := range []string{"docker", "podman", "nerdctl"} {
		if path, err := exec.LookPath(tool); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("no container build tool found; install Docker, Podman, or nerdctl, or set CONTAINER_TOOL")
}

func run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return runInput(ctx, nil, name, args...)
}

func runInput(ctx context.Context, input []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)), strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func getDeployment(ctx context.Context, cfg *envconf.Config) (*appsv1.Deployment, error) {
	dep := &appsv1.Deployment{Name: operatorDeployment, Namespace: operatorNamespace}
	deadline := time.Now().Add(5 * time.Minute)
	for {
		err := cfg.Client().Resources().Get(ctx, dep.Name, dep.Namespace, dep)
		if err == nil && dep.Spec.Template.Spec.Containers != nil {
			return dep, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("operator Deployment not observed: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func deploymentImage(dep *appsv1.Deployment) (string, error) {
	for _, container := range dep.Spec.Template.Spec.Containers {
		if container.Name == operatorContainer {
			return container.Image, nil
		}
	}
	return "", fmt.Errorf("manager container missing from Deployment %s/%s", dep.Namespace, dep.Name)
}

func deploymentImageID(ctx context.Context, cfg *envconf.Config, dep *appsv1.Deployment) (string, error) {
	selector := dep.Spec.Selector.MatchLabels
	var pods corev1.PodList
	if err := cfg.Client().Resources(dep.Namespace).List(ctx, &pods); err != nil {
		return "", fmt.Errorf("list operator pods: %w", err)
	}
	image, err := deploymentImage(dep)
	if err != nil {
		return "", err
	}
	for _, pod := range pods.Items {
		matches := true
		for key, value := range selector {
			if pod.Labels[key] != value {
				matches = false
				break
			}
		}
		if !matches {
			continue
		}
		managerImage := ""
		for _, container := range pod.Spec.Containers {
			if container.Name == operatorContainer {
				managerImage = container.Image
				break
			}
		}
		if managerImage != image {
			continue
		}
		for _, status := range pod.Status.ContainerStatuses {
			if status.Name == operatorContainer && status.Ready && status.ImageID != "" {
				return status.ImageID, nil
			}
		}
	}
	return "", fmt.Errorf("no ready manager pod image ID found")
}
