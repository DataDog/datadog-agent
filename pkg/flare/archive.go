// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package flare contains the logic to create a flare archive.
package flare

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	ipchttp "github.com/DataDog/datadog-agent/comp/core/ipc/httphelpers"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/api/security"
	pkgconfighelper "github.com/DataDog/datadog-agent/pkg/config/helper"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	rcflare "github.com/DataDog/datadog-agent/pkg/config/remote/flare"
	configUtils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/flare/common"
	"github.com/DataDog/datadog-agent/pkg/flare/priviledged"
	"github.com/DataDog/datadog-agent/pkg/process/util/coreagent"
	systemprobeStatus "github.com/DataDog/datadog-agent/pkg/status/systemprobe"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	"github.com/DataDog/datadog-agent/pkg/util/cloudproviders/network"
	"github.com/DataDog/datadog-agent/pkg/util/ecs"
	"github.com/DataDog/datadog-agent/pkg/util/installinfo"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

// RemoteFlareProvider is a struct that contains a SecureClient
// It is used to make secure IPC requests to the agent
type RemoteFlareProvider struct {
	Config model.Reader
	IPC    ipc.Component
}

// getProcessAPIAddress is an Alias to GetProcessAPIAddressPort using Datadog config
func getProcessAPIAddressPort(cfg model.Reader) (string, error) {
	return pkgconfighelper.GetProcessAPIAddressPort(cfg)
}

// ExtraFlareProviders returns flare providers that are not given via fx.
// This function should only be called by the flare component.
func ExtraFlareProviders(cfg, syscfg model.Reader, workloadmeta option.Option[workloadmeta.Component], ipc ipc.Component) []*flaretypes.FlareFiller {
	/** WARNING
	 *
	 * When adding data to flares, carefully analyze what is being added and ensure that it contains no credentials
	 * or unnecessary user-specific data. The FlareBuilder scrubs secrets that match pre-programmed patterns, but it
	 * is always better to not capture data containing secrets, than to scrub that data.
	 */

	remote := &RemoteFlareProvider{
		Config: cfg,
		IPC:    ipc,
	}

	providers := []*flaretypes.FlareFiller{
		flaretypes.NewFiller(remote.provideExtraFiles),
		flaretypes.NewFiller(func(ctx context.Context, fb flaretypes.FlareBuilder) error {
			return provideSystemProbe(ctx, syscfg, fb)
		}),
		flaretypes.NewFiller(remote.provideConfigDump),
		flaretypes.NewFiller(func(_ context.Context, fb flaretypes.FlareBuilder) error {
			if !fb.IsLocal() {
				return nil
			}
			return rcflare.CopyRemoteConfigDB(fb, cfg.GetString("run_path"))
		}),
		flaretypes.NewFiller(func(ctx context.Context, fb flaretypes.FlareBuilder) error { return getRegistryJSON(ctx, cfg, fb) }),
		flaretypes.NewFiller(func(ctx context.Context, fb flaretypes.FlareBuilder) error { return getVersionHistory(ctx, cfg, fb) }),
		flaretypes.NewFiller(func(ctx context.Context, fb flaretypes.FlareBuilder) error {
			return common.GetExpVar(ctx, cfg, fb, ipc.GetClient())
		}),
		flaretypes.NewFiller(func(ctx context.Context, fb flaretypes.FlareBuilder) error { return provideInstallInfo(ctx, cfg, fb) }),
		flaretypes.NewFiller(func(ctx context.Context, fb flaretypes.FlareBuilder) error { return provideAuthTokenPerm(ctx, cfg, fb) }),
		flaretypes.NewFiller(provideContainers(workloadmeta)),
		flaretypes.NewFiller(provideRuntimeDebugInfo),
		flaretypes.NewFiller(getUlimitData),
		flaretypes.NewFiller(getSvmonData),
		flaretypes.NewFiller(getErrptData),
		flaretypes.NewFiller(provideCertificateSources),
	}

	for filename, fromFunc := range map[string]func() ([]byte, error){
		"envvars.log":                         func() ([]byte, error) { return common.GetEnvVars(cfg) },
		"connectivity/resolved_endpoints.txt": func() ([]byte, error) { return getEndpointDNS(cfg) },
	} {
		providers = append(providers, flaretypes.NewFiller(
			func(_ context.Context, fb flaretypes.FlareBuilder) error {
				fb.AddFileFromFunc(filename, fromFunc) //nolint:errcheck
				return nil
			},
		))
	}

	providers = append(providers, windowsFlareProviders()...)
	return providers
}

