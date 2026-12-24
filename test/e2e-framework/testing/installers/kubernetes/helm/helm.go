// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package helm installs the Agent in a Kubernetes environment with the Datadog Helm chart.
package helm

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	helmaction "helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/loader"
	"helm.sh/helm/v4/pkg/cli"
	"helm.sh/helm/v4/pkg/kube"
	"helm.sh/helm/v4/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	compagent "github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agent"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
	compkube "github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

// Params configures a Helm-based Kubernetes Agent installation.
type Params struct {
	AgentVersion        string
	ClusterAgentVersion string
	Namespace           string
	// ChartVersion pins the datadog chart version; empty uses the latest one. Agent
	// behavior can depend on the chart that renders it, e.g. when a chart release
	// changes a default.
	ChartVersion string
	// Values, if set, is deep-merged over the chart's default values.
	Values map[string]interface{}
}

// Install installs or upgrades the Datadog Helm chart in env and updates
// env.Agent to describe the installed workloads. It only relies on env's
// initialized components and is independent of the provisioner that created it.
func Install(_ context.Context, env *environments.Kubernetes, p Params) error {
	if env == nil || env.KubernetesCluster == nil {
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
		rcRootJSON, err = fakeintake.RCRootJSON()
		if err != nil {
			return fmt.Errorf("building fakeintake Remote Config root: %w", err)
		}
	}

	pullSecret, err := ApplyImagePullSecret(context.Background(), env.KubernetesCluster.Client(), p.Namespace)
	if err != nil {
		return err
	}

	output, err := installChart(env.KubernetesCluster.KubeConfig, env.KubernetesCluster.ClusterName, fi, chartParams{
		AgentVersion:        p.AgentVersion,
		ClusterAgentVersion: p.ClusterAgentVersion,
		Namespace:           p.Namespace,
		ChartVersion:        p.ChartVersion,
		APIKey:              apiKey,
		AppKey:              appKey,
		RCRootJSON:          rcRootJSON,
		PullSecret:          pullSecret,
		Values:              p.Values,
	})
	if err != nil {
		return err
	}

	if env.Agent == nil {
		env.Agent = &components.KubernetesAgent{}
	}
	env.Agent.KubernetesAgentOutput = output
	return nil
}

const releaseName = "dda-linux"

type chartParams struct {
	AgentVersion, ClusterAgentVersion, Namespace string
	ChartVersion                                 string
	APIKey, AppKey, RCRootJSON                   string
	// PullSecret names the image pull Secret of the Agent images, if any.
	PullSecret string
	Values     map[string]interface{}
}

func installChart(kubeconfig, clusterName string, fi *fakeintake.FakeintakeOutput, p chartParams) (compagent.KubernetesAgentOutput, error) {
	actionConfig, cleanup, err := newActionConfig(kubeconfig, p.Namespace)
	if err != nil {
		return compagent.KubernetesAgentOutput{}, err
	}
	defer cleanup()

	clusterAgentToken, err := randomHex(16)
	if err != nil {
		return compagent.KubernetesAgentOutput{}, err
	}

	values := buildValues(p, clusterName, fi, clusterAgentToken)
	if p.Values != nil {
		MergeValues(values, p.Values)
	}
	if err := installOrUpgradeRelease(actionConfig, releaseName, "datadog", p.Namespace, p.ChartVersion, values); err != nil {
		return compagent.KubernetesAgentOutput{}, err
	}

	return compagent.KubernetesAgentOutput{
		LinuxNodeAgent: compkube.KubernetesObjRefOutput{
			Namespace:      p.Namespace,
			Kind:           "Pod",
			Version:        p.AgentVersion,
			LabelSelectors: map[string]string{"app": releaseName + "-datadog"},
		},
		LinuxClusterAgent: compkube.KubernetesObjRefOutput{
			Namespace:      p.Namespace,
			Kind:           "Pod",
			Version:        p.ClusterAgentVersion,
			LabelSelectors: map[string]string{"app": releaseName + "-datadog-cluster-agent"},
		},
	}, nil
}

