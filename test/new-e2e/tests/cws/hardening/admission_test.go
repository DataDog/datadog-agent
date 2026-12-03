// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hardening

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/stretchr/testify/require"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// admission is what one replica's webhook did to a pod: the results it
// recorded and the securityContext it gave the first container.
type admission struct {
	results         map[string]string
	securityContext *corev1.SecurityContext
}

type patchOperation struct {
	Op    string          `json:"op"`
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value"`
}

// admit sends the creation of pod to the hardening webhook of replica, from
// inside that replica, since the API server picks one replica for every
// request. pod has no securityContext, so the webhook's patch adds it whole.
func (s *hardeningSuite) admit(c require.TestingT, replica string, pod *corev1.Pod) admission {
	review, err := json.Marshal(map[string]any{
		"apiVersion": "admission.k8s.io/v1",
		"kind":       "AdmissionReview",
		"request": map[string]any{
			"uid":       "e2e-" + replica,
			"kind":      map[string]string{"group": "", "version": "v1", "kind": "Pod"},
			"resource":  map[string]string{"group": "", "version": "v1", "resource": "pods"},
			"namespace": pod.Namespace,
			"operation": "CREATE",
			"object":    pod,
		},
	})
	require.NoError(c, err)
	url := fmt.Sprintf("https://127.0.0.1:%d%s", s.webhookPort(c), s.webhookPath(c))
	stdout, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec(s.dca.namespace, replica, "cluster-agent",
		[]string{"curl", "-sSk", "--max-time", "10", "-H", "Content-Type: application/json", "--data-binary", string(review), url})
	require.NoError(c, err, "the webhook of %s did not answer: %s", replica, stderr)
	var answer struct {
		Response struct {
			Allowed bool   `json:"allowed"`
			Patch   []byte `json:"patch"`
		} `json:"response"`
	}
	require.NoError(c, json.Unmarshal([]byte(stdout), &answer), "answer of %s: %s", replica, stdout)
	require.True(c, answer.Response.Allowed, "the webhook of %s refused the pod: %s", replica, stdout)
	return parseAdmission(c, answer.Response.Patch)
}

func parseAdmission(c require.TestingT, patch []byte) admission {
	var ops []patchOperation
	require.NoError(c, json.Unmarshal(patch, &ops), "patch: %s", patch)
	var a admission
	for _, op := range ops {
		switch op.Path {
		case "/metadata/annotations/" + jsonPointer.Replace(appliedAnnotation):
			var raw string
			require.NoError(c, json.Unmarshal(op.Value, &raw))
			require.NoError(c, json.Unmarshal([]byte(raw), &a.results))
		case "/spec/containers/0/securityContext":
			require.NoError(c, json.Unmarshal(op.Value, &a.securityContext))
		}
	}
	return a
}

// jsonPointer escapes a map key for a JSON patch path.
var jsonPointer = strings.NewReplacer("~", "~0", "/", "~1")

// hardeningWebhookConfig returns the webhook the Cluster Agent registered for hardening.
func (s *hardeningSuite) hardeningWebhookConfig(c require.TestingT) admissionregistrationv1.MutatingWebhook {
	list, err := s.client.AdmissionregistrationV1().MutatingWebhookConfigurations().List(s.T().Context(), metav1.ListOptions{})
	require.NoError(c, err)
	for _, wc := range list.Items {
		if i := slices.IndexFunc(wc.Webhooks, func(w admissionregistrationv1.MutatingWebhook) bool { return w.Name == hardeningWebhook }); i >= 0 {
			return wc.Webhooks[i]
		}
	}
	require.Fail(c, "webhook "+hardeningWebhook+" is not registered")
	return admissionregistrationv1.MutatingWebhook{}
}

func (s *hardeningSuite) webhookPath(c require.TestingT) string {
	ref := s.hardeningWebhookConfig(c).ClientConfig.Service
	require.NotNil(c, ref, "the hardening webhook has no service")
	require.NotNil(c, ref.Path)
	return *ref.Path
}

// webhookPort returns the port the Cluster Agent serves its webhooks on: the
// target port of the webhook's service.
func (s *hardeningSuite) webhookPort(c require.TestingT) int {
	ref := s.hardeningWebhookConfig(c).ClientConfig.Service
	require.NotNil(c, ref, "the hardening webhook has no service")
	svc, err := s.client.CoreV1().Services(ref.Namespace).Get(s.T().Context(), ref.Name, metav1.GetOptions{})
	require.NoError(c, err)
	require.NotEmpty(c, svc.Spec.Ports)
	port := svc.Spec.Ports[0].TargetPort.IntValue()
	require.Positive(c, port, "service %s has no numeric target port", ref.Name)
	return port
}
