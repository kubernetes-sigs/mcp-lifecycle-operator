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
	"fmt"
	"strings"
	"time"

	framework "github.com/kubernetes-sigs/mcp-lifecycle-operator/test/e2e/framework"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/streaming/pkg/httpstream"
	"sigs.k8s.io/e2e-framework/klient/k8s"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/klient/wait/conditions"
	"sigs.k8s.io/e2e-framework/pkg/envconf"
)

const (
	probePodLabel      = "upgrade-test.mcp.x-k8s.io/probe"
	probePodLabelValue = "true"
	probeMCPPort       = int32(8080)
)

type mcpProbe struct {
	client *kubernetes.Clientset
	config *rest.Config
	pod    string
	ns     string
}

func deleteProbePod(ctx context.Context, probe *mcpProbe) error {
	if probe == nil {
		return nil
	}
	err := probe.client.CoreV1().Pods(probe.ns).Delete(ctx, probe.pod, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func createProbeIngressPolicy(ctx context.Context, client kubernetes.Interface, namespace, stableName, mutableName string) error {
	_, err := client.NetworkingV1().NetworkPolicies(namespace).Create(ctx, probeIngressPolicy(namespace, stableName, mutableName), metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("create in-cluster probe ingress policy: %w", err)
	}
	return nil
}

func probeIngressPolicy(namespace, stableName, mutableName string) *networkingv1.NetworkPolicy {
	protocol := corev1.ProtocolTCP
	port := intstr.FromInt32(probeMCPPort)
	return &networkingv1.NetworkPolicy{
		Name: "upgrade-probe-ingress", Namespace: namespace,
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: "mcp-server", Operator: metav1.LabelSelectorOpIn, Values: []string{stableName, mutableName},
			}}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From:  []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{probePodLabel: probePodLabelValue}}}},
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &protocol, Port: &port}},
			}},
		},
	}
}

func createProbePod(ctx context.Context, cfg *envconf.Config, namespace, name string) (*mcpProbe, error) {
	client, err := kubernetes.NewForConfig(cfg.Client().RESTConfig())
	if err != nil {
		return nil, fmt.Errorf("create in-cluster probe client: %w", err)
	}
	pod := &corev1.Pod{
		Name: name, Namespace: namespace, Labels: map[string]string{probePodLabel: probePodLabelValue},
		Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{
			Name: "probe", Image: framework.UpgradeProbeImage, Command: []string{"python", "-c", "import time; time.sleep(3600)"},
		}}},
	}
	if _, err := client.CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return nil, fmt.Errorf("create in-cluster MCP probe pod: %w", err)
	}
	if err := wait.For(conditions.New(cfg.Client().Resources(namespace)).ResourceMatch(pod, func(obj k8s.Object) bool {
		current := obj.(*corev1.Pod)
		return current.Status.Phase == corev1.PodRunning && len(current.Status.ContainerStatuses) == 1 && current.Status.ContainerStatuses[0].Ready
	}), wait.WithContext(ctx), wait.WithTimeout(3*time.Minute), wait.WithInterval(time.Second)); err != nil {
		return nil, fmt.Errorf("wait for in-cluster MCP probe pod: %w", err)
	}
	return &mcpProbe{client: client, config: cfg.Client().RESTConfig(), pod: name, ns: namespace}, nil
}

const pythonMCPProbe = `import json,sys,urllib.request
req=urllib.request.Request(sys.argv[1], data=json.dumps({"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"upgrade-probe","version":"1"}}}).encode(), headers={"Content-Type":"application/json","Accept":"application/json, text/event-stream"})
with urllib.request.urlopen(req, timeout=2) as r:
 print(r.headers.get("Content-Type", ""))
 sys.stdout.flush()
 sys.stdout.write(r.read().decode())`

func probeMCP(ctx context.Context, probe *mcpProbe, namespace, service string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	url := fmt.Sprintf("http://%s.%s.svc:%d/mcp", service, namespace, probeMCPPort)
	options := &corev1.PodExecOptions{Container: "probe", Command: []string{"python", "-c", pythonMCPProbe, url}, Stdout: true, Stderr: true}
	req := probe.client.CoreV1().RESTClient().Post().Resource("pods").Name(probe.pod).Namespace(probe.ns).SubResource("exec").
		VersionedParams(options, scheme.ParameterCodec)
	spdy, err := remotecommand.NewSPDYExecutor(probe.config, "POST", req.URL())
	if err != nil {
		return fmt.Errorf("create MCP probe exec: %w", err)
	}
	ws, err := remotecommand.NewWebSocketExecutor(probe.config, "GET", req.URL().String())
	if err != nil {
		return fmt.Errorf("create MCP probe WebSocket exec: %w", err)
	}
	executor, err := remotecommand.NewFallbackExecutor(ws, spdy, httpstream.IsUpgradeFailure)
	if err != nil {
		return err
	}
	var stdout, stderr bytes.Buffer
	if err := executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &stdout, Stderr: &stderr}); err != nil {
		return fmt.Errorf("MCP initialize through Service DNS failed: %w (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	}
	contentType, body, ok := strings.Cut(stdout.String(), "\n")
	if !ok {
		return fmt.Errorf("MCP probe returned no response body: %s", strings.TrimSpace(stdout.String()))
	}
	if err := framework.ValidateMCPInitializeResponse(contentType, []byte(body)); err != nil {
		return fmt.Errorf("MCP initialize through Service DNS: %w", err)
	}
	return nil
}