// getEndpointDNS resolves the hostnames of all configured agent endpoints.
// The results can be used to determine whether the agent is using PrivateLink
// (private IPs) vs. the public Datadog intake.
func getEndpointDNS(cfg model.Reader) ([]byte, error) {
	endpointDescriptors, err := configUtils.GetMultipleEndpoints(cfg)
	if err != nil {
		return nil, fmt.Errorf("could not get endpoints: %w", err)
	}

	var buf bytes.Buffer

	// Collect unique hostnames from all configured endpoint URLs.
	seen := make(map[string]bool)
	var hostnames []string
	for domain := range endpointDescriptors {
		u, parseErr := url.Parse(domain)
		if parseErr != nil {
			fmt.Fprintf(&buf, "%s: error parsing URL: %s\n", domain, parseErr)
			continue
		}
		if u.Hostname() == "" {
			continue
		}
		h := u.Hostname()
		if !seen[h] {
			seen[h] = true
			hostnames = append(hostnames, h)
		}
	}
	sort.Strings(hostnames)

	// Use a single context with a fixed budget shared across all lookups so the
	// aggregate runtime is bounded regardless of how many endpoints are configured.
	// TODO: expose as a configurable timeout if needed in the future.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	resolver := &net.Resolver{}
	for _, h := range hostnames {
		// LookupIPAddr returns both IPv4 and IPv6 addresses; separate them for clarity.
		addrs, lookupErr := resolver.LookupIPAddr(ctx, h)
		if lookupErr != nil {
			fmt.Fprintf(&buf, "%s: error: %s\n", h, lookupErr)
			continue
		}
		var ipv4s, ipv6s []string
		for _, addr := range addrs {
			if addr.IP.To4() != nil {
				ipv4s = append(ipv4s, addr.IP.String())
			} else {
				ipv6s = append(ipv6s, addr.IP.String())
			}
		}
		if len(ipv4s) > 0 {
			fmt.Fprintf(&buf, "%s IPv4: %s\n", h, strings.Join(ipv4s, ", "))
		}
		if len(ipv6s) > 0 {
			fmt.Fprintf(&buf, "%s IPv6: %s\n", h, strings.Join(ipv6s, ", "))
		}
	}
	return buf.Bytes(), nil
}

func provideContainers(workloadmeta option.Option[workloadmeta.Component]) func(context.Context, flaretypes.FlareBuilder) error {
	return func(_ context.Context, fb flaretypes.FlareBuilder) error {
		fb.AddFileFromFunc("docker_ps.log", getDockerPs)                                                               //nolint:errcheck
		fb.AddFileFromFunc("k8s/kubelet_config.yaml", getKubeletConfig)                                                //nolint:errcheck
		fb.AddFileFromFunc("k8s/kubelet_pods.yaml", getKubeletPods)                                                    //nolint:errcheck
		fb.AddFileFromFunc("ecs_metadata.json", getECSMeta)                                                            //nolint:errcheck
		fb.AddFileFromFunc("docker_inspect.log", func() ([]byte, error) { return getDockerSelfInspect(workloadmeta) }) //nolint:errcheck

		return nil
	}
}

func provideAuthTokenPerm(_ context.Context, cfg model.Reader, fb flaretypes.FlareBuilder) error {
	fb.RegisterFilePerm(security.GetAuthTokenFilepath(cfg))
	return nil
}

func provideInstallInfo(_ context.Context, cfg model.Reader, fb flaretypes.FlareBuilder) error {
	fb.CopyFileTo(installinfo.GetFilePath(cfg), "install_info.log") //nolint:errcheck
	return nil
}

func (r *RemoteFlareProvider) provideConfigDump(_ context.Context, fb flaretypes.FlareBuilder) error {
	fb.AddFileFromFunc("process_agent_runtime_config_dump.yaml", r.getProcessAgentFullConfig) //nolint:errcheck
	return nil
}

