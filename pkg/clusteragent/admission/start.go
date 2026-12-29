// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package admission implements the admission controller managed by the Cluster Agent.
package admission

import (
	"context"
	"time"

	demultiplexer "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/def"
	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	healthplatformdef "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/controllers/secret"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/controllers/webhook"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation/libraryinjection"
	admprobe "github.com/DataDog/datadog-agent/pkg/clusteragent/admission/probe"
	clusterspot "github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/cluster/spot"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/workload"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/instrumentation"
	rcclient "github.com/DataDog/datadog-agent/pkg/config/remote/client"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common/namespace"
	"github.com/DataDog/datadog-agent/pkg/util/log"

	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

// ControllerContext holds necessary context for the admission controllers
type ControllerContext struct {
	// MainCtx is cancelled at shutdown, before leader election stops.
	MainCtx                      context.Context
	StartupCtx                   context.Context
	LeadershipStateSubscribeFunc func() (notifChan <-chan struct{}, isLeaderFunc func() bool)
	SecretInformers              informers.SharedInformerFactory
	ValidatingInformers          informers.SharedInformerFactory
	MutatingInformers            informers.SharedInformerFactory
	DynamicInformer              dynamicinformer.DynamicSharedInformerFactory
	Client                       kubernetes.Interface
	StopCh                       chan struct{}
	Demultiplexer                demultiplexer.Component
	FilterStore                  workloadfilter.Component
	InstrumentationHandlers      []instrumentation.Handler
	CSIDriverWatcher             libraryinjection.CSIDriverWatcher
	DDITargets                   autoinstrumentation.DDITargetProvider
	RcClient                     *rcclient.Client
}

// StartControllers starts the secret and webhook controllers
func StartControllers(ctx ControllerContext, datadogConfig config.Component, wmeta workloadmeta.Component, pp workload.PodPatcher, sh clusterspot.PodHandler, healthPlatform healthplatformdef.Component) ([]webhook.Webhook, error) {
	var webhooks []webhook.Webhook

	if !datadogConfig.GetBool("admission_controller.enabled") {
		log.Info("Admission controller is disabled")
		return webhooks, nil
	}

	// Subscribe twice to get separate notification channels for each controller
	// This ensures both controllers receive leadership change notifications
	notifChanSecret, isLeaderFunc := ctx.LeadershipStateSubscribeFunc()
	notifChanWebhook, _ := ctx.LeadershipStateSubscribeFunc()

	certConfig := secret.NewCertConfig(
		datadogConfig.GetDuration("admission_controller.certificate.expiration_threshold")*time.Hour,
		datadogConfig.GetDuration("admission_controller.certificate.validity_bound")*time.Hour)
	secretConfig := secret.NewConfig(
		namespace.GetResourcesNamespace(),
		datadogConfig.GetString("admission_controller.certificate.secret_name"),
		datadogConfig.GetString("admission_controller.service_name"),
		certConfig)
	secretController := secret.NewController(
		ctx.Client,
		ctx.SecretInformers.Core().V1().Secrets(),
		isLeaderFunc,
		notifChanSecret,
		secretConfig,
	)

	features, err := discoverAPIServerFeatures(ctx.StartupCtx, ctx.Client.Discovery())
	if err != nil {
		return webhooks, err
	}

	webhookConfig := webhook.NewConfig(features.v1Enabled, features.nsSelectorEnabled, features.matchConditionsSupported, datadogConfig)
	webhookController := webhook.NewController(
		ctx.Client,
		ctx.SecretInformers.Core().V1().Secrets(),
		ctx.ValidatingInformers.Admissionregistration(),
		ctx.MutatingInformers.Admissionregistration(),
		isLeaderFunc,
		notifChanWebhook,
		webhookConfig,
		wmeta,
		pp,
		sh,
		datadogConfig,
		ctx.RcClient,
		ctx.Demultiplexer,
		ctx.FilterStore,
		ctx.InstrumentationHandlers,
		ctx.DynamicInformer,
		ctx.CSIDriverWatcher,
		ctx.DDITargets,
	)

	go secretController.Run(ctx.StopCh)
	go webhookController.Run(ctx.StopCh)

	validatingStopCh := make(chan struct{})
	validatingSyncFailed := make(chan struct{})
	go func() {
		select {
		case <-ctx.StopCh:
		case <-validatingSyncFailed:
		}
		close(validatingStopCh)
	}()

	ctx.SecretInformers.Start(ctx.StopCh)
	ctx.ValidatingInformers.Start(validatingStopCh)
	ctx.MutatingInformers.Start(ctx.StopCh)

	informers := map[apiserver.InformerName]cache.SharedInformer{
		apiserver.SecretsInformer: ctx.SecretInformers.Core().V1().Secrets().Informer(),
	}

	if features.v1Enabled {
		informers[apiserver.ValidatingWebhooksInformer] = ctx.ValidatingInformers.Admissionregistration().V1().ValidatingWebhookConfigurations().Informer()
		informers[apiserver.MutatingWebhooksInformer] = ctx.MutatingInformers.Admissionregistration().V1().MutatingWebhookConfigurations().Informer()
		getValidatingWebhookStatus = getValidatingWebhookStatusV1
		getMutatingWebhookStatus = getMutatingWebhookStatusV1
	} else {
		informers[apiserver.ValidatingWebhooksInformer] = ctx.ValidatingInformers.Admissionregistration().V1beta1().ValidatingWebhookConfigurations().Informer()
		informers[apiserver.MutatingWebhooksInformer] = ctx.MutatingInformers.Admissionregistration().V1beta1().MutatingWebhookConfigurations().Informer()
		getValidatingWebhookStatus = getValidatingWebhookStatusV1beta1
		getMutatingWebhookStatus = getMutatingWebhookStatusV1beta1
	}

	webhooks = append(webhooks, webhookController.EnabledWebhooks()...)

	if datadogConfig.GetBool("admission_controller.probe.enabled") {
		admissionProbe := admprobe.New(ctx.Client, isLeaderFunc, namespace.GetResourcesNamespace(), datadogConfig, healthPlatform)
		setProbe(admissionProbe)
		// Cancelled before leadership is released, so shutdown is not seen as a leadership loss.
		parentCtx := ctx.MainCtx
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		probeCtx, probeCancel := context.WithCancel(parentCtx)
		go func() {
			<-ctx.StopCh
			probeCancel()
		}()
		go admissionProbe.Run(probeCtx)
	}

	// The controllers keep waiting for their caches after a sync timeout, so the
	// webhook server is still started.
	syncErrs := apiserver.SyncInformersReturnErrors(informers, 0)
	if syncErrs[apiserver.ValidatingWebhooksInformer] != nil {
		log.Debugf("Stopping the %s informer", apiserver.ValidatingWebhooksInformer)
		close(validatingSyncFailed)
	}

	return webhooks, nil
}
