// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package subcommands defines the agent subcommands.
package subcommands

import (
	"github.com/DataDog/datadog-agent/cmd/agent/command"
	cmdanalyzelogs "github.com/DataDog/datadog-agent/cmd/agent/subcommands/analyzelogs"
	cmdcheck "github.com/DataDog/datadog-agent/cmd/agent/subcommands/check"
	cmdconfig "github.com/DataDog/datadog-agent/cmd/agent/subcommands/config"
	cmdconfigcheck "github.com/DataDog/datadog-agent/cmd/agent/subcommands/configcheck"
	cmdcontrolsvc "github.com/DataDog/datadog-agent/cmd/agent/subcommands/controlsvc"
	cmdcoverage "github.com/DataDog/datadog-agent/cmd/agent/subcommands/coverage"
	cmddiagnose "github.com/DataDog/datadog-agent/cmd/agent/subcommands/diagnose"
	cmddogstatsd "github.com/DataDog/datadog-agent/cmd/agent/subcommands/dogstatsd"
	cmddogstatsdcapture "github.com/DataDog/datadog-agent/cmd/agent/subcommands/dogstatsdcapture"
	cmddogstatsdreplay "github.com/DataDog/datadog-agent/cmd/agent/subcommands/dogstatsdreplay"
	cmddogstatsdstats "github.com/DataDog/datadog-agent/cmd/agent/subcommands/dogstatsdstats"
	cmdexperimental "github.com/DataDog/datadog-agent/cmd/agent/subcommands/experimental"
	cmdflare "github.com/DataDog/datadog-agent/cmd/agent/subcommands/flare"
	cmdhealth "github.com/DataDog/datadog-agent/cmd/agent/subcommands/health"
	cmdhostname "github.com/DataDog/datadog-agent/cmd/agent/subcommands/hostname"
	cmdimport "github.com/DataDog/datadog-agent/cmd/agent/subcommands/import"
	cmdintegrations "github.com/DataDog/datadog-agent/cmd/agent/subcommands/integrations"
	cmdjmx "github.com/DataDog/datadog-agent/cmd/agent/subcommands/jmx"
	cmdlaunchgui "github.com/DataDog/datadog-agent/cmd/agent/subcommands/launchgui"
	cmdotel "github.com/DataDog/datadog-agent/cmd/agent/subcommands/otel"
	cmdprocesschecks "github.com/DataDog/datadog-agent/cmd/agent/subcommands/processchecks"
	cmdremotecommand "github.com/DataDog/datadog-agent/cmd/agent/subcommands/remotecommand"
	cmdremoteconfig "github.com/DataDog/datadog-agent/cmd/agent/subcommands/remoteconfig"
	cmdrun "github.com/DataDog/datadog-agent/cmd/agent/subcommands/run"
	cmdsecret "github.com/DataDog/datadog-agent/cmd/agent/subcommands/secret"
	cmdsecrethelper "github.com/DataDog/datadog-agent/cmd/agent/subcommands/secrethelper"
	cmdsnmp "github.com/DataDog/datadog-agent/cmd/agent/subcommands/snmp"
	cmdstatus "github.com/DataDog/datadog-agent/cmd/agent/subcommands/status"
	cmdstop "github.com/DataDog/datadog-agent/cmd/agent/subcommands/stop"
	cmdstreamep "github.com/DataDog/datadog-agent/cmd/agent/subcommands/streamep"
	cmdstreamlogs "github.com/DataDog/datadog-agent/cmd/agent/subcommands/streamlogs"
	cmdtaggerlist "github.com/DataDog/datadog-agent/cmd/agent/subcommands/taggerlist"
	cmdvalidatepodannotation "github.com/DataDog/datadog-agent/cmd/agent/subcommands/validatepodannotation"
	cmdversion "github.com/DataDog/datadog-agent/cmd/agent/subcommands/version"
	cmdworkloadfilterlist "github.com/DataDog/datadog-agent/cmd/agent/subcommands/workloadfilterlist"
	cmdworkloadlist "github.com/DataDog/datadog-agent/cmd/agent/subcommands/workloadlist"
	rcx509clientfx "github.com/DataDog/datadog-agent/comp/remote-config/rcx509client/fx"
)

// AgentSubcommands returns SubcommandFactories for the subcommands supported
// with the current build flags.
func AgentSubcommands() []command.SubcommandFactory {
	return []command.SubcommandFactory{
		cmdcheck.Commands,
		cmdconfigcheck.Commands,
		cmdconfig.Commands,
		cmdexperimental.Commands,
		cmddiagnose.Commands,
		cmddogstatsd.Commands,
		cmddogstatsdcapture.Commands,
		cmddogstatsdreplay.Commands,
		cmddogstatsdstats.Commands,
		cmdflare.Commands,
		cmdhealth.Commands,
		cmdhostname.Commands,
		cmdimport.Commands,
		cmdlaunchgui.Commands,
		cmdotel.Commands,
		cmdanalyzelogs.Commands,
		cmdremoteconfig.Commands,
		cmdremotecommand.Commands,
		cmdrun.CommandsWith(rcx509clientfx.Module()),
		cmdsecret.Commands,
		cmdsnmp.Commands,
		cmdstatus.Commands,
		cmdstreamlogs.Commands,
		cmdstreamep.Commands,
		cmdtaggerlist.Commands,
		cmdvalidatepodannotation.Commands,
		cmdversion.Commands,
		cmdworkloadlist.Commands,
		cmdworkloadfilterlist.Commands,
		cmdjmx.Commands,
		cmdsecrethelper.Commands,
		cmdintegrations.Commands,
		cmdstop.Commands,
		cmdcontrolsvc.Commands,
		cmdprocesschecks.Commands,
		cmdcoverage.Commands,
	}
}
