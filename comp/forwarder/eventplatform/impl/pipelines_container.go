// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package eventplatformimpl

import (
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	logshttp "github.com/DataDog/datadog-agent/comp/logs-library/client/http"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func getContainerPipelines() []passthroughPipelineDesc {
	descs := []passthroughPipelineDesc{
		{
			eventType:                     eventplatform.EventTypeContainerLifecycle,
			category:                      "Container",
			contentType:                   logshttp.ProtobufContentType,
			endpointsConfigPrefix:         "container_lifecycle.",
			hostnameEndpointPrefix:        "contlcycle-intake.",
			intakeTrackType:               "contlcycle",
			defaultBatchMaxConcurrentSend: 10,
			defaultBatchMaxContentSize:    constants.DefaultBatchMaxContentSize,
			defaultBatchMaxSize:           constants.DefaultBatchMaxSize,
			defaultInputChanSize:          constants.DefaultInputChanSize,
		},
		{
			eventType:                     eventplatform.EventTypeContainerImages,
			category:                      "Container",
			contentType:                   logshttp.ProtobufContentType,
			endpointsConfigPrefix:         "container_image.",
			hostnameEndpointPrefix:        "contimage-intake.",
			intakeTrackType:               "contimage",
			defaultBatchMaxConcurrentSend: 10,
			defaultBatchMaxContentSize:    constants.DefaultBatchMaxContentSize,
			defaultBatchMaxSize:           constants.DefaultBatchMaxSize,
			defaultInputChanSize:          constants.DefaultInputChanSize,
		},
	}

	if pkgconfigsetup.Datadog().GetBool("kubeactions.enabled") {
		kubeactionsPipeline := passthroughPipelineDesc{
			eventType:                     eventplatform.EventTypeKubeActions,
			category:                      "Kubernetes Actions",
			contentType:                   logshttp.JSONContentType,
			endpointsConfigPrefix:         "kubeactions.forwarder.",
			hostnameEndpointPrefix:        "kubeops-intake.",
			intakeTrackType:               "kubeactions",
			defaultBatchMaxConcurrentSend: 10,
			defaultBatchMaxContentSize:    constants.DefaultBatchMaxContentSize,
			defaultBatchMaxSize:           constants.DefaultBatchMaxSize,
			defaultInputChanSize:          constants.DefaultInputChanSize,
		}
		descs = append(descs, kubeactionsPipeline)
		// TODO(kubeactions): Remove this log once EVP intake is stable
		log.Infof("[KubeActions] EVP pipeline registered: host_prefix=%s, track_type=%s, v2_api=%v",
			kubeactionsPipeline.hostnameEndpointPrefix,
			kubeactionsPipeline.intakeTrackType,
			pkgconfigsetup.Datadog().GetBool("kubeactions.forwarder.use_v2_api"))
	}

	if pkgconfigsetup.Datadog().GetBool("admission_controller.hardening.enabled") {
		descs = append(descs, hardeningPipeline())
	}

	return descs
}

// The workload hardening track and its intake are provisional until CWS-7467
// settles them with the Event Platform team.
const (
	hardeningIntakeTrackType        = "secinfo"
	hardeningHostnameEndpointPrefix = "runtime-security-http-intake.logs."
	hardeningEndpointsConfigPrefix  = "admission_controller.hardening.forwarder."
	// hardeningInputChanSize holds the hourly status events that the leader of
	// a large cluster (about 4,000 Deployments, 3 policies) sends at once.
	hardeningInputChanSize = 20000
)

func hardeningPipeline() passthroughPipelineDesc {
	return passthroughPipelineDesc{
		eventType:                     eventplatform.EventTypeWorkloadHardening,
		category:                      "Workload Hardening",
		contentType:                   logshttp.JSONContentType,
		endpointsConfigPrefix:         hardeningEndpointsConfigPrefix,
		hostnameEndpointPrefix:        hardeningHostnameEndpointPrefix,
		intakeTrackType:               hardeningIntakeTrackType,
		defaultBatchMaxConcurrentSend: 10,
		defaultBatchMaxContentSize:    constants.DefaultBatchMaxContentSize,
		defaultBatchMaxSize:           constants.DefaultBatchMaxSize,
		defaultInputChanSize:          hardeningInputChanSize,
	}
}
