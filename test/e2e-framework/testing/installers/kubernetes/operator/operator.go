// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package operator installs the Agent in a Kubernetes environment with the Datadog Operator: the
// datadog-operator Helm chart, then a DatadogAgent resource that points the Agent at fakeintake.
package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	compagent "github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agent"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
	compkube "github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/installers/kubernetes/helm"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

// Params configures an Operator-based Kubernetes Agent installation.
type Params struct {
	Namespace string
	// ChartVersion pins the datadog-operator chart version; empty uses the latest one.
	ChartVersion string
	// AgentImage and ClusterAgentImage are the images of the Agent and the Cluster Agent, as
	// repository and tag; empty uses the operator's default.
	AgentImage, ClusterAgentImage Image
	// DatadogAgent, if set, is deep-merged over the DatadogAgent resource the installer builds, e.g.
	// {"spec": {"features": ...}}. An `env` list adds to the installer's, which points every product
	// at fakeintake.
	DatadogAgent map[string]interface{}
}

// Image is a container image of the DatadogAgent resource.
type Image struct {
	// Repository is the image's full repository, e.g. registry.datadoghq.com/agent; empty uses the
	// operator's registry and image name. Tag is the image's tag.
	Repository, Tag string
	// PullPolicy is the image's pull policy; empty uses the operator's default.
	PullPolicy string
}

const (
	// datadogAgentName names the DatadogAgent resource, after which the operator names the workloads.
	datadogAgentName = "dda"
	operatorRelease  = "datadog-operator"
	credentialsName  = "dda-datadog-credentials"
	// fieldManager owns the fields the installer applies with server-side apply.
	fieldManager = "e2e-operator-installer"
	// rolloutTimeout bounds the wait for the operator to roll the Agent out.
	rolloutTimeout = 10 * time.Minute
	// reconcileGrace is how long a DatadogAgent change may take to reach the workloads, after which
	// the installer assumes the change didn't affect them.
	reconcileGrace = time.Minute
)

var datadogAgentGVR = schema.GroupVersionResource{Group: "datadoghq.com", Version: "v2alpha1", Resource: "datadogagents"}

// Install installs or upgrades the operator and the DatadogAgent resource in env, waits for the
// operator to roll the Agent out, and updates env.Agent to describe the installed workloads. Like
// the Helm installer, it only relies on env's initialized components.
func Install(ctx context.Context, env *environments.Kubernetes, p Params) error {
	if env == nil || env.KubernetesCluster == nil || env.KubernetesCluster.KubernetesClient == nil {
		return errors.New("installing Kubernetes agent: environment's KubernetesCluster is not initialized")
	}
	secretStore := runner.GetProfile().SecretStore()
	apiKey, err := secretStore.Get(parameters.APIKey)
	if err != nil {
		return fmt.Errorf("resolving Agent API key: %w", err)
	}
	appKey, err := secretStore.Get(parameters.APPKey)
	if err != nil {
		return fmt.Errorf("resolving Agent application key: %w", err)
	}
	var fi *fakeintake.FakeintakeOutput
	var rcRootJSON string
	if env.FakeIntake != nil {
		fi = &env.FakeIntake.FakeintakeOutput
		if rcRootJSON, err = fakeintake.RCRootJSON(); err != nil {
			return fmt.Errorf("building fakeintake Remote Config root: %w", err)
		}
	}

	// The chart also installs the DatadogAgent CRD, and waits for the operator to be ready.
	if err := helm.InstallOrUpgradeChart(env.KubernetesCluster.KubeConfig, p.Namespace, operatorRelease, "datadog-operator", p.ChartVersion, nil); err != nil {
		return fmt.Errorf("installing the Datadog Operator: %w", err)
	}

	client := env.KubernetesCluster.Client()
	dyn, err := dynamic.NewForConfig(env.KubernetesCluster.KubernetesClient.K8sConfig)
	if err != nil {
		return err
	}
	if err := applyCredentials(ctx, client, p.Namespace, apiKey, appKey); err != nil {
		return err
	}
	pullSecret, err := helm.ApplyImagePullSecret(ctx, client, p.Namespace)
	if err != nil {
		return err
	}
	dda := buildDatadogAgent(p, env.KubernetesCluster.ClusterName, fi, rcRootJSON, pullSecret)
	w := expectedWorkloads(dda)
	before, err := workloadHashes(ctx, client, p.Namespace, w)
	if err != nil {
		return err
	}
	changed, err := applyDatadogAgent(ctx, dyn, p.Namespace, dda)
	if err != nil {
		return err
	}
	if err := waitForRollout(ctx, client, p.Namespace, w, before, changed); err != nil {
		return err
	}

	if env.Agent == nil {
		env.Agent = &components.KubernetesAgent{}
	}
	env.Agent.KubernetesAgentOutput = compagent.KubernetesAgentOutput{
		LinuxNodeAgent: compkube.KubernetesObjRefOutput{
			Namespace:      p.Namespace,
			Kind:           "Pod",
			Version:        p.AgentImage.Tag,
			LabelSelectors: map[string]string{"app.kubernetes.io/instance": datadogAgentName + "-agent"},
		},
		LinuxClusterAgent: compkube.KubernetesObjRefOutput{
			Namespace:      p.Namespace,
			Kind:           "Pod",
			Version:        p.ClusterAgentImage.Tag,
			LabelSelectors: map[string]string{"app.kubernetes.io/instance": datadogAgentName + "-cluster-agent"},
		},
	}
	return nil
}