func getVPCSubnetsForHost() ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	subnets, err := network.GetVPCSubnetsForHost(ctx)
	if err != nil {
		return nil, err
	}

	var buffer bytes.Buffer
	for _, subnet := range subnets {
		buffer.WriteString(subnet.String() + "\n")
	}
	return buffer.Bytes(), nil
}

func provideSystemProbe(_ context.Context, syscfg model.Reader, fb flaretypes.FlareBuilder) error {
	// Some consumers, such as otel-agent flare, only use the component to send archives.
	if syscfg == nil {
		return nil
	}

	addSystemProbePlatformSpecificEntries(syscfg, fb)

	if syscfg.GetBool("system_probe_config.enabled") {
		_ = fb.AddFileFromFunc(filepath.Join("expvar", "system-probe"), func() ([]byte, error) { return getSystemProbeStats(syscfg) })
		_ = fb.AddFileFromFunc(filepath.Join("system-probe", "system_probe_telemetry.log"), func() ([]byte, error) { return getSystemProbeTelemetry(syscfg) })
		_ = fb.AddFileFromFunc("system_probe_runtime_config_dump.yaml", func() ([]byte, error) { return getSystemProbeConfig(syscfg) })
		_ = fb.AddFileFromFunc(filepath.Join("system-probe", "vpc_subnets.log"), getVPCSubnetsForHost)
		_ = fb.AddFileFromFunc(filepath.Join("system-probe", "dyninst_goprocs.json"), func() ([]byte, error) { return getSystemProbeDyninstProcs(syscfg) })
		_ = fb.AddFileFromFunc(filepath.Join("system-probe", "dyninst_stats.json"), func() ([]byte, error) { return getSystemProbeDyninstStats(syscfg) })
		_ = fb.AddFileFromFunc(filepath.Join("system-probe", "dyninst_state.json"), func() ([]byte, error) { return getSystemProbeDyninstState(syscfg) })
		_ = fb.AddFileFromFunc(filepath.Join("system-probe", "dyninst_diagnostics.json"), func() ([]byte, error) { return getSystemProbeDyninstDiagnostics(syscfg) })
		_ = fb.AddFileFromFunc(filepath.Join("system-probe", "dyninst_config.json"), func() ([]byte, error) { return getSystemProbeDyninstConfig(syscfg) })
		_ = fb.AddFileFromFunc(filepath.Join("system-probe", "dyninst_symdb.json"), func() ([]byte, error) { return getSystemProbeDyninstSymDB(syscfg) })
	} else {
		// If system probe is disabled, we still want to include the system probe config file
		_ = fb.AddFileFromFunc("system_probe_runtime_config_dump.yaml", func() ([]byte, error) { return common.MarshalSystemProbeRuntimeConfigDumpYAML(syscfg) })
	}
	return nil
}

func (r *RemoteFlareProvider) provideExtraFiles(_ context.Context, fb flaretypes.FlareBuilder) error {
	if fb.IsLocal() {
		// Can't reach the agent, mention it in those two files
		fb.AddFile("status.log", []byte("unable to get the status of the agent, is it running?"))           //nolint:errcheck
		fb.AddFile("config-check.log", []byte("unable to get loaded checks config, is the agent running?")) //nolint:errcheck
	} else {
		if !coreagent.ProcessChecksRunInCoreAgent() {
			fb.AddFileFromFunc("process-agent_tagger-list.json", r.getProcessAgentTaggerList) //nolint:errcheck
			r.getChecksFromProcessAgent(fb, func() (string, error) { return getProcessAPIAddressPort(r.Config) })
		}
	}
	return nil
}

func getVersionHistory(_ context.Context, cfg model.Reader, fb flaretypes.FlareBuilder) error {
	fb.CopyFile(filepath.Join(cfg.GetString("run_path"), "version-history.json")) //nolint:errcheck
	return nil
}

func getRegistryJSON(_ context.Context, cfg model.Reader, fb flaretypes.FlareBuilder) error {
	fb.CopyFile(filepath.Join(cfg.GetString("logs_config.run_path"), "registry.json")) //nolint:errcheck
	return nil
}

