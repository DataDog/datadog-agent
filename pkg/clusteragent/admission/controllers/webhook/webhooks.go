// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package webhook

import (
	"fmt"
	"time"

	admiv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/dynamic/dynamicinformer"

	"github.com/DataDog/datadog-agent/cmd/cluster-agent/admission"
	demultiplexer "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/def"
	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/common"
	agentsidecar "github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/agent_sidecar"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/appsec"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation/libraryinjection"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoscaling"
	configWebhook "github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/config"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/cwsinstrumentation"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/ncclprofiler"
	admspot "github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/spot"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/tagsfromlabels"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/validate/datadoginstrumentation"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/validate/kubernetesadmissionevents"
	clusterspot "github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/cluster/spot"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/workload"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/instrumentation"
	rcclient "github.com/DataDog/datadog-agent/pkg/config/remote/client"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	kubecommon "github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Webhook represents an admission webhook
type Webhook interface {
	// Name returns the name of the webhook
	Name() string
	// WebhookType Type returns the type of the webhook
	WebhookType() common.WebhookType
	// IsEnabled returns whether the webhook is enabled
	IsEnabled() bool
	// Endpoint returns the endpoint of the webhook
	Endpoint() string
	// Resources returns the kubernetes resources for which the webhook should be invoked.
	Resources() []common.WebhookResourceRule
	// Operations returns the operations on the resources specified for which
	// the webhook should be invoked
	Operations() []admiv1.OperationType
	// LabelSelectors returns the label selectors that specify when the webhook
	// should be invoked
	LabelSelectors(useNamespaceSelector bool) (namespaceSelector *metav1.LabelSelector, objectSelector *metav1.LabelSelector)
	// MatchConditions returns the Match Conditions used for fine-grained
	// request filtering
	MatchConditions() []admiv1.MatchCondition
	// WebhookFunc runs the logic of the webhook and returns the admission response
	WebhookFunc() admission.WebhookFunc
	// Timeout returns the timeout for the webhook
	Timeout() int32
}

// generateWebhooks returns the list of webhooks. The order of the webhooks returned
// is the order in which they will be executed. For now, the only restriction is that
// the agent sidecar webhook needs to go after the configWebhook one.
// The reason is that the volume mount for the APM socket added by the configWebhook webhook
// doesn't always work on Fargate (one of the envs where we use an agent sidecar), and
// the agent sidecar webhook needs to remove it.
func (c *Controller) generateWebhooks(datadogConfig config.Component, wmeta workloadmeta.Component, rcClient *rcclient.Client, demultiplexer demultiplexer.Component, pp workload.PodPatcher, sh clusterspot.PodHandler, filterStore workloadfilter.Component, handlers []instrumentation.Handler, informerFactory dynamicinformer.DynamicSharedInformerFactory, csiDriverWatcher libraryinjection.CSIDriverWatcher, ddiTargets autoinstrumentation.DDITargetProvider) []Webhook {
	var webhooks []Webhook
	var validatingWebhooks []Webhook

	// Add Validating webhooks.
	if c.config.isValidationEnabled() {
		validatingWebhooks = []Webhook{
			kubernetesadmissionevents.NewWebhook(datadogConfig, demultiplexer, c.config.supportsMatchConditions()),
			datadoginstrumentation.NewWebhook(datadogConfig, handlers, informerFactory),
		}
		webhooks = append(webhooks, validatingWebhooks...)
	}

	// Skip mutating webhooks if the mutation feature is disabled.
	if !c.config.isMutationEnabled() {
		return webhooks
	}

	// Setup config webhook.
	configWebhook, err := generateConfigWebhook(datadogConfig)
	if err != nil {
		log.Errorf("failed to register config webhook: %v", err)
	} else {
		webhooks = append(webhooks, configWebhook)
	}

	// Setup tags from labels webhook.
	tagsWebhook, err := generateTagsFromLabelsWebhook(datadogConfig)
	if err != nil {
		log.Errorf("failed to register tags from labels webhook: %v", err)
	} else {
		webhooks = append(webhooks, tagsWebhook)
	}

	// Setup agents sidecar webhook.
	agentsWebhook := agentsidecar.NewWebhook(datadogConfig)
	webhooks = append(webhooks, agentsWebhook)

	// Setup autoscaling webhook.
	autoscalingWebhook := autoscaling.NewWebhook(pp, datadogConfig)
	webhooks = append(webhooks, autoscalingWebhook)

	// Setup spot scheduling webhook.
	spotWebhook := admspot.NewWebhook(datadogConfig, sh)
	webhooks = append(webhooks, spotWebhook)

	// Setup appsec proxy webhook.
	appsecWebhook := appsec.NewWebhook(datadogConfig)
	webhooks = append(webhooks, appsecWebhook)

	// Fetch Kubernetes server version once for SSI feature gating.
	var serverVersion *version.Info
	if c.clientSet != nil {
		if sv, err := kubecommon.KubeServerVersion(c.clientSet.Discovery(), 10*time.Second); err != nil {
			log.Warnf("Failed to get Kubernetes server version for SSI feature gating: %v", err)
		} else {
			serverVersion = sv
		}
	}
	isOpenShift := false
	if apiCl, err := apiserver.GetAPIClient(); err != nil {
		log.Warnf("Failed to get the apiserver client to detect OpenShift: %v", err)
	} else {
		isOpenShift = apiCl.DetectOpenShiftAPILevel() != apiserver.NotOpenShift
	}

	var apmRCClient autoinstrumentation.RemoteConfigClient
	if rcClient != nil {
		apmRCClient = rcClient
	}

	// Setup APM Instrumentation webhook. APM Instrumentation webhook needs to be registered after the config webhook.
	apmWebhook, err := autoinstrumentation.NewAutoInstrumentation(datadogConfig, wmeta, serverVersion, isOpenShift, csiDriverWatcher, apmRCClient, ddiTargets)
	if err != nil {
		log.Errorf("failed to register APM Instrumentation webhook: %v", err)
	} else {
		webhooks = append(webhooks, apmWebhook)
	}

	isCWSInstrumentationEnabled := datadogConfig.GetBool("admission_controller.cws_instrumentation.enabled")
	if isCWSInstrumentationEnabled {
		cws, err := cwsinstrumentation.NewCWSInstrumentation(wmeta, datadogConfig, filterStore)
		if err == nil {
			webhooks = append(webhooks, cws.WebhookForPods(), cws.WebhookForCommands())
		} else {
			log.Errorf("failed to register CWS Instrumentation webhook: %v", err)
		}
	}

	// Setup NCCL profiler injection webhook.
	ncclWebhook := ncclprofiler.NewWebhook(datadogConfig)
	webhooks = append(webhooks, ncclWebhook)

	return webhooks
}

func generateConfigWebhook(datadogConfig config.Component) (*configWebhook.Webhook, error) {
	filter, err := configWebhook.NewFilter(datadogConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create config filter: %v", err)
	}
	mutatorCfg := configWebhook.NewMutatorConfig(datadogConfig)
	mutator := configWebhook.NewMutator(mutatorCfg, filter)
	return configWebhook.NewWebhook(datadogConfig, mutator), nil
}

func generateTagsFromLabelsWebhook(datadogConfig config.Component) (*tagsfromlabels.Webhook, error) {
	filter, err := tagsfromlabels.NewFilter(datadogConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create tags from labels filter: %v", err)
	}
	mutator := tagsfromlabels.NewMutator(tagsfromlabels.NewMutatorConfig(datadogConfig), filter)
	return tagsfromlabels.NewWebhook(datadogConfig, mutator), nil
}