// Uninstall removes the DatadogAgent resource Install created in namespace, waits for the operator to
// delete the Agent, then removes the operator. It does nothing if they're not installed.
func Uninstall(ctx context.Context, env *environments.Kubernetes, namespace string) error {
	dyn, err := dynamic.NewForConfig(env.KubernetesCluster.KubernetesClient.K8sConfig)
	if err != nil {
		return err
	}
	client := env.KubernetesCluster.Client()
	// Before the operator, which handles the DatadogAgent's finalizer and deletes the workloads it owns.
	err = dyn.Resource(datadogAgentGVR).Namespace(namespace).Delete(ctx, datadogAgentName, metav1.DeleteOptions{})
	switch {
	case err == nil:
		// Until the operator ran the DatadogAgent's finalizer: removing the operator before would leave
		// the resource terminating.
		err := wait.PollUntilContextTimeout(ctx, 2*time.Second, rolloutTimeout, true, func(ctx context.Context) (bool, error) {
			_, err := dyn.Resource(datadogAgentGVR).Namespace(namespace).Get(ctx, datadogAgentName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		})
		if err != nil {
			return fmt.Errorf("waiting for the operator to delete the DatadogAgent: %w", err)
		}
		// And until the pods are gone, not only their workloads: another installation would race them for
		// the host ports.
		if err := helm.WaitForPodsGone(ctx, client, namespace, operatorPodsSelector); err != nil {
			return fmt.Errorf("waiting for the operator to delete the Agent: %w", err)
		}
		// Only when there was an Agent to remove: the Secret may be another installation's.
		if err := helm.DeleteImagePullSecret(ctx, client, namespace); err != nil {
			return err
		}
	case apierrors.IsNotFound(err):
		// Not installed, or not even its CRD.
	default:
		return fmt.Errorf("deleting the DatadogAgent: %w", err)
	}
	if err := client.CoreV1().Secrets(namespace).Delete(ctx, credentialsName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting the Agent credentials: %w", err)
	}
	_, err = helm.UninstallRelease(env.KubernetesCluster.KubeConfig, namespace, operatorRelease)
	return err
}

// operatorPodsSelector selects the pods of the workloads the operator creates for the DatadogAgent.
const operatorPodsSelector = "app.kubernetes.io/instance in (" + datadogAgentName + "-agent," + datadogAgentName + "-cluster-agent," + datadogAgentName + "-cluster-checks-runner)"

// workloads names the workloads the operator creates for a DatadogAgent; an empty name is a disabled one.
type workloads struct {
	agent, clusterAgent string
	// agentImage is the image of the Agent container, when the DatadogAgent names it in full.
	agentImage string
}

// expectedWorkloads reads the workloads of the effective DatadogAgent: overrides can disable or rename them.
func expectedWorkloads(dda map[string]interface{}) workloads {
	component := func(key, defaultName string) string {
		spec, _ := dda["spec"].(map[string]interface{})
		override, _ := spec["override"].(map[string]interface{})
		c, _ := override[key].(map[string]interface{})
		if disabled, _ := c["disabled"].(bool); disabled {
			return ""
		}
		if name, _ := c["name"].(string); name != "" {
			return name
		}
		return defaultName
	}
	w := workloads{
		agent:        component("nodeAgent", datadogAgentName+"-agent"),
		clusterAgent: component("clusterAgent", datadogAgentName+"-cluster-agent"),
	}
	spec, _ := dda["spec"].(map[string]interface{})
	override, _ := spec["override"].(map[string]interface{})
	nodeAgent, _ := override["nodeAgent"].(map[string]interface{})
	image, _ := nodeAgent["image"].(map[string]interface{})
	if name, _ := image["name"].(string); name != "" {
		if last := name[strings.LastIndex(name, "/")+1:]; strings.Contains(last, ":") || strings.Contains(last, "@") {
			// The operator takes a name with a tag as is.
			w.agentImage = name
		}
	}
	return w
}

func buildDatadogAgent(p Params, clusterName string, fi *fakeintake.FakeintakeOutput, rcRootJSON, pullSecret string) map[string]interface{} {
	component := func(img Image) map[string]interface{} {
		c := map[string]interface{}{}
		if fi != nil {
			env := helm.FakeintakeEnv(fi.URL, rcRootJSON)
			// The operator has no dd_url setting: set it, like the Pulumi DatadogAgent component does.
			env = append(env,
				map[string]interface{}{"name": "DD_DD_URL", "value": fi.URL},
				map[string]interface{}{"name": "DD_SKIP_SSL_VALIDATION", "value": "true"},
			)
			c["env"] = env
		}
		image := map[string]interface{}{}
		if img.Repository != "" {
			image["name"] = img.Repository
		}
		if img.Tag != "" {
			image["tag"] = img.Tag
		}
		if img.PullPolicy != "" {
			image["pullPolicy"] = img.PullPolicy
		}
		if pullSecret != "" {
			image["pullSecrets"] = []interface{}{map[string]interface{}{"name": pullSecret}}
		}
		if len(image) > 0 {
			c["image"] = image
		}
		return c
	}
	dda := map[string]interface{}{
		"apiVersion": datadogAgentGVR.GroupVersion().String(),
		"kind":       "DatadogAgent",
		"metadata":   map[string]interface{}{"name": datadogAgentName, "namespace": p.Namespace},
		"spec": map[string]interface{}{
			"global": map[string]interface{}{
				"clusterName": clusterName,
				"credentials": map[string]interface{}{
					"apiSecret": map[string]interface{}{"secretName": credentialsName, "keyName": "api-key"},
					"appSecret": map[string]interface{}{"secretName": credentialsName, "keyName": "app-key"},
				},
				"kubelet": map[string]interface{}{"tlsVerify": false},
			},
			"override": map[string]interface{}{
				"nodeAgent":    component(p.AgentImage),
				"clusterAgent": component(p.ClusterAgentImage),
			},
		},
	}
	if p.DatadogAgent != nil {
		helm.MergeValues(dda, p.DatadogAgent)
	}
	// After the merge, so that an overlay setting only a tag changes the image's. The overlay may have
	// replaced any of these maps with something else: the API server rejects what isn't valid.
	spec, _ := dda["spec"].(map[string]interface{})
	override, _ := spec["override"].(map[string]interface{})
	for _, c := range override {
		if c, ok := c.(map[string]interface{}); ok {
			if image, ok := c["image"].(map[string]interface{}); ok {
				resolveImage(image)
			}
		}
	}
	return dda
}

// resolveImage joins a full repository and its tag in the image's name. The operator takes a name with a
// tag as is, and otherwise prefixes it with its own registry, which would give registry.datadoghq.com/
// registry.datadoghq.com/agent. A short name, e.g. "agent", stays for the operator to prefix.
func resolveImage(image map[string]interface{}) {
	name, _ := image["name"].(string)
	tag, _ := image["tag"].(string)
	last := name[strings.LastIndex(name, "/")+1:]
	if tag == "" || !strings.Contains(name, "/") || strings.Contains(last, ":") || strings.Contains(last, "@") {
		return
	}
	image["name"] = name + ":" + tag
	delete(image, "tag")
}

func applyCredentials(ctx context.Context, client kubernetes.Interface, namespace, apiKey, appKey string) error {
	secret := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: credentialsName, Namespace: namespace},
		StringData: map[string]string{"api-key": apiKey, "app-key": appKey},
	}
	b, err := json.Marshal(secret)
	if err != nil {
		return err
	}
	force := true
	_, err = client.CoreV1().Secrets(namespace).Patch(ctx, credentialsName, types.ApplyPatchType, b, metav1.PatchOptions{FieldManager: fieldManager, Force: &force})
	if err != nil {
		return fmt.Errorf("applying the Agent credentials: %w", err)
	}
	return nil
}