// newActionConfig returns a Helm configuration for namespace, and a function that removes the kubeconfig
// file it reads.
func newActionConfig(kubeconfig, namespace string) (*helmaction.Configuration, func(), error) {
	kubeconfigPath, cleanup, err := writeTempFile("kubeconfig-*.yaml", kubeconfig)
	if err != nil {
		return nil, nil, err
	}
	flags := genericclioptions.NewConfigFlags(false)
	flags.KubeConfig = &kubeconfigPath
	flags.Namespace = &namespace
	flags.WrapConfigFn = func(config *rest.Config) *rest.Config {
		config.Wrap(func(transport http.RoundTripper) http.RoundTripper {
			return fieldManagerTransport{transport}
		})
		return config
	}
	actionConfig := new(helmaction.Configuration)
	if err := actionConfig.Init(flags, namespace, "secret"); err != nil {
		cleanup()
		return nil, nil, err
	}
	return actionConfig, cleanup, nil
}

// InstallOrUpgradeChart installs or upgrades the release of a chart of the Datadog Helm repository
// in namespace, and waits for its resources to be ready. An empty chartVersion is the latest one.
func InstallOrUpgradeChart(kubeconfig, namespace, release, chart, chartVersion string, values map[string]interface{}) error {
	actionConfig, cleanup, err := newActionConfig(kubeconfig, namespace)
	if err != nil {
		return err
	}
	defer cleanup()
	return installOrUpgradeRelease(actionConfig, release, chart, namespace, chartVersion, values)
}

// Uninstall removes the Agent that Install installed in namespace, if any, and waits for its
// resources to be deleted. The namespace's shared image pull Secret is preserved for other releases.
func Uninstall(ctx context.Context, env *environments.Kubernetes, namespace string) error {
	removed, err := UninstallRelease(env.KubernetesCluster.KubeConfig, namespace, releaseName)
	if err != nil || !removed {
		return err
	}
	// Helm deletes the workloads in the background: wait for their pods too, which would race another
	// installation for the host ports.
	selector := "app in (" + releaseName + "-datadog," + releaseName + "-datadog-cluster-agent)"
	return WaitForPodsGone(ctx, env.KubernetesCluster.Client(), namespace, selector)
}

// DeleteImagePullSecret deletes the Secret ApplyImagePullSecret applies, if it exists.
// Only call it when no workloads in the namespace still need the shared credentials.
func DeleteImagePullSecret(ctx context.Context, client kubernetes.Interface, namespace string) error {
	err := client.CoreV1().Secrets(namespace).Delete(ctx, utils.DefaultImagePullSecretName, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting the image pull Secret: %w", err)
	}
	return nil
}

// WaitForPodsGone waits for the pods of namespace that selector selects to be deleted.
func WaitForPodsGone(ctx context.Context, client kubernetes.Interface, namespace, selector string) error {
	return wait.PollUntilContextTimeout(ctx, 2*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			return false, err
		}
		return len(pods.Items) == 0, nil
	})
}

// UninstallRelease removes a Helm release from namespace, if it exists, waits for its resources to be
// deleted, and returns whether there was one.
func UninstallRelease(kubeconfig, namespace, release string) (bool, error) {
	actionConfig, cleanup, err := newActionConfig(kubeconfig, namespace)
	if err != nil {
		return false, err
	}
	defer cleanup()
	history := helmaction.NewHistory(actionConfig)
	history.Max = 1
	if _, err := history.Run(release); errors.Is(err, driver.ErrReleaseNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	uninstall := helmaction.NewUninstall(actionConfig)
	uninstall.IgnoreNotFound = true
	uninstall.WaitStrategy = kube.StatusWatcherStrategy
	uninstall.Timeout = 5 * time.Minute
	if _, err := uninstall.Run(release); err != nil && !errors.Is(err, driver.ErrReleaseNotFound) {
		return false, fmt.Errorf("uninstalling Helm release %s: %w", release, err)
	}
	return true, nil
}

// FakeintakeEnv returns the environment variables that point every product of the Agent and the
// Cluster Agent at fakeintake, and Remote Config at its root of trust. dd_url only covers metrics:
// without the others, logs go to the real intake over TCP.
func FakeintakeEnv(url, rcRootJSON string) []interface{} {
	env := []interface{}{
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_RC_DD_URL", "value": url},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_NO_TLS", "value": "true"},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_NO_TLS_VALIDATION", "value": "true"},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_CONFIG_ROOT", "value": rcRootJSON},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_DIRECTOR_ROOT", "value": rcRootJSON},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_REFRESH_INTERVAL", "value": "5s"},
	}
	// Like the Pulumi Agent component does (components/datadog/agent/kubernetes_helm.go).
	for _, name := range []string{
		"DD_LOGS_CONFIG_LOGS_DD_URL",
		"DD_APM_DD_URL",
		"DD_PROCESS_CONFIG_PROCESS_DD_URL",
		"DD_ORCHESTRATOR_EXPLORER_ORCHESTRATOR_DD_URL",
		"DD_HEALTH_PLATFORM_FORWARDER_DD_URL",
		"DD_AGENT_TELEMETRY_LOGS_DD_URL",
	} {
		env = append(env, map[string]interface{}{"name": name, "value": url})
	}
	return append(env, map[string]interface{}{"name": "DD_LOGS_CONFIG_USE_HTTP", "value": "true"})
}

