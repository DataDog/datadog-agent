// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package systemprobeimpl

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	flarebuilder "github.com/DataDog/datadog-agent/comp/core/flare/builder"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	"github.com/DataDog/datadog-agent/pkg/status/systemprobe"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	"github.com/DataDog/datadog-agent/pkg/util/cloudproviders/network"
	"go.yaml.in/yaml/v3"
)

// systemProbeFlareProviders returns the flare providers collecting system-probe
// data from its own debug endpoints. Each file is its own provider so a slow
// endpoint only uses up its own flare_provider_timeout.
func systemProbeFlareProviders(sysConfig sysprobeconfig.Component) []*flaretypes.FlareFiller {
	socketPath := sysConfig.GetString("system_probe_config.sysprobe_socket")

	providers := []*flaretypes.FlareFiller{
		newHTTPFileFiller(socketPath, "system_probe_runtime_config_dump.yaml", sysprobeclient.URL("/config")),
		newHTTPFileFiller(socketPath, "system_probe_telemetry.log", sysprobeclient.URL("/telemetry")),
		newHTTPFileFiller(socketPath, "dyninst_goprocs.json", sysprobeclient.URL("/dynamic_instrumentation/debug/goprocs")),
		newHTTPFileFiller(socketPath, "dyninst_stats.json", sysprobeclient.URL("/dynamic_instrumentation/debug/stats")),
		newHTTPFileFiller(socketPath, "dyninst_state.json", sysprobeclient.URL("/dynamic_instrumentation/debug/state")),
		newHTTPFileFiller(socketPath, "dyninst_diagnostics.json", sysprobeclient.URL("/dynamic_instrumentation/debug/diagnostics")),
		newHTTPFileFiller(socketPath, "dyninst_config.json", sysprobeclient.URL("/dynamic_instrumentation/debug/config")),
		newHTTPFileFiller(socketPath, "dyninst_symdb.json", sysprobeclient.URL("/dynamic_instrumentation/debug/symdb")),
		flaretypes.NewFiller(func(_ context.Context, fb flarebuilder.FlareBuilder) error {
			stats := map[string]interface{}{}
			systemprobe.GetStatus(stats, socketPath)
			buf, err := yaml.Marshal(stats["systemProbeStats"])
			if err != nil {
				return err
			}
			return fb.AddFile("expvar", buf)
		}),
		flaretypes.NewFiller(func(_ context.Context, fb flarebuilder.FlareBuilder) error {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			subnets, err := network.GetVPCSubnetsForHost(ctx)
			if err != nil {
				return err
			}

			var content strings.Builder
			for _, subnet := range subnets {
				fmt.Fprintf(&content, "%s\n", subnet)
			}
			return fb.AddFile("vpc_subnets.log", []byte(content.String()))
		}),
	}

	return append(providers, linuxSystemProbeFlareProviders(sysConfig, socketPath)...)
}

// newHTTPFileFiller returns a provider fetching dest's content from system-probe's
// debug endpoint at url over its unix socket.
func newHTTPFileFiller(socketPath, dest, url string) *flaretypes.FlareFiller {
	return flaretypes.NewFiller(func(_ context.Context, fb flarebuilder.FlareBuilder) error {
		_ = fb.AddFileFromFunc(dest, func() ([]byte, error) {
			return getSysProbeHTTPData(socketPath, url)
		})
		return nil
	})
}

// getSysProbeHTTPData fetches data from one of system-probe's own HTTP endpoints.
func getSysProbeHTTPData(socketPath, url string) ([]byte, error) {
	client := sysprobeclient.Get(socketPath)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("non-ok status code: url: %s, status_code: %d, response: `%s`", req.URL, resp.StatusCode, string(data))
	}
	return data, nil
}
