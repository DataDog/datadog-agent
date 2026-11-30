// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package apmimpl implements the DatadogInstrumentation apm handler component.
package apmimpl

import (
	"context"
	"fmt"
	"strings"

	datadoghq "github.com/DataDog/datadog-operator/api/datadoghq/v1alpha1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	apm "github.com/DataDog/datadog-agent/comp/instrumentation/apm/def"
	"github.com/DataDog/datadog-agent/comp/instrumentation/common"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/instrumentation"
	"github.com/DataDog/datadog-agent/pkg/ssi"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
)

const (
	apmReadyConditionType = "APMReady"

	reasonAPMConfigured      = "Configured"
	reasonAPMDeleted         = "Deleted"
	reasonAPMUnsupportedLang = "UnsupportedLanguage"
	reasonAPMInvalidConfig   = "InvalidTracerConfig"
)

// apmHandler translates DatadogInstrumentation APM sections into SSI admission
// webhook configuration.
type apmHandler struct {
	apmStore *common.APMTargetStore
}

// Requires defines the dependencies of the apm handler.
type Requires struct {
	APMTargetStore *common.APMTargetStore
}

// Provides exposes the apm handler component.
type Provides struct {
	Comp apm.Component
	// Handler registers this handler with the controller and admission webhook.
	Handler instrumentation.Handler `group:"instrumentation_handlers"`
}

// NewComponent constructs the apm handler.
func NewComponent(reqs Requires) Provides {
	h := &apmHandler{apmStore: reqs.APMTargetStore}
	return Provides{Comp: h, Handler: h}
}

// Name returns the unique handler name.
func (h *apmHandler) Name() string {
	return "apm"
}

// HasSection reports whether the CR contains APM configuration.
func (h *apmHandler) HasSection(cr *datadoghq.DatadogInstrumentation) bool {
	return cr != nil && cr.Spec.Config.APM != nil
}

// SupportsTarget returns whether APM SSI supports the target kind.
func (h *apmHandler) SupportsTarget(ref autoscalingv2.CrossVersionObjectReference) bool {
	switch ref.Kind {
	case kubernetes.DeploymentKind, kubernetes.DaemonSetKind, kubernetes.StatefulSetKind, kubernetes.CronJobKind, kubernetes.JobKind, kubernetes.RolloutKind:
		return true
	default:
		return false
	}
}

// Validate reports validation errors against spec.config.apm.
func (h *apmHandler) Validate(cr *datadoghq.DatadogInstrumentation) []instrumentation.ValidationError {
	var errs []instrumentation.ValidationError
	for lang := range cr.Spec.Config.APM.TracerVersions {
		if !ssi.IsLanguageSupported(lang) {
			errs = append(errs, instrumentation.ValidationError{
				Type:        apmReadyConditionType,
				Reason:      reasonAPMUnsupportedLang,
				Message:     fmt.Sprintf("unsupported APM tracer language %q", lang),
				Field:       fmt.Sprintf("spec.config.apm.ddTraceVersions[%s]", lang),
				HandlerName: h.Name(),
			})
		}
	}

	for i, envVar := range cr.Spec.Config.APM.TracerConfigs {
		if !strings.HasPrefix(envVar.Name, "DD_") {
			errs = append(errs, instrumentation.ValidationError{
				Type:        apmReadyConditionType,
				Reason:      reasonAPMInvalidConfig,
				Message:     fmt.Sprintf("APM tracer config %q must start with \"DD_\"", envVar.Name),
				Field:       fmt.Sprintf("spec.config.apm.ddTraceConfigs[%d].name", i),
				HandlerName: h.Name(),
			})
		}
	}

	return errs
}

// Handle applies or removes APM configuration in the shared CR store.
func (h *apmHandler) Handle(_ context.Context, event instrumentation.EventType, cr *datadoghq.DatadogInstrumentation) (instrumentation.HandlerStatus, error) {
	if cr == nil {
		return instrumentation.HandlerStatus{
			Type:    apmReadyConditionType,
			Status:  metav1.ConditionUnknown,
			Reason:  "MissingResource",
			Message: "DatadogInstrumentation resource is nil",
		}, nil
	}

	crRef := types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}
	if event == instrumentation.EventDelete {
		h.apmStore.DeleteByCR(crRef)
		return instrumentation.HandlerStatus{
			Type:    apmReadyConditionType,
			Status:  metav1.ConditionTrue,
			Reason:  reasonAPMDeleted,
			Message: fmt.Sprintf("APM settings removed for %s/%s", cr.Spec.TargetRef.Kind, cr.Spec.TargetRef.Name),
		}, nil
	}

	target := ssi.DDICRTarget{
		Kind:      cr.Spec.TargetRef.Kind,
		Namespace: cr.Namespace,
		Name:      cr.Spec.TargetRef.Name,
	}
	config := ddiAPMConfigFromCR(crRef, cr.Spec.Config.APM)
	h.apmStore.UpsertTarget(target, config)

	return instrumentation.HandlerStatus{
		Type:    apmReadyConditionType,
		Status:  metav1.ConditionTrue,
		Reason:  reasonAPMConfigured,
		Message: fmt.Sprintf("APM settings configured for %s/%s; restart the workload to apply them", cr.Spec.TargetRef.Kind, cr.Spec.TargetRef.Name),
	}, nil
}

func ddiAPMConfigFromCR(crRef types.NamespacedName, apm *datadoghq.DatadogInstrumentationAPMConfig) ssi.DDIAPMConfig {
	config := ssi.DDIAPMConfig{
		CR:      crRef,
		Enabled: apm.Enabled,
	}
	if len(apm.TracerVersions) > 0 {
		config.TracerVersions = make(map[string]string, len(apm.TracerVersions))
		for lang, version := range apm.TracerVersions {
			config.TracerVersions[lang] = version
		}
	}
	if len(apm.TracerConfigs) > 0 {
		config.TracerConfigs = append([]corev1.EnvVar(nil), apm.TracerConfigs...)
	}
	return config
}
