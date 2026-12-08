// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package autoinstrumentation

import (
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/dynamic"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/metrics"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation/annotation"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation/imageresolver"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation/libraryinjection"
	mutatecommon "github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/common"
	"github.com/DataDog/datadog-agent/pkg/ssi"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/dd-policy-engine/go/policies"
)

const (
	// AppliedTargetEnvVar is the environment variable that contains the JSON of the target that was applied to the pod.
	AppliedTargetEnvVar = "DD_INSTRUMENTATION_APPLIED_TARGET"
	// AppliedPolicyEnvVar is the environment variable that contains the compact JSON of the policy that was applied to the pod.
	AppliedPolicyEnvVar = "DD_INSTRUMENTATION_APPLIED_POLICY"
)

// injectionResolution is the complete resolution consumed by TargetMutator. The
// selected configuration and SSI mode can originate from different sources.
type injectionResolution struct {
	plan       *injectionPlan
	isSSI      bool
	selectedBy injectionSourceName
	additions  []*injectionPlan
}

// TargetMutator is an autoinstrumentation mutator that filters pods based on the target based workload selection.
type TargetMutator struct {
	core                          *mutatorCore
	securityClientLibraryMutator  containerMutator
	profilingClientLibraryMutator containerMutator
	disabledNamespaces            map[string]struct{}
	sources                       []injectionSourceEntry
	remoteSource                  *remotePolicySource
}

// NewTargetMutator creates a new mutator for target based workload selection. We convert the targets to a more
// efficient internal format for quick lookups. When on-demand instrumentation is enabled and rcClient is non-nil, the
// mutator also subscribes to remote-config SSI policies, which override matching static targets.
func NewTargetMutator(config *Config, wmeta workloadmeta.Component, imageResolver imageresolver.Resolver, csiDriverWatcher libraryinjection.CSIDriverWatcher, rcClient RemoteConfigClient, ddiTargets DDITargetProvider) (*TargetMutator, error) {
	defaultLibraries := getAllLatestDefaultLibraries(config.containerRegistry)
	disabledNamespaces := make(map[string]struct{}, len(config.Instrumentation.DisabledNamespaces))
	for _, namespace := range config.Instrumentation.DisabledNamespaces {
		disabledNamespaces[namespace] = struct{}{}
	}

	var targets []Target
	if config.Instrumentation.Enabled {
		targets = config.Instrumentation.Targets
		if len(targets) == 0 && len(config.Instrumentation.EnabledNamespaces) > 0 {
			targets = append(targets, createDefaultTarget(config.Instrumentation.EnabledNamespaces, config.Instrumentation.LibVersions))
		}
	}
	staticSource, err := newStaticPolicySource(config, targets, defaultLibraries, wmeta)
	if err != nil {
		return nil, err
	}
	fallback, err := buildInjectionPlans(config, []Target{createDefaultTarget(nil, config.Instrumentation.LibVersions)}, defaultLibraries)
	if err != nil {
		return nil, err
	}
	var gpuTargets []Target
	if config.gpuTarget != nil {
		gpuTargets = append(gpuTargets, *config.gpuTarget)
	}
	gpuSource, err := newStaticPolicySource(config, gpuTargets, defaultLibraries, wmeta)
	if err != nil {
		return nil, err
	}
	var apmBasicTargets []Target
	if config.apmBasicTarget != nil {
		apmBasicTargets = append(apmBasicTargets, *config.apmBasicTarget)
	}
	apmBasicSource, err := newStaticPolicySource(config, apmBasicTargets, defaultLibraries, wmeta)
	if err != nil {
		return nil, err
	}

	annotationSource := &annotationSource{
		containerRegistry: config.containerRegistry,
		defaultLibraries:  defaultLibraries,
		mutateUnlabelled:  config.mutateUnlabelled,
	}
	ddiSource := &ddiSource{
		provider:          ddiTargets,
		containerRegistry: config.containerRegistry,
		defaultLibraries:  defaultLibraries,
	}
	remoteSource := &remotePolicySource{
		config:           config,
		wmeta:            wmeta,
		defaultLibraries: defaultLibraries,
	}
	injectAllSource := &injectAllSource{
		enabled: config.Instrumentation.Enabled,
		plan:    &fallback[0],
		static:  staticSource,
		remote:  &remoteSource.current,
	}

	m := &TargetMutator{
		core:                          newMutatorCore(config, wmeta, imageResolver, csiDriverWatcher),
		securityClientLibraryMutator:  config.securityClientLibraryMutator,
		profilingClientLibraryMutator: config.profilingClientLibraryMutator,
		disabledNamespaces:            disabledNamespaces,
		remoteSource:                  remoteSource,
		// This is the single declaration of source precedence. Sources remain
		// in the list and decide for themselves to pass or inject.
		sources: []injectionSourceEntry{
			{name: injectionSourceAnnotation, source: annotationSource},
			{name: injectionSourceDatadogInstrumentation, determinesSSIMode: true, source: ddiSource},
			{name: injectionSourceOTelOperator, source: otelOperatorSource{}},
			{name: injectionSourceRemoteConfig, determinesSSIMode: true, source: remoteSource},
			{name: injectionSourceGPU, determinesSSIMode: true, source: gpuSource},
			{name: injectionSourceAPMBasic, determinesSSIMode: true, additive: true, source: apmBasicSource},
			{name: injectionSourceStatic, determinesSSIMode: true, source: staticSource},
			{name: injectionSourceInjectAll, determinesSSIMode: true, source: injectAllSource},
		},
	}

	// On-demand instrumentation is the local gate for remote-config SSI
	// policies. subscribeRemoteConfig is a no-op when rcClient is nil (e.g. in
	// tests or when remote config is disabled).
	if config.Instrumentation.OnDemand {
		m.subscribeRemoteConfig(rcClient)
	}

	return m, nil
}