func getSystemProbeStats(syscfg model.Reader) ([]byte, error) {
	// TODO: (components) - Temporary until we can use the status component to extract the system probe status from it.
	stats := map[string]interface{}{}
	systemprobeStatus.GetStatus(stats, priviledged.GetSystemProbeSocketPath(syscfg))
	sysProbeBuf, err := yaml.Marshal(stats["systemProbeStats"])
	if err != nil {
		return nil, err
	}

	return sysProbeBuf, nil
}

func getSystemProbeTelemetry(syscfg model.Reader) ([]byte, error) {
	sysProbeClient := sysprobeclient.Get(priviledged.GetSystemProbeSocketPath(syscfg))
	url := sysprobeclient.URL("/telemetry")
	return getHTTPData(sysProbeClient, url)
}

func getSystemProbeConfig(syscfg model.Reader) ([]byte, error) {
	sysProbeClient := sysprobeclient.Get(priviledged.GetSystemProbeSocketPath(syscfg))
	url := sysprobeclient.URL("/config")
	return getHTTPData(sysProbeClient, url)
}

func getSystemProbeDyninstProcs(syscfg model.Reader) ([]byte, error) {
	sysProbeClient := sysprobeclient.Get(priviledged.GetSystemProbeSocketPath(syscfg))
	url := sysprobeclient.URL("/dynamic_instrumentation/debug/goprocs")
	return getHTTPData(sysProbeClient, url)
}

func getSystemProbeDyninstStats(syscfg model.Reader) ([]byte, error) {
	sysProbeClient := sysprobeclient.Get(priviledged.GetSystemProbeSocketPath(syscfg))
	url := sysprobeclient.URL("/dynamic_instrumentation/debug/stats")
	return getHTTPData(sysProbeClient, url)
}

func getSystemProbeDyninstState(syscfg model.Reader) ([]byte, error) {
	sysProbeClient := sysprobeclient.Get(priviledged.GetSystemProbeSocketPath(syscfg))
	url := sysprobeclient.URL("/dynamic_instrumentation/debug/state")
	return getHTTPData(sysProbeClient, url)
}

func getSystemProbeDyninstDiagnostics(syscfg model.Reader) ([]byte, error) {
	sysProbeClient := sysprobeclient.Get(priviledged.GetSystemProbeSocketPath(syscfg))
	url := sysprobeclient.URL("/dynamic_instrumentation/debug/diagnostics")
	return getHTTPData(sysProbeClient, url)
}

func getSystemProbeDyninstConfig(syscfg model.Reader) ([]byte, error) {
	sysProbeClient := sysprobeclient.Get(priviledged.GetSystemProbeSocketPath(syscfg))
	url := sysprobeclient.URL("/dynamic_instrumentation/debug/config")
	return getHTTPData(sysProbeClient, url)
}

func getSystemProbeDyninstSymDB(syscfg model.Reader) ([]byte, error) {
	sysProbeClient := sysprobeclient.Get(priviledged.GetSystemProbeSocketPath(syscfg))
	url := sysprobeclient.URL("/dynamic_instrumentation/debug/symdb")
	return getHTTPData(sysProbeClient, url)
}

// getProcessAgentFullConfig fetches process-agent runtime config as YAML and returns it to be added to  process_agent_runtime_config_dump.yaml
func (r *RemoteFlareProvider) getProcessAgentFullConfig() ([]byte, error) {
	addressPort, err := pkgconfighelper.GetProcessAPIAddressPort(r.Config)
	if err != nil {
		return nil, errors.New("wrong configuration to connect to process-agent")
	}

	procStatusURL := fmt.Sprintf("https://%s/config/all", addressPort)

	bytes, err := r.IPC.GetClient().Get(procStatusURL, ipchttp.WithLeaveConnectionOpen)
	if err != nil {
		return []byte("error: process-agent is not running or is unreachable\n"), nil
	}
	return bytes, nil
}

