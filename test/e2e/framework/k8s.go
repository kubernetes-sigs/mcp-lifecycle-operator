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

package framework

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	netpath "path"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"

	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/k8s/resources"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
	"sigs.k8s.io/e2e-framework/pkg/types"
)

// Clientset returns a kubernetes.Clientset from the e2e-framework config.
func Clientset(t *testing.T, cfg *envconf.Config) *kubernetes.Clientset {
	t.Helper()
	cs, err := kubernetes.NewForConfig(cfg.Client().Resources().GetConfig())
	if err != nil {
		t.Fatalf("failed to create clientset: %v", err)
	}
	return cs
}

// FindPodByLabel polls until a Running pod matching the label selector is found in the given namespace.
// An optional timeout can be provided; defaults to 3 minutes.
func FindPodByLabel(ctx context.Context, t *testing.T, cfg *envconf.Config,
	namespace, labelSelector string, timeout ...time.Duration) *corev1.Pod {
	t.Helper()
	d := 3 * time.Minute
	if len(timeout) > 0 {
		d = timeout[0]
	}
	r := cfg.Client().Resources(namespace)
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			t.Fatalf("context cancelled waiting for pod with selector %q: %v", labelSelector, ctx.Err())
		}
		var pods corev1.PodList
		if err := r.List(ctx, &pods, resources.WithLabelSelector(labelSelector)); err != nil {
			t.Fatalf("failed to list pods with selector %q: %v", labelSelector, err)
		}
		for i := range pods.Items {
			if pods.Items[i].Status.Phase == corev1.PodRunning && pods.Items[i].DeletionTimestamp == nil {
				return &pods.Items[i]
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context cancelled waiting for pod with selector %q: %v", labelSelector, ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
	t.Fatalf("timed out waiting for a Running pod with selector %q in namespace %s", labelSelector, namespace)
	return nil
}

// PodLogs returns logs using the API server's default container selection.
func PodLogs(ctx context.Context, t *testing.T, cfg *envconf.Config,
	podName, namespace string) string {
	t.Helper()
	pods := Clientset(t, cfg).CoreV1().Pods(namespace)
	logs, err := readPodLogs(ctx, pods, podName, &corev1.PodLogOptions{})
	if err != nil {
		t.Fatalf("failed to get logs for pod %s/%s: %v", namespace, podName, err)
	}
	return logs
}

func readPodLogs(ctx context.Context, pods corev1client.PodInterface, podName string, opts *corev1.PodLogOptions) (string, error) {
	stream, err := pods.GetLogs(podName, opts).Stream(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = stream.Close() }()
	data, err := io.ReadAll(stream)
	if err != nil {
		return "", fmt.Errorf("read log stream: %w", err)
	}
	return string(data), nil
}

// WaitForPodPhase waits until a pod reaches the given phase.
// An optional timeout can be provided; defaults to 3 minutes.
func WaitForPodPhase(ctx context.Context, t *testing.T, cfg *envconf.Config,
	pod *corev1.Pod, phase corev1.PodPhase, timeout ...time.Duration) {
	t.Helper()
	d := 3 * time.Minute
	if len(timeout) > 0 {
		d = timeout[0]
	}
	r := cfg.Client().Resources(pod.Namespace)
	err := wait.For(
		conditions.New(r).ResourceMatch(pod, func(obj k8s.Object) bool {
			p := obj.(*corev1.Pod)
			return p.Status.Phase == phase
		}),
		wait.WithTimeout(d),
		wait.WithInterval(2*time.Second),
	)
	if err != nil {
		t.Fatalf("pod %s/%s: timed out waiting for phase %s: %v",
			pod.Namespace, pod.Name, phase, err)
	}
}

// ProxyOption configures optional parameters for ServiceProxyHTTPClient.
type ProxyOption func(*proxyOptions)

type proxyOptions struct {
	scheme string
}

// WithScheme sets the service scheme used in the API server proxy URL.
// Defaults to "http".
func WithScheme(scheme string) ProxyOption {
	return func(o *proxyOptions) {
		o.scheme = scheme
	}
}

// ServiceProxyHTTPClient returns an *http.Client and the full proxy URL for accessing
// a ClusterIP service via the Kubernetes API server proxy.
// The returned client is authenticated for the API server; the URL routes through
// /api/v1/namespaces/{ns}/services/{scheme}:{name}:{port}/proxy/{path}.
func ServiceProxyHTTPClient(t *testing.T, cfg *envconf.Config,
	namespace, serviceName string, port int, path string, opts ...ProxyOption) (*http.Client, string) {
	t.Helper()

	o := proxyOptions{scheme: "http"}
	for _, fn := range opts {
		fn(&o)
	}

	restCfg := cfg.Client().Resources().GetConfig()

	httpClient, err := rest.HTTPClientFor(restCfg)
	if err != nil {
		t.Fatalf("failed to create HTTP client from REST config: %v", err)
	}

	base, err := url.Parse(restCfg.Host)
	if err != nil {
		t.Fatalf("failed to parse REST config host %q: %v", restCfg.Host, err)
	}
	base.Path = netpath.Join(base.Path,
		fmt.Sprintf("api/v1/namespaces/%s/services/%s:%s:%d/proxy", namespace, o.scheme, serviceName, port),
		netpath.Clean("/"+path),
	)
	return httpClient, base.String()
}

// PrewarmImages pulls the given images on every node before tests start. Uses
// a DaemonSet per image so multi-node clusters are fully warmed.
func PrewarmImages(ctx context.Context, cfg *envconf.Config, images ...string) error {
	const prewarmNs = "e2e-prewarm"
	r := cfg.Client().Resources()

	nsObj := &corev1.Namespace{Name: prewarmNs}
	if err := r.Delete(ctx, nsObj); err == nil {
		_ = wait.For(
			conditions.New(r).ResourceDeleted(nsObj),
			wait.WithTimeout(1*time.Minute),
			wait.WithContext(ctx),
		)
	}
	nsObj = &corev1.Namespace{Name: prewarmNs}
	if err := r.Create(ctx, nsObj); err != nil {
		return fmt.Errorf("creating prewarm namespace: %w", err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		cleanupPrewarmNamespace(cleanupCtx, r, nsObj)
	}()

	log.Printf("pre-warming %d images on all nodes...", len(images))
	for i, img := range images {
		ds := prewarmDaemonSet(fmt.Sprintf("prewarm-%d", i), prewarmNs, img)
		if err := r.Create(ctx, ds); err != nil {
			return fmt.Errorf("creating prewarm DaemonSet for %s: %w", img, err)
		}
	}

	for i, img := range images {
		ds := &appsv1.DaemonSet{
			Name:      fmt.Sprintf("prewarm-%d", i),
			Namespace: prewarmNs,
		}
		err := wait.For(
			conditions.New(r).ResourceMatch(ds, func(obj k8s.Object) bool {
				d := obj.(*appsv1.DaemonSet)
				return d.Status.DesiredNumberScheduled > 0 &&
					d.Status.NumberReady == d.Status.DesiredNumberScheduled
			}),
			wait.WithTimeout(5*time.Minute),
			wait.WithInterval(2*time.Second),
			wait.WithContext(ctx),
		)
		if err != nil {
			var pods corev1.PodList
			if listErr := cfg.Client().Resources(prewarmNs).List(ctx, &pods, resources.WithLabelSelector("app=prewarm-"+fmt.Sprint(i))); listErr == nil {
				if details := prewarmPodDetails(pods.Items); details != "" {
					return fmt.Errorf("prewarm image %s: %s: %w", img, details, err)
				}
			}
			return fmt.Errorf("prewarm image %s: %w", img, err)
		}
		log.Printf("  pulled %s", img)
	}

	return nil
}

// PrewarmFailurePolicy controls how image prewarming failures affect the suite.
type PrewarmFailurePolicy int

const (
	PrewarmWarnOnly PrewarmFailurePolicy = iota
	PrewarmFailLate
	PrewarmFailFast
)

const envPrewarmFailurePolicy = "E2E_PREWARM_FAILURE_POLICY"

// DefaultPrewarmPolicy controls how E2E suites handle image prewarm failures.
// E2E_PREWARM_FAILURE_POLICY accepts "warn-only", "fail-late", or "fail-fast";
// unset or empty defaults to PrewarmFailLate. An invalid value panics at startup.
var DefaultPrewarmPolicy = defaultPrewarmPolicy()

func defaultPrewarmPolicy() PrewarmFailurePolicy {
	value := strings.ToLower(strings.TrimSpace(os.Getenv(envPrewarmFailurePolicy)))
	switch value {
	case "":
		return PrewarmFailLate
	case "warn-only":
		return PrewarmWarnOnly
	case "fail-late":
		return PrewarmFailLate
	case "fail-fast":
		return PrewarmFailFast
	default:
		panic(fmt.Sprintf("invalid %s %q: must be warn-only, fail-late, or fail-fast", envPrewarmFailurePolicy, value))
	}
}

// SetupPrewarmImages registers prewarming with a policy. Fail-late wraps Run so
// its result includes prewarming failures after all suite finish hooks complete.
func SetupPrewarmImages(testenv types.Environment, policy PrewarmFailurePolicy, images ...string) types.Environment {
	return setupPrewarmImages(testenv, policy, PrewarmImages, images...)
}

type prewarmFunc func(context.Context, *envconf.Config, ...string) error

// RunScenarioWithPrewarm applies the same prewarm failure policy as SetupPrewarmImages.
func RunScenarioWithPrewarm(t *testing.T, policy PrewarmFailurePolicy, prewarmErr error, run func()) {
	t.Helper()
	if err := handlePrewarmFailure(policy, prewarmErr); err != nil {
		t.Fatal(err)
	}
	run()
	if policy == PrewarmFailLate && prewarmErr != nil {
		reportPrewarmFailure("prewarm failure after tests", prewarmErr)
		t.Errorf("prewarm failure after tests: %v", prewarmErr)
	}
}

func handlePrewarmFailure(policy PrewarmFailurePolicy, err error) error {
	if policy < PrewarmWarnOnly || policy > PrewarmFailFast {
		return fmt.Errorf("unknown prewarm failure policy %d", policy)
	}
	if err == nil {
		return nil
	}
	if policy == PrewarmFailFast {
		return err
	}
	reportPrewarmFailure("prewarm warning", err)
	return nil
}

func reportPrewarmFailure(message string, err error) {
	log.Printf("%s: %v", message, err)
}

func setupPrewarmImages(testenv types.Environment, policy PrewarmFailurePolicy, prewarm prewarmFunc, images ...string) types.Environment {
	var prewarmErr error
	testenv.Setup(func(ctx context.Context, cfg *envconf.Config) (context.Context, error) {
		err := prewarm(ctx, cfg, images...)
		if policyErr := handlePrewarmFailure(policy, err); policyErr != nil {
			return ctx, policyErr
		}
		prewarmErr = err
		return ctx, nil
	})
	if policy == PrewarmFailLate {
		testenv.Finish(func(ctx context.Context, _ *envconf.Config) (context.Context, error) {
			if prewarmErr != nil {
				reportPrewarmFailure("prewarm failure after tests", prewarmErr)
			}
			return ctx, nil
		})
		return &prewarmPolicyEnvironment{Environment: testenv, prewarmErr: &prewarmErr}
	}
	return testenv
}

type prewarmPolicyEnvironment struct {
	types.Environment
	prewarmErr *error
}

func (e *prewarmPolicyEnvironment) WithContext(ctx context.Context) types.Environment {
	return &prewarmPolicyEnvironment{Environment: e.Environment.WithContext(ctx), prewarmErr: e.prewarmErr}
}

func (e *prewarmPolicyEnvironment) Setup(funcs ...types.EnvFunc) types.Environment {
	e.Environment.Setup(funcs...)
	return e
}

func (e *prewarmPolicyEnvironment) BeforeEachTest(funcs ...types.TestEnvFunc) types.Environment {
	e.Environment.BeforeEachTest(funcs...)
	return e
}

func (e *prewarmPolicyEnvironment) BeforeEachFeature(funcs ...types.FeatureEnvFunc) types.Environment {
	e.Environment.BeforeEachFeature(funcs...)
	return e
}

func (e *prewarmPolicyEnvironment) AfterEachFeature(funcs ...types.FeatureEnvFunc) types.Environment {
	e.Environment.AfterEachFeature(funcs...)
	return e
}

func (e *prewarmPolicyEnvironment) AfterEachTest(funcs ...types.TestEnvFunc) types.Environment {
	e.Environment.AfterEachTest(funcs...)
	return e
}

func (e *prewarmPolicyEnvironment) Finish(funcs ...types.EnvFunc) types.Environment {
	e.Environment.Finish(funcs...)
	return e
}

func (e *prewarmPolicyEnvironment) Run(m *testing.M) int {
	code := e.Environment.Run(m)
	if code == 0 && *e.prewarmErr != nil {
		return 1
	}
	return code
}

func prewarmPodDetails(pods []corev1.Pod) string {
	var details strings.Builder
	for _, pod := range pods {
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.State.Waiting != nil {
				fmt.Fprintf(&details, "pod %s container %s: %s (%s); ", pod.Name, cs.Name, cs.State.Waiting.Reason, cs.State.Waiting.Message)
			} else if cs.State.Terminated != nil {
				fmt.Fprintf(&details, "pod %s container %s: %s (exit code %d); ", pod.Name, cs.Name, cs.State.Terminated.Reason, cs.State.Terminated.ExitCode)
			}
		}
	}
	return details.String()
}

func cleanupPrewarmNamespace(ctx context.Context, r *resources.Resources, nsObj *corev1.Namespace) {
	if err := r.Delete(ctx, nsObj); err != nil {
		log.Printf("failed to delete prewarm namespace: %v", err)
		return
	}
	if err := wait.For(
		conditions.New(r).ResourceDeleted(nsObj),
		wait.WithTimeout(1*time.Minute),
		wait.WithContext(ctx),
	); err != nil {
		log.Printf("timed out waiting for prewarm namespace deletion: %v", err)
	}
}

func prewarmDaemonSet(name, namespace, image string) *appsv1.DaemonSet {
	labels := map[string]string{"app": name}
	return &appsv1.DaemonSet{
		Name:      name,
		Namespace: namespace,
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:    "pull",
						Image:   image,
						Command: []string{"sleep", "infinity"},
					}},
				},
			},
		},
	}
}
