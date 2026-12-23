// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build functionaltests

// Package tests holds tests related files
package tests

import (
	"reflect"
	"time"

	"github.com/DataDog/datadog-agent/pkg/security/resolvers/tags"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

type testOpts struct {
	disableFilters                          bool
	disableApprovers                        bool
	disableEnvVarsResolution                bool
	enableSecurityProfile                   bool
	securityProfileNodeEvictionTimeout      time.Duration
	securityProfileSampleRefreshPeriod      time.Duration
	securityProfileMaxImageTags             int
	enableAnomalyDetection                  bool
	anomalyDetectionEventCooldown           time.Duration
	anomalyDetectionPerImageTag             bool
	workloadProfileStorageDir               string
	workloadProfilePersistencePeriod        time.Duration
	workloadProfileEventTypes               []string
	workloadProfileDifferentiateArgs        bool
	profilingStartupDelay                   time.Duration
	profileReportingWaitPersistence         bool
	eventSamplingOpenRateUnlimited          bool
	eventSamplingOpenEnabled                *bool
	eventSamplingConnectEnabled             *bool
	eventSamplingBindEnabled                *bool
	eventSamplingBindRate                   *int
	eventSamplingBindThreshold              *int
	eventSamplingDynamicEnabled             *bool
	eventStreamBufferSize                   int
	disableEventSampling                    bool
	disableDiscarders                       bool
	disableERPCDentryResolution             bool
	disableMapDentryResolution              bool
	envsWithValue                           []string
	disableRuntimeSecurity                  bool
	enableSBOM                              bool
	enableHostSBOM                          bool
	enableSBOMUsage                         bool
	preStartCallback                        func(test *testModule)
	tagger                                  tags.Tagger
	ruleMatchHandler                        func(*testModule, *model.Event, *rules.Rule)
	enableFIM                               bool // only valid on windows
	networkIngressEnabled                   bool
	networkRawPacketEnabled                 bool
	networkTCXEnabled                       bool
	disableOnDemandRateLimiter              bool
	ebpfLessEnabled                         bool
	dontWaitEBPFLessClient                  bool
	enforcementExcludeBinary                string
	enforcementDisarmerContainerEnabled     bool
	enforcementDisarmerContainerMaxAllowed  int
	enforcementDisarmerContainerPeriod      time.Duration
	enforcementDisarmerExecutableEnabled    bool
	enforcementDisarmerExecutableMaxAllowed int
	enforcementDisarmerExecutablePeriod     time.Duration
	eventServerRetention                    time.Duration
	discardRuntime                          bool
	enableSelfTests                         bool
	networkFlowMonitorEnabled               bool
	dnsPort                                 uint16
	capabilitiesMonitoringEnabled           bool
	capabilitiesMonitoringPeriod            time.Duration
	captureAllSyscallErrorsEnabled          bool
}

type dynamicTestOpts struct {
	testDir                  string
	disableAbnormalPathCheck bool
	disableBundledRules      bool
}

type tmOpts struct {
	staticOpts  testOpts
	dynamicOpts dynamicTestOpts
	forceReload bool

	// staticOptsSet distinguishes "no static opts" from "the default config,
	// explicitly": an empty testOpts is a legitimate config, so the zero value
	// of staticOpts cannot answer that on its own.
	staticOptsSet bool
}

type optFunc = func(opts *tmOpts)

// withStaticOpts supplies the config for this newTestModule call, for a config
// only knowable at run time; it pairs with declareInlineConfig. Prefer
// declaring it next to the test function (testdecl.go), which lets the test
// share a module with the others using the same config.
func withStaticOpts(opts testOpts) optFunc {
	return func(tmo *tmOpts) {
		tmo.staticOpts = opts
		tmo.staticOptsSet = true
	}
}

func withDynamicOpts(opts dynamicTestOpts) optFunc {
	return func(tmo *tmOpts) {
		tmo.dynamicOpts = opts
	}
}

func withForceReload() optFunc {
	return func(tmo *tmOpts) {
		tmo.forceReload = true
	}
}

func (to testOpts) Equal(opts testOpts) bool {
	return reflect.DeepEqual(to, opts)
}
