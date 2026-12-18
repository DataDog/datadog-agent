// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !serverless && !(clusterchecks && kubeapiserver && !kubelet && !systemprobechecks)

package setup

func initConfig() {
	cfg := GlobalConfigBuilder()
	InitConfig(cfg)

	sysprobe := GlobalSystemProbeConfigBuilder()
	InitSystemProbeConfig(sysprobe)
}

func fixupInitConfig() {
	ddcfg := Datadog()
	fixupInitCommonConfigComponents(ddcfg)
	fixupInitFullAgentOnlyComponents(ddcfg)
}