// MergeValues deep-merges src into dst. An `env` list adds to dst's instead of replacing it, the
// variables set on both sides taking src's value.
func MergeValues(dst, src map[string]interface{}) {
	for k, v := range src {
		// An `env` list adds to the installer's, which points every product at fakeintake: replacing it
		// would send data to the real intake. A variable set on both sides takes the caller's value.
		if k == "env" {
			if srcList, ok := v.([]interface{}); ok {
				if dstList, ok := dst[k].([]interface{}); ok {
					dst[k] = mergeEnv(dstList, srcList)
					continue
				}
			}
		}
		if srcMap, ok := v.(map[string]interface{}); ok {
			if dstMap, ok := dst[k].(map[string]interface{}); ok {
				MergeValues(dstMap, srcMap)
				continue
			}
		}
		dst[k] = v
	}
}

func mergeEnv(dst, src []interface{}) []interface{} {
	envName := func(e interface{}) string {
		if m, ok := e.(map[string]interface{}); ok {
			name, _ := m["name"].(string)
			return name
		}
		return ""
	}
	overridden := map[string]bool{}
	for _, e := range src {
		overridden[envName(e)] = true
	}
	merged := make([]interface{}, 0, len(dst)+len(src))
	for _, e := range dst {
		if !overridden[envName(e)] {
			merged = append(merged, e)
		}
	}
	return append(merged, src...)
}

// fieldManager owns the release's fields in server-side apply. Helm defaults to the name of the
// running binary, so a renamed caller would conflict with its own earlier installs.
const fieldManager = "e2e-helm-installer"

// fieldManagerTransport scopes field ownership to this client's requests. Helm only exposes a
// process-wide ManagedFieldsManager, which cannot safely be changed while other clients are active.
type fieldManagerTransport struct {
	http.RoundTripper
}

func (t fieldManagerTransport) WrappedRoundTripper() http.RoundTripper {
	return t.RoundTripper
}

func (t fieldManagerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	query := request.URL.Query()
	if query.Has("fieldManager") {
		request = request.Clone(request.Context())
		query.Set("fieldManager", fieldManager)
		request.URL.RawQuery = query.Encode()
	}
	return t.RoundTripper.RoundTrip(request)
}

func installOrUpgradeRelease(cfg *helmaction.Configuration, name, chart, namespace, chartVersion string, values map[string]interface{}) error {
	settings := cli.New()

	chartPathOpts := helmaction.ChartPathOptions{RepoURL: "https://helm.datadoghq.com", Version: chartVersion}
	chartPath, err := chartPathOpts.LocateChart(chart, settings)
	if err != nil {
		return fmt.Errorf("locating %s chart: %w", chart, err)
	}
	chartRequested, err := loader.Load(chartPath)
	if err != nil {
		return err
	}

	history := helmaction.NewHistory(cfg)
	history.Max = 1
	if _, err := history.Run(name); errors.Is(err, driver.ErrReleaseNotFound) {
		install := helmaction.NewInstall(cfg)
		install.ChartPathOptions = chartPathOpts
		install.ReleaseName = name
		install.Namespace = namespace
		install.CreateNamespace = true
		install.WaitStrategy = kube.StatusWatcherStrategy
		install.Timeout = 5 * time.Minute
		// The installer owns the whole release: take over fields another manager set before.
		install.ForceConflicts = true
		_, err := install.Run(chartRequested, values)
		return err
	} else if err != nil {
		return err
	}

	upgrade := helmaction.NewUpgrade(cfg)
	upgrade.ChartPathOptions = chartPathOpts
	upgrade.Namespace = namespace
	upgrade.WaitStrategy = kube.StatusWatcherStrategy
	upgrade.Timeout = 5 * time.Minute
	// Server-side apply even when the release was last applied client-side (e.g. by Pulumi's
	// Helm provider): Helm rejects ForceConflicts otherwise.
	upgrade.ServerSideApply = "true"
	upgrade.ForceConflicts = true
	_, err = upgrade.Run(name, chartRequested, values)
	return err
}