// applyDatadogAgent applies the DatadogAgent resource with server-side apply, and returns whether its
// spec changed.
func applyDatadogAgent(ctx context.Context, dyn dynamic.Interface, namespace string, dda map[string]interface{}) (bool, error) {
	b, err := json.Marshal(dda)
	if err != nil {
		return false, err
	}
	resource := dyn.Resource(datadogAgentGVR).Namespace(namespace)
	var generation int64
	if current, err := resource.Get(ctx, datadogAgentName, metav1.GetOptions{}); err == nil {
		generation = current.GetGeneration()
	} else if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("reading the DatadogAgent: %w", err)
	}
	force := true
	applied, err := resource.Patch(ctx, datadogAgentName, types.ApplyPatchType, b, metav1.PatchOptions{FieldManager: fieldManager, Force: &force})
	if err != nil {
		return false, fmt.Errorf("applying the DatadogAgent: %w", err)
	}
	return applied.GetGeneration() != generation, nil
}

// workloadHashes returns the operator's spec hash of each expected workload that exists, by name.
func workloadHashes(ctx context.Context, client kubernetes.Interface, namespace string, w workloads) (map[string]string, error) {
	hashes := map[string]string{}
	if w.agent != "" {
		ds, err := client.AppsV1().DaemonSets(namespace).Get(ctx, w.agent, metav1.GetOptions{})
		if err == nil {
			hashes["daemonset/"+ds.Name] = ds.Annotations[specHashAnnotation]
		} else if !apierrors.IsNotFound(err) {
			return nil, err
		}
	}
	if w.clusterAgent != "" {
		dep, err := client.AppsV1().Deployments(namespace).Get(ctx, w.clusterAgent, metav1.GetOptions{})
		if err == nil {
			hashes["deployment/"+dep.Name] = dep.Annotations[specHashAnnotation]
		} else if !apierrors.IsNotFound(err) {
			return nil, err
		}
	}
	return hashes, nil
}

