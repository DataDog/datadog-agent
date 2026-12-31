// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2018-present Datadog, Inc.

// Package dogstatsd contains "agent dogstatsd" subcommands
package dogstatsd

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/zstd"
	"github.com/spf13/cobra"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/cmd/agent/command"
	"github.com/DataDog/datadog-agent/cmd/agent/subcommands/dogstatsdcommon"
	"github.com/DataDog/datadog-agent/comp/core"
	cconfig "github.com/DataDog/datadog-agent/comp/core/config"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	ipcfx "github.com/DataDog/datadog-agent/comp/core/ipc/fx"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/dogstatsdtop"
	pkgconfighelper "github.com/DataDog/datadog-agent/pkg/config/helper"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

type topFlags struct {
	path               string
	nmetrics           int
	ntags              int
	logLevelDefaultOff command.LogLevelDefaultOff
}

// Commands initializes dogstatsd sub-command tree.
func Commands(globalParams *command.GlobalParams) []*cobra.Command {
	c := &cobra.Command{
		Use:   "dogstatsd",
		Short: "Inspect dogstatsd pipeline status",
	}

	topFlags := topFlags{}

	topCmd := &cobra.Command{
		Use:   "top",
		Short: "Display metrics with most contexts in the aggregator",
		RunE: func(_ *cobra.Command, _ []string) error {
			return fxutil.OneShot(
				topContexts,
				fx.Supply(&topFlags),
				fx.Supply(core.BundleParams{
					ConfigParams: cconfig.NewAgentParams(globalParams.ConfFilePath, cconfig.WithExtraConfFiles(globalParams.ExtraConfFilePath), cconfig.WithFleetPoliciesDirPath(globalParams.FleetPoliciesDirPath)),
					LogParams:    log.ForOneShot(command.LoggerName, topFlags.logLevelDefaultOff.Value(), true),
				}),
				core.Bundle(),
				ipcfx.ModuleReadOnly(),
			)
		},
	}
	topFlags.logLevelDefaultOff.Register(topCmd)
	topCmd.Flags().StringVarP(&topFlags.path, "path", "p", "", "use specified file for input instead of getting contexts from the agent")
	topCmd.Flags().IntVarP(&topFlags.nmetrics, "num-metrics", "m", 10, "number of metrics to show")
	topCmd.Flags().IntVarP(&topFlags.ntags, "mum-tags", "t", 5, "number of tags to show per metric")

	c.AddCommand(topCmd)

	c.AddCommand(&cobra.Command{
		Use:   "dump-contexts",
		Short: "Write currently tracked contexts as JSON",
		RunE: func(_ *cobra.Command, _ []string) error {
			return fxutil.OneShot(
				dumpContexts,
				fx.Supply(core.BundleParams{
					ConfigParams: cconfig.NewAgentParams(globalParams.ConfFilePath, cconfig.WithExtraConfFiles(globalParams.ExtraConfFilePath), cconfig.WithFleetPoliciesDirPath(globalParams.FleetPoliciesDirPath)),
					LogParams:    log.ForOneShot(command.LoggerName, topFlags.logLevelDefaultOff.Value(), true),
				}),
				core.Bundle(),
				ipcfx.ModuleReadOnly(),
			)
		},
	})

	return []*cobra.Command{c}
}

func triggerDump(config cconfig.Component, client ipc.HTTPClient) (string, error) {
	addr, err := pkgconfighelper.GetIPCAddress(pkgconfigsetup.Datadog())
	if err != nil {
		return "", err
	}

	port := config.GetInt("cmd_port")
	url := fmt.Sprintf("https://%s/agent/dogstatsd-contexts-dump", net.JoinHostPort(addr, strconv.Itoa(port)))

	body, err := client.Post(url, "", nil)
	if err != nil {
		return "", err
	}

	var path string
	if err = json.Unmarshal(body, &path); err != nil {
		return "", err
	}

	return path, nil
}

func dumpContexts(config cconfig.Component, _ log.Component, client ipc.HTTPClient) error {
	if err := dogstatsdcommon.CheckDataPlaneOwnsDogstatsd(config); err != nil {
		return err
	}

	path, err := triggerDump(config, client)
	if err != nil {
		return err
	}

	fmt.Printf("Wrote %s\n", path)

	return nil
}

func topContexts(config cconfig.Component, flags *topFlags, _ log.Component, client ipc.HTTPClient) error {
	var err error

	path := flags.path
	if path == "" {
		if err := dogstatsdcommon.CheckDataPlaneOwnsDogstatsd(config); err != nil {
			return err
		}

		path, err = triggerDump(config, client)
		if err != nil {
			return err
		}
		fmt.Printf("Wrote %s\n", path)
	}

	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	var r io.Reader = bufio.NewReader(f)

	if strings.HasSuffix(path, ".zstd") {
		d, err := zstd.NewReader(r)
		if err != nil {
			return err
		}
		defer d.Close()
		r = d
	}

	counts, err := dogstatsdtop.Read(r)
	if err != nil {
		return err
	}

	counts.Summarize(dogstatsdtop.Options{NumMetrics: flags.nmetrics, NumTags: flags.ntags}).WriteText(os.Stdout)
	return nil
}