func (r *RemoteFlareProvider) getChecksFromProcessAgent(fb flaretypes.FlareBuilder, getAddressPort func() (url string, err error)) {
	addressPort, err := getAddressPort()
	if err != nil {
		log.Errorf("Could not zip process agent checks: wrong configuration to connect to process-agent: %s", err.Error())
		return
	}
	checkURL := fmt.Sprintf("https://%s/check/", addressPort)

	getCheck := func(checkName, setting string) {
		filename := checkName + "_check_output.json"

		if !r.Config.GetBool(setting) {
			fb.AddFile(filename, []byte(fmt.Sprintf("'%s' is disabled", setting))) //nolint:errcheck
			return
		}

		err := fb.AddFileFromFunc(filename, func() ([]byte, error) {
			return r.IPC.GetClient().Get(checkURL+checkName, ipchttp.WithLeaveConnectionOpen)
		})
		if err != nil {
			fb.AddFile( //nolint:errcheck
				filename,
				[]byte(err.Error()),
			)
		}
	}

	getCheck("process", "process_config.process_collection.enabled")
	getCheck("container", "process_config.container_collection.enabled")
	getCheck("process_discovery", "process_config.process_discovery.enabled")
}

func (r *RemoteFlareProvider) getProcessAgentTaggerList() ([]byte, error) {
	addressPort, err := pkgconfighelper.GetProcessAPIAddressPort(r.Config)
	if err != nil {
		return nil, errors.New("wrong configuration to connect to process-agent")
	}

	taggerListURL := fmt.Sprintf("https://%s/agent/tagger-list", addressPort)
	return r.GetTaggerList(taggerListURL)
}

// GetTaggerList fetches the tagger list from the given URL.
func (r *RemoteFlareProvider) GetTaggerList(remoteURL string) ([]byte, error) {
	resp, err := r.IPC.GetClient().Get(remoteURL, ipchttp.WithLeaveConnectionOpen)
	if err != nil {
		return nil, err
	}

	// Pretty print JSON output
	var b bytes.Buffer
	writer := bufio.NewWriter(&b)
	err = json.Indent(&b, resp, "", "\t")
	if err != nil {
		return resp, nil
	}
	writer.Flush()

	return b.Bytes(), nil
}

// GetWorkloadList fetches the workload list from the given URL.
func (r *RemoteFlareProvider) GetWorkloadList(url string) ([]byte, error) {
	resp, err := r.IPC.GetClient().Get(url, ipchttp.WithLeaveConnectionOpen)
	if err != nil {
		return nil, err
	}

	workload := workloadmeta.WorkloadDumpResponse{}
	err = json.Unmarshal(resp, &workload)
	if err != nil {
		return nil, err
	}

	fct := func(w io.Writer) error {
		workload.Write(w)
		return nil
	}
	return functionOutputToBytes(fct), nil
}

func getECSMeta() ([]byte, error) {
	ecsMeta, err := ecs.GetClusterMeta()
	if err != nil {
		return nil, err
	}

	return json.MarshalIndent(ecsMeta, "", "\t")
}

func (r *RemoteFlareProvider) GetGoRoutineDump(port int) ([]byte, error) {
	pprofURL := fmt.Sprintf("http://127.0.0.1:%d/debug/pprof/goroutine?debug=2", port)
	return r.getHTTPCallContent(pprofURL)
}

// getHTTPCallContent does a GET HTTP call to the given url and
// writes the content of the HTTP response in the given file, ready
// to be shipped in a flare.
func (r *RemoteFlareProvider) getHTTPCallContent(url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := r.IPC.GetClient().Do(req.WithContext(ctx), ipchttp.WithoutAuthToken)
	if err != nil {
		return nil, err
	}

	return resp, nil
}

// functionOutputToBytes runs a given function and returns its output in a byte array
// This is used when we want to capture the output of a function that normally prints on a terminal
func functionOutputToBytes(fct func(writer io.Writer) error) []byte {
	var buffer bytes.Buffer

	writer := bufio.NewWriter(&buffer)
	err := fct(writer)
	if err != nil {
		fmt.Fprintf(writer, "%s", err)
	}
	writer.Flush()

	return buffer.Bytes()
}

func getHTTPData(client *http.Client, url string) ([]byte, error) {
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