// SetRemotePolicies updates the policies owned by the permanent RC source.
func (m *TargetMutator) SetRemotePolicies(ps []policies.Policy) error {
	return m.remoteSource.setPolicies(ps)
}

// ClearRemotePolicies drops remote-config policies from the RC source.
func (m *TargetMutator) ClearRemotePolicies() {
	m.remoteSource.clearPolicies()
}

// MutatePod mutates the pod if it matches the target based workload selection or has the appropriate annotations.
func (m *TargetMutator) MutatePod(pod *corev1.Pod, ns string, _ dynamic.Interface) (bool, error) {
	log.Debugf("Mutating pod in target mutator %q", mutatecommon.PodString(pod))

	// Sanitize input.
	if pod == nil {
		return false, errors.New(metrics.InvalidInput)
	}
	// A pod with no eligible application containers needs no shared injection resources either.
	hasEligibleContainer := false
	for i := range pod.Spec.Containers {
		if m.core.config.containerFilter == nil || m.core.config.containerFilter(&pod.Spec.Containers[i]) {
			hasEligibleContainer = true
			break
		}
	}
	if !hasEligibleContainer {
		return false, nil
	}

	if pod.Namespace == "" {
		pod.Namespace = ns
	}

	log.Debugf("Mutating pod in target mutator %q", mutatecommon.PodString(pod))

	// The admission can be re-run for the same pod (e.g. webhook reinvocation triggered by another
	// mutating webhook, as happens on GKE Autopilot). Fast return if we injected the library
	// already, otherwise we would mutate the pod a second time and, for instance, append the
	// injector to LD_PRELOAD twice.
	//
	// The instrumentation volume is added by every injection mode (init_container, image_volume and
	// CSI), so checking for it guards all modes. The CSI mode in particular has no init container,
	// so the per-init-container checks below would miss it.
	if containsVolume(pod, libraryinjection.InstrumentationVolumeName) {
		log.Debugf("Instrumentation volume %q already exists in pod %q", libraryinjection.InstrumentationVolumeName, mutatecommon.PodString(pod))
		return false, nil
	}
	// Check for the init_container mode's per-language init containers.
	for _, supportedLang := range ssi.SupportedLanguages {
		lang := language(supportedLang)
		if containsInitContainer(pod, initContainerName(lang)) {
			log.Debugf("Init container %q already exists in pod %q", initContainerName(lang), mutatecommon.PodString(pod))
			return false, nil
		}
	}
	// Check for the image_volume mode's init container.
	if containsInitContainer(pod, libraryinjection.InjectLDPreloadInitContainerName) {
		log.Debugf("Init container %q already exists in pod %q", libraryinjection.InjectLDPreloadInitContainerName, mutatecommon.PodString(pod))
		return false, nil
	}

	resolved := m.resolveTarget(pod)
	if resolved == nil {
		return false, nil
	}
	annotation.Set(pod, annotation.InjectionSource, string(resolved.selectedBy))

	injection := resolved.plan
	if injection.blocked {
		if injection.skipReason != "" {
			log.Debugf("Skipping APM library injection for pod %s: %s", mutatecommon.PodString(pod), injection.skipReason)
			annotation.Set(pod, annotation.InjectionStatus, annotation.InjectionStatusSkipped)
			annotation.Set(pod, annotation.InjectionError, injection.skipReason)
			return false, nil
		}
		annotation.Set(pod, annotation.AppliedConfig, injection.appliedMetadataJSON)
		annotation.Set(pod, annotation.InjectionStatus, annotation.InjectionStatusBlocked)
		return false, nil
	}
	extracted := m.core.initExtractedLibInfo(pod, resolved.isSSI).withLibs(injection.libraries)

	// Language detection is an SSI-only fallback when the selected configuration
	// uses the default libraries.
	if resolved.isSSI && injection.languageDetectionEligible {
		extractedLanguageDetection, usingLanguageDetection := extracted.useLanguageDetectionLibs()
		if usingLanguageDetection {
			extracted = extractedLanguageDetection
		}
	}
	// After language detection, which replaces the library list.
	if len(resolved.additions) > 0 {
		extracted = extracted.withLibs(withAddedLibraries(extracted.libs, resolved.additions))
	}

	// Add the configuration for the security client library.
	if err := m.core.mutatePodContainers(pod, m.securityClientLibraryMutator, true); err != nil {
		return false, fmt.Errorf("error mutating pod for security client: %w", err)
	}

	// Add the configuration for profiling.
	if err := m.core.mutatePodContainers(pod, m.profilingClientLibraryMutator, true); err != nil {
		return false, fmt.Errorf("error mutating pod for profiling client: %w", err)
	}

	// Inject the tracer configs. We do this before lib injection to ensure DD_SERVICE is set if the user configures it
	// in the target.
	for _, envVar := range injection.tracerEnvVars {
		_ = m.core.mutatePodContainers(pod, envVarMutator(envVar), true)
	}
	// After the plan's configs, so the plan wins on a shared name.
	for _, addition := range resolved.additions {
		for _, envVar := range addition.tracerEnvVars {
			_ = m.core.mutatePodContainers(pod, envVarMutator(envVar), true)
		}
	}

	// Inject the libraries.
	err := m.core.injectTracers(pod, extracted)
	if err != nil {
		return false, fmt.Errorf("error injecting libraries: %w", err)
	}

	// Annotation-based injection has no applied target/policy metadata.
	if injection.appliedMetadataJSON != "" {
		m.addAppliedMetadata(pod, resolved)
	}
	return true, nil
}

