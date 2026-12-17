// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// This combination of build tags ensures that this file is only included Agents that are not the Cluster Agent
//go:build !(clusterchecks && kubeapiserver)

// Package commonchecks contains shared checks for multiple agent components
package commonchecks

import (
	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/flare"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	ndmrcconfig "github.com/DataDog/datadog-agent/comp/ndm/rcconfig/def"
	networkconfigmanagement "github.com/DataDog/datadog-agent/comp/networkconfigmanagement/def"
	traceroute "github.com/DataDog/datadog-agent/comp/networkpath/traceroute/def"
	rcclient "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/def"
	snmpscanmanager "github.com/DataDog/datadog-agent/comp/snmpscanmanager/def"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	corecheckLoader "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/agentprofiling"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cloud/hostinfo"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/helm"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/ksm"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/kubernetesapiserver"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/containerimage"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/containerlifecycle"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/containers/containerd"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/containers/cri"
	csidriver "github.com/DataDog/datadog-agent/pkg/collector/corechecks/containers/csi_driver"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/containers/docker"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/containers/generic"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/containers/kata"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/containers/kubelet"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/embed/apm"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/embed/process"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu"
	amdgpu "github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/amd"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/nccl"
	tpugpu "github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/tpu"
	trainiumgpu "github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/trainium"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/net/network"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/net/networkv2"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/net/ntp"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/net/wlan"
	ciscosdwan "github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/cisco-sdwan"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/versa"
	ncm "github.com/DataDog/datadog-agent/pkg/collector/corechecks/networkconfigmanagement"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/networkpath"
	nvidia "github.com/DataDog/datadog-agent/pkg/collector/corechecks/nvidia/jetson"
	oracle "github.com/DataDog/datadog-agent/pkg/collector/corechecks/oracle"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/orchestrator/ecs"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/orchestrator/kubeletconfig"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/orchestrator/pod"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/sbom"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/battery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/cpu/cpu"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/cpu/load"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/disk/disk"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/disk/diskv2"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/disk/io"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/filehandles"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/memory"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/powershell"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/thermal"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/uptime"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/wincrashdetect"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/windowscertificate"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/winkmem"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/system/winproc"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/systemd"
	telemetryCheck "github.com/DataDog/datadog-agent/pkg/collector/corechecks/telemetry"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/vdi"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

// RegisterChecks registers all core checks
func RegisterChecks(store workloadmeta.Component, filterStore workloadfilter.Component, tagger tagger.Component, cfg config.Component,
	telemetry telemetry.Component, rcClient rcclient.Component, flare flare.Component, snmpScanManager snmpscanmanager.Component,
	traceroute traceroute.Component, ncmComp option.Option[networkconfigmanagement.Component],
	ndmDevices option.Option[ndmrcconfig.Component], gpuReadiness *gpu.Readiness,
) {
	telemetryForMode := telemetryProviderForLoadMode(telemetry)

	// Required checks
	corecheckLoader.RegisterCheck(cpu.CheckName, cpu.Factory())
	corecheckLoader.RegisterCheck(memory.CheckName, memory.Factory())
	corecheckLoader.RegisterCheck(uptime.CheckName, uptime.Factory())
	corecheckLoader.RegisterCheck(hostinfo.CheckName, hostinfo.Factory())
	corecheckLoader.RegisterContextualCheck(telemetryCheck.CheckName, contextualCoreFactory(func(ctx corecheckLoader.ConstructionContext) option.Option[func() check.Check] {
		return telemetryCheck.Factory(telemetryForMode(ctx))
	}))
	corecheckLoader.RegisterCheck(ntp.CheckName, ntp.Factory())
	corecheckLoader.RegisterCheck(wlan.CheckName, wlan.Factory())
	corecheckLoader.RegisterCheck(snmp.CheckName, snmp.Factory(cfg, rcClient, snmpScanManager, ndmDevices))
	corecheckLoader.RegisterContextualCheck(networkpath.CheckName, contextualCoreFactory(func(ctx corecheckLoader.ConstructionContext) option.Option[func() check.Check] {
		return networkpath.Factory(telemetryForMode(ctx), traceroute)
	}))
	corecheckLoader.RegisterCheck(io.CheckName, io.Factory())
	corecheckLoader.RegisterCheck(filehandles.CheckName, filehandles.Factory())
	corecheckLoader.RegisterCheck(containerimage.CheckName, containerimage.Factory(store, tagger))
	corecheckLoader.RegisterCheck(containerlifecycle.CheckName, containerlifecycle.Factory(store, tagger))
	corecheckLoader.RegisterCheck(generic.CheckName, generic.Factory(store, filterStore, tagger, telemetry))
	corecheckLoader.RegisterCheck(agentprofiling.CheckName, agentprofiling.Factory(flare, cfg))

	// Flavor specific checks
	corecheckLoader.RegisterCheck(load.CheckName, load.Factory())
	corecheckLoader.RegisterCheck(kubernetesapiserver.CheckName, kubernetesapiserver.Factory(tagger))
	corecheckLoader.RegisterCheck(ksm.CheckName, ksm.Factory(tagger, store))
	corecheckLoader.RegisterCheck(helm.CheckName, helm.Factory())
	corecheckLoader.RegisterCheck(pod.CheckName, pod.Factory(store, cfg, tagger))
	corecheckLoader.RegisterCheck(kubeletconfig.CheckName, kubeletconfig.Factory(store, cfg, tagger))
	corecheckLoader.RegisterContextualCheck(gpu.CheckName, contextualCoreFactory(func(ctx corecheckLoader.ConstructionContext) option.Option[func() check.Check] {
		return gpu.Factory(tagger, telemetryForMode(ctx), store, gpuReadiness)
	}))
	corecheckLoader.RegisterContextualCheck(amdgpu.CheckName, contextualCoreFactory(func(ctx corecheckLoader.ConstructionContext) option.Option[func() check.Check] {
		return amdgpu.Factory(tagger, telemetryForMode(ctx), store)
	}))
	corecheckLoader.RegisterContextualCheck(tpugpu.CheckName, contextualCoreFactory(func(ctx corecheckLoader.ConstructionContext) option.Option[func() check.Check] {
		return tpugpu.Factory(tagger, telemetryForMode(ctx), store)
	}))
	corecheckLoader.RegisterContextualCheck(trainiumgpu.CheckName, contextualCoreFactory(func(ctx corecheckLoader.ConstructionContext) option.Option[func() check.Check] {
		return trainiumgpu.Factory(tagger, telemetryForMode(ctx), store)
	}))
	corecheckLoader.RegisterContextualCheck(nccl.CheckName, contextualCoreFactory(func(ctx corecheckLoader.ConstructionContext) option.Option[func() check.Check] {
		return nccl.Factory(tagger, telemetryForMode(ctx), store)
	}))
	corecheckLoader.RegisterCheck(ecs.CheckName, ecs.Factory(store, tagger))
	corecheckLoader.RegisterCheck(apm.CheckName, apm.Factory())
	corecheckLoader.RegisterCheck(process.CheckName, process.Factory())
	if cfg.GetBool("use_networkv2_check") {
		corecheckLoader.RegisterCheck(network.CheckName, networkv2.Factory(cfg))
	} else {
		corecheckLoader.RegisterCheck(network.CheckName, network.Factory())
	}
	corecheckLoader.RegisterCheck(nvidia.CheckName, nvidia.Factory())
	corecheckLoader.RegisterCheck(oracle.CheckName, oracle.Factory())
	corecheckLoader.RegisterCheck(oracle.OracleDbmCheckName, oracle.Factory())
	if cfg.GetBool("use_diskv2_check") {
		corecheckLoader.RegisterCheck(disk.CheckName, diskv2.Factory())
	} else {
		corecheckLoader.RegisterCheck(disk.CheckName, disk.Factory())
	}
	corecheckLoader.RegisterCheck(wincrashdetect.CheckName, wincrashdetect.Factory())
	corecheckLoader.RegisterCheck(windowscertificate.CheckName, windowscertificate.Factory())
	corecheckLoader.RegisterCheck(powershell.CheckName, powershell.Factory())
	corecheckLoader.RegisterCheck(winkmem.CheckName, winkmem.Factory())
	corecheckLoader.RegisterCheck(winproc.CheckName, winproc.Factory())
	corecheckLoader.RegisterCheck(systemd.CheckName, systemd.Factory())
	corecheckLoader.RegisterCheck(orchestrator.CheckName, orchestrator.Factory(store, cfg, tagger))
	corecheckLoader.RegisterCheck(docker.CheckName, docker.Factory(store, filterStore, tagger, telemetry))
	corecheckLoader.RegisterCheck(sbom.CheckName, sbom.Factory(store, filterStore, cfg, tagger))
	corecheckLoader.RegisterCheck(kubelet.CheckName, kubelet.Factory(store, filterStore, tagger, telemetry))
	corecheckLoader.RegisterCheck(containerd.CheckName, containerd.Factory(store, filterStore, tagger, telemetry))
	corecheckLoader.RegisterCheck(cri.CheckName, cri.Factory(store, filterStore, tagger, telemetry))
	corecheckLoader.RegisterCheck(kata.CheckName, kata.Factory(store, tagger))
	corecheckLoader.RegisterCheck(csidriver.CheckName, csidriver.Factory(telemetry))
	corecheckLoader.RegisterCheck(ciscosdwan.CheckName, ciscosdwan.Factory())
	corecheckLoader.RegisterCheck(discovery.CheckName, discovery.Factory())
	corecheckLoader.RegisterCheck(versa.CheckName, versa.Factory())
	corecheckLoader.RegisterCheck(ncm.CheckName, ncm.Factory(cfg, ncmComp))
	corecheckLoader.RegisterCheck(battery.CheckName, battery.Factory())
	corecheckLoader.RegisterCheck(thermal.CheckName, thermal.Factory())
	corecheckLoader.RegisterCheck(vdi.CheckName, vdi.Factory())

	registerSystemProbeChecks(tagger)
}