// specHashAnnotation is where the operator records the hash of the spec it gave a workload.
const specHashAnnotation = "agent.datadoghq.com/agentspechash"

// waitForRollout waits for the operator to apply a DatadogAgent change to the workloads, if there was
// one, then for the expected workloads to be rolled out.
func waitForRollout(ctx context.Context, client kubernetes.Interface, namespace string, w workloads, before map[string]string, changed bool) error {
	if changed && len(before) > 0 {
		if err := waitForReconcile(ctx, client, namespace, w, before); err != nil {
			return err
		}
	}
	err := wait.PollUntilContextTimeout(ctx, 5*time.Second, rolloutTimeout, true, func(ctx context.Context) (bool, error) {
		if w.agent != "" {
			ds, err := client.AppsV1().DaemonSets(namespace).Get(ctx, w.agent, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return false, nil
			} else if err != nil {
				return false, err
			}
			if !daemonSetRolledOut(ds) || !runsImage(ds, w.agentImage) {
				return false, nil
			}
		}
		if w.clusterAgent != "" {
			dep, err := client.AppsV1().Deployments(namespace).Get(ctx, w.clusterAgent, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return false, nil
			} else if err != nil {
				return false, err
			}
			if !deploymentRolledOut(dep) {
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("waiting for the operator to roll the Agent out: %w%s", err, podProblems(client, namespace))
	}
	return nil
}

// reconcileSettle is how long the workloads' spec hashes must stay the same for the operator to be
// considered done with a change: it updates the workloads one after the other.
const reconcileSettle = 10 * time.Second

// waitForReconcile waits for the operator to apply a DatadogAgent change to the workloads. The
// DatadogAgent status doesn't say which spec it describes, so it waits for a workload's spec hash to
// change, then for the hashes to settle. A change that affects no workload never changes a hash: it
// gives up after reconcileGrace.
func waitForReconcile(ctx context.Context, client kubernetes.Interface, namespace string, w workloads, before map[string]string) error {
	start := time.Now()
	var last map[string]string
	var stableSince time.Time
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, rolloutTimeout, true, func(ctx context.Context) (bool, error) {
		hashes, err := workloadHashes(ctx, client, namespace, w)
		if err != nil {
			return false, err
		}
		if last == nil {
			if sameHashes(hashes, before) {
				// Not reconciled yet, or a change that doesn't affect the workloads.
				return time.Since(start) >= reconcileGrace, nil
			}
		} else if sameHashes(hashes, last) {
			return time.Since(stableSince) >= reconcileSettle, nil
		}
		last, stableSince = hashes, time.Now()
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("waiting for the operator to apply the DatadogAgent: %w", err)
	}
	return nil
}

func sameHashes(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// podProblems describes why the namespace's pods aren't ready, e.g. "dda-agent-x: ImagePullBackOff", for
// an error message.
func podProblems(client kubernetes.Interface, namespace string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return ""
	}
	var problems []string
	for _, pod := range pods.Items {
		statuses := append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
		for _, cs := range statuses {
			if w := cs.State.Waiting; w != nil && w.Reason != "PodInitializing" {
				problems = append(problems, fmt.Sprintf("%s/%s: %s %s", pod.Name, cs.Name, w.Reason, w.Message))
			}
		}
	}
	if len(problems) == 0 {
		return ""
	}
	return " (" + strings.Join(problems, "; ") + ")"
}

// runsImage tells whether the DaemonSet's Agent container runs image, the evidence that the operator applied
// the DatadogAgent when its spec hash alone can't tell; an empty image can't be checked.
func runsImage(ds *appsv1.DaemonSet, image string) bool {
	if image == "" {
		return true
	}
	for _, c := range ds.Spec.Template.Spec.Containers {
		if c.Name == "agent" {
			return c.Image == image
		}
	}
	return false
}

// daemonSetRolledOut is `kubectl rollout status` for a DaemonSet.
func daemonSetRolledOut(ds *appsv1.DaemonSet) bool {
	s := ds.Status
	return s.ObservedGeneration >= ds.Generation && s.DesiredNumberScheduled > 0 &&
		s.UpdatedNumberScheduled == s.DesiredNumberScheduled && s.NumberAvailable == s.DesiredNumberScheduled
}

// deploymentRolledOut is `kubectl rollout status` for a Deployment.
func deploymentRolledOut(dep *appsv1.Deployment) bool {
	s := dep.Status
	replicas := int32(1)
	if dep.Spec.Replicas != nil {
		replicas = *dep.Spec.Replicas
	}
	return s.ObservedGeneration >= dep.Generation && s.UpdatedReplicas == replicas &&
		s.Replicas == replicas && s.AvailableReplicas == replicas
}