func (m *TargetMutator) addAppliedMetadata(pod *corev1.Pod, resolved *injectionResolution) {
	injection := resolved.plan
	envVarName := AppliedTargetEnvVar
	if resolved.selectedBy == injectionSourceRemoteConfig {
		envVarName = AppliedPolicyEnvVar
	}

	_ = m.core.mutatePodContainers(pod, envVarMutator(corev1.EnvVar{
		Name:  envVarName,
		Value: injection.appliedMetadataJSON,
	}), true)
	annotation.Set(pod, annotation.AppliedConfig, injection.appliedMetadataJSON)
}

// ShouldMutatePod determines if a pod would be mutated by the target mutator. It is used by other webhook mutators as
// a filter.
func (m *TargetMutator) ShouldMutatePod(pod *corev1.Pod) bool {
	return m.getTarget(pod) != nil
}

// getTarget returns an injectable resolution. A remote-config denial or a veto
// is not injectable, but resolveTarget still exposes it so MutatePod can record
// why on the pod.
func (m *TargetMutator) getTarget(pod *corev1.Pod) *injectionResolution {
	resolved := m.resolveTarget(pod)
	if resolved != nil && resolved.plan.blocked {
		return nil
	}
	return resolved
}

// resolveTarget resolves both the injection plan and whether the pod is in SSI
// mode. The first decisive source selects the plan. The first decisive SSI
// source independently selects the mode so annotations can override libraries
// without hiding an underlying SSI match. A veto turns the injection the next
// decisive source would select into a skip.
func (m *TargetMutator) resolveTarget(pod *corev1.Pod) *injectionResolution {

	if _, disabled := m.disabledNamespaces[pod.Namespace]; disabled {
		return nil
	}

	if m.remoteSource != nil {
		m.remoteSource.mu.RLock()
		defer m.remoteSource.mu.RUnlock()
	}

	var selected sourceResult
	var selectedBy injectionSourceName
	selectionDecided := false
	ssiDecided := false
	isSSI := false
	var veto *sourceResult
	var vetoBy injectionSourceName

	for _, entry := range m.sources {
		if entry.additive {
			continue
		}
		result := entry.source.resolve(pod)
		// An abstaining source has no matching plan, so move on to the next.
		if result.action == sourcePass {
			continue
		}

		if result.action == sourceVeto {
			if !selectionDecided {
				veto, vetoBy = &result, entry.name
			}
			continue
		}
		if veto != nil && !selectionDecided && result.action == sourceInject {
			selected, selectedBy, selectionDecided = *veto, vetoBy, true
			break
		}

		// The first decisive source selects the plan; a deny blocks fallback.
		if !selectionDecided {
			selected = result
			selectedBy = entry.name
			selectionDecided = true
			if result.action == sourceDeny {
				break
			}
		}

		// An annotation can select libraries without deciding SSI mode, so the
		// first decisive SSI source may supply only the mode.
		if entry.determinesSSIMode {
			isSSI = result.action == sourceInject
			ssiDecided = true
			break
		}

		// Only annotation selection needs evaluation to continue for SSI mode.
		if selectedBy != injectionSourceAnnotation {
			break
		}
	}

	if !selectionDecided {
		return m.resolveAdditive(pod, nil, false)
	}
	if selected.plan == nil {
		return nil
	}

	resolved := &injectionResolution{
		plan:       selected.plan,
		isSSI:      isSSI,
		selectedBy: selectedBy,
	}
	// A denial also blocks additive sources. An SSI source can deny after an
	// annotation selected the libraries: the annotation still applies.
	ssiDenied := ssiDecided && !isSSI
	if selected.action == sourceDeny || selected.plan.blocked || ssiDenied {
		return resolved
	}
	return m.resolveAdditive(pod, resolved, ssiDecided)
}