// buildValues is deliberately minimal and independent of Pulumi Outputs.
// Kube-state-metrics, SBOM, autoscaling, APM instrumentation, OTel, Windows,
// FIPS, and JMX are out of scope for this POC.
func buildValues(p chartParams, clusterName string, fi *fakeintake.FakeintakeOutput, clusterAgentToken string) map[string]interface{} {
	datadog := map[string]interface{}{
		"apiKey":      p.APIKey,
		"appKey":      p.AppKey,
		"clusterName": clusterName,
		"kubelet": map[string]interface{}{
			"tlsVerify": false,
		},
	}
	clusterAgent := map[string]interface{}{
		"token": clusterAgentToken,
		"image": map[string]interface{}{"tag": p.ClusterAgentVersion},
	}
	if fi != nil {
		datadog["dd_url"] = fi.URL
		datadog["skipSslValidation"] = true

		rcEnv := FakeintakeEnv(fi.URL, p.RCRootJSON)
		datadog["env"] = rcEnv
		clusterAgent["env"] = rcEnv
	}

	values := map[string]interface{}{
		"datadog": datadog,
		"agents": map[string]interface{}{
			"useHostNetwork": true,
			"image":          map[string]interface{}{"tag": p.AgentVersion},
		},
		"clusterAgent": clusterAgent,
	}
	if p.PullSecret != "" {
		// Like the Pulumi Agent component (components/datadog/agent/kubernetes_helm.go).
		pullSecrets := []interface{}{map[string]interface{}{"name": p.PullSecret}}
		for _, section := range []string{"agents", "clusterAgent", "clusterChecksRunner", "otelAgentGateway"} {
			s, _ := values[section].(map[string]interface{})
			if s == nil {
				s = map[string]interface{}{}
				values[section] = s
			}
			image, _ := s["image"].(map[string]interface{})
			if image == nil {
				image = map[string]interface{}{}
				s["image"] = image
			}
			image["pullSecrets"] = pullSecrets
		}
	}
	return values
}

// ApplyImagePullSecret creates or updates in namespace the image pull Secret of the registry credentials
// the runner profile has (E2E_IMAGE_PULL_REGISTRY, _USERNAME and _PASSWORD, comma-separated lists, as for
// the Pulumi Agent component), and returns its name, or "" when the profile has none.
func ApplyImagePullSecret(ctx context.Context, client kubernetes.Interface, namespace string) (string, error) {
	store := runner.GetProfile().ParamStore()
	registry, err := store.GetWithDefault(parameters.ImagePullRegistry, "")
	if err != nil || registry == "" {
		return "", err
	}
	username, err := store.GetWithDefault(parameters.ImagePullUsername, "")
	if err != nil {
		return "", err
	}
	password, err := store.Get(parameters.ImagePullPassword)
	if err != nil {
		return "", fmt.Errorf("resolving the image pull password: %w", err)
	}
	dockerConfig, err := utils.DockerConfigJSON(registry, username, password)
	if err != nil {
		return "", err
	}
	// The release installs in namespace, which may not exist yet.
	ns, err := json.Marshal(&corev1.Namespace{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"}, ObjectMeta: metav1.ObjectMeta{Name: namespace}})
	if err != nil {
		return "", err
	}
	force := true
	applyOpts := metav1.PatchOptions{FieldManager: fieldManager, Force: &force}
	if _, err := client.CoreV1().Namespaces().Patch(ctx, namespace, types.ApplyPatchType, ns, applyOpts); err != nil {
		return "", fmt.Errorf("creating the namespace %s: %w", namespace, err)
	}
	secret := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: utils.DefaultImagePullSecretName, Namespace: namespace},
		Type:       corev1.SecretTypeDockerConfigJson,
		StringData: map[string]string{corev1.DockerConfigJsonKey: dockerConfig},
	}
	b, err := json.Marshal(secret)
	if err != nil {
		return "", err
	}
	if _, err := client.CoreV1().Secrets(namespace).Patch(ctx, secret.Name, types.ApplyPatchType, b, applyOpts); err != nil {
		return "", fmt.Errorf("applying the image pull Secret: %w", err)
	}
	return secret.Name, nil
}

func writeTempFile(pattern, content string) (path string, cleanup func(), err error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", nil, err
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", nil, err
	}
	f.Close()
	return f.Name(), func() { os.Remove(f.Name()) }, nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