func (m *TargetMutator) resolveAdditive(pod *corev1.Pod, resolved *injectionResolution, ssiDecided bool) *injectionResolution {
	for _, entry := range m.sources {
		if !entry.additive {
			continue
		}
		result := entry.source.resolve(pod)
		if result.action != sourceInject {
			continue
		}
		if resolved == nil {
			resolved = &injectionResolution{plan: result.plan, isSSI: entry.determinesSSIMode, selectedBy: entry.name}
			ssiDecided = entry.determinesSSIMode
			continue
		}
		if entry.determinesSSIMode && !ssiDecided {
			resolved.isSSI = true
			ssiDecided = true
		}
		// Its configs would retarget the plan's own library, e.g. switch GPU's dd-trace-c to RED metrics only.
		if sharesLanguage(resolved.plan.libraries, result.plan.libraries) {
			continue
		}
		resolved.additions = append(resolved.additions, result.plan)
	}
	return resolved
}

func injectsLanguage(libs []libInfo, lang language) bool {
	return slices.ContainsFunc(libs, func(l libInfo) bool { return l.lang == lang })
}

func sharesLanguage(libs, other []libInfo) bool {
	return slices.ContainsFunc(other, func(l libInfo) bool { return injectsLanguage(libs, l.lang) })
}

// withAddedLibraries copies libs: they may alias a plan shared across pods.
func withAddedLibraries(libs []libInfo, additions []*injectionPlan) []libInfo {
	merged := slices.Clone(libs)
	for _, addition := range additions {
		for _, lib := range addition.libraries {
			if !injectsLanguage(merged, lib.lang) {
				merged = append(merged, lib)
			}
		}
	}
	return merged
}

func containsInitContainer(pod *corev1.Pod, initContainerName string) bool {
	for _, container := range pod.Spec.InitContainers {
		if container.Name == initContainerName {
			return true
		}
	}

	return false
}

func containsVolume(pod *corev1.Pod, volumeName string) bool {
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == volumeName {
			return true
		}
	}

	return false
}
