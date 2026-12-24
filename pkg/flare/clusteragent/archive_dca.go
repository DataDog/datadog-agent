// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package clusteragent contains the logic to create the cluster agent flare archive.
package clusteragent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	diagnose "github.com/DataDog/datadog-agent/comp/core/diagnose/def"
	flarehelpers "github.com/DataDog/datadog-agent/comp/core/flare/helpers"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	ipchttp "github.com/DataDog/datadog-agent/comp/core/ipc/httphelpers"
	"github.com/DataDog/datadog-agent/comp/core/status"
	apiv1 "github.com/DataDog/datadog-agent/pkg/clusteragent/api/v1"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/custommetrics"
	autoscalingrc "github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/remoteconfig"
	pkgconfighelper "github.com/DataDog/datadog-agent/pkg/config/helper"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/flare"
	flarecommon "github.com/DataDog/datadog-agent/pkg/flare/common"
	"github.com/DataDog/datadog-agent/pkg/status/render"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/profiling"
)

// ProfileData maps (pprof) profile names to the profile data
type ProfileData map[string][]byte

// CreateDCAArchive packages up the files
func CreateDCAArchive(cfg model.Reader, local bool, distPath, logFilePath string, pdata ProfileData, flareArgs flaretypes.FlareArgs, statusComponent status.Component, diagnose diagnose.Component, ipc ipc.Component) (string, error) {
	flareHostname, _ := hostname.Get(context.Background())
	fb, err := flarehelpers.NewFlareBuilder(flareHostname, local, flareArgs)
	if err != nil {
		return "", err
	}

	confSearchPaths := map[string]string{
		"":     cfg.GetString("confd_path"),
		"dist": filepath.Join(distPath, "conf.d"),
	}

	createDCAArchive(cfg, fb, confSearchPaths, logFilePath, pdata, statusComponent, diagnose, ipc)
	return fb.Save()
}

func createDCAArchive(cfg model.Reader, fb flaretypes.FlareBuilder, confSearchPaths map[string]string, logFilePath string, pdata ProfileData, statusComponent status.Component, diagnose diagnose.Component, ipc ipc.Component) {
	ctx := context.Background()
	// If the request against the API does not go through we don't collect the status log.
	if fb.IsLocal() {
		fb.AddFile("local", nil) //nolint:errcheck
	} else {
		// The Status will be unavailable unless the agent is running.
		// Only zip it up if the agent is running
		err := fb.AddFileFromFunc("cluster-agent-status.log", func() ([]byte, error) { return statusComponent.GetStatus("text", true) }) //nolint:errcheck
		if err != nil {
			log.Errorf("Error getting the status of the DCA, %q", err)
			return
		}

	}

	if fb.IsLocal() {
		getLocalClusterAgentDiagnose(fb, diagnose) //nolint:errcheck
	} else {
		getClusterAgentDiagnose(fb, diagnose) //nolint:errcheck
	}

	remote := &flare.RemoteFlareProvider{
		Config: cfg,
		IPC:    ipc,
	}

	client := ipc.GetClient()

	flarecommon.GetDefaultLogFiles(fb, logFilePath)
	flarecommon.GetConfigFiles(cfg, fb, confSearchPaths)
	getClusterAgentConfigCheck(cfg, fb, client) //nolint:errcheck
	flarecommon.GetExpVar(ctx, cfg, fb, client) //nolint:errcheck
	getMetadataMap(ctx, fb)                     //nolint:errcheck
	if err := getClusterChecksMetadata(cfg, fb, client); err != nil {
		log.Debugf("Could not collect cluster checks metadata for flare: %v", err)
	}
	getClusterAgentClusterChecks(cfg, fb, client) //nolint:errcheck

	fb.AddFileFromFunc("agent-daemonset.yaml", getAgentDaemonSet)                                                                          //nolint:errcheck
	fb.AddFileFromFunc("cluster-agent-deployment.yaml", getClusterAgentDeployment)                                                         //nolint:errcheck
	fb.AddFileFromFunc("helm-values.yaml", getHelmValues)                                                                                  //nolint:errcheck
	fb.AddFileFromFunc("datadog-agent-cr.yaml", getDatadogAgentManifest)                                                                   //nolint:errcheck
	fb.AddFileFromFunc("envvars.log", func() ([]byte, error) { return flarecommon.GetEnvVars(cfg) })                                       //nolint:errcheck
	fb.AddFileFromFunc("telemetry.log", func() ([]byte, error) { return QueryDCAMetrics(cfg) })                                            //nolint:errcheck
	fb.AddFileFromFunc("autoscaler-list.json", func() ([]byte, error) { return getDCAAutoscalerList(cfg, remote) })                        //nolint:errcheck
	fb.AddFileFromFunc("local-autoscaling-check.json", func() ([]byte, error) { return getDCALocalAutoscalingWorkloadList(cfg, remote) })  //nolint:errcheck
	fb.AddFileFromFunc("tagger-list.json", func() ([]byte, error) { return getDCATaggerList(cfg, remote) })                                //nolint:errcheck
	fb.AddFileFromFunc("workload-list.log", func() ([]byte, error) { return getDCAWorkloadList(cfg, remote) })                             //nolint:errcheck
	fb.AddFileFromFunc("cluster-agent-metadata.json", func() ([]byte, error) { return getClusterAgentMetadataPayload(cfg, client) })       //nolint:errcheck
	fb.AddFileFromFunc("runtime_config_dump.yaml", func() ([]byte, error) { return flarecommon.MarshalDatadogRuntimeConfigDumpYAML(cfg) }) //nolint:errcheck
	fb.AddFileFromFunc("go-routine-dump.log", func() ([]byte, error) {
		return remote.GetGoRoutineDump(cfg.GetInt("metrics_port"))
	})
	getPerformanceProfileDCA(fb, pdata)
	getProfilingDataDCA(cfg, fb)

	if cfg.GetBool("external_metrics_provider.enabled") {
		getHPAStatus(ctx, fb) //nolint:errcheck
	}

	// No-op unless autoscaling reads its configuration from its own endpoint.
	if err := autoscalingrc.AddFlareFiles(fb, cfg); err != nil {
		// Debug is fine since the file does not always exist
		log.Debugf("Could not add the autoscaling remote configuration cache to the flare: %v", err)
	}
}

// QueryDCAMetrics gets the metrics payload exposed by the cluster agent
func QueryDCAMetrics(cfg model.Reader) ([]byte, error) {
	r, err := http.Get(fmt.Sprintf("http://localhost:%d/metrics", cfg.GetInt("metrics_port")))
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	return io.ReadAll(r.Body)
}

func getMetadataMap(_ context.Context, fb flaretypes.FlareBuilder) error {
	metaList := apiv1.NewMetadataResponse()
	cl, err := apiserver.GetAPIClient()
	if err != nil {
		metaList.Errors = "Can't create client to query the API Server: " + err.Error()
	} else {
		// Grab the metadata map for all nodes.
		metaList, err = apiserver.GetMetadataMapBundleOnAllNodes(cl)
		if err != nil {
			log.Infof("Error while collecting the cluster level metadata: %q", err)
		}
	}

	metaBytes, err := json.Marshal(metaList)
	if err != nil {
		return log.Errorf("Error while marshalling the cluster level metadata: %q", err)
	}

	str, err := render.FormatMetadataMapCLI(metaBytes)
	if err != nil {
		return log.Errorf("Error while rendering the cluster level metadata: %q", err)
	}

	return fb.AddFile("cluster-agent-metadatamapper.log", []byte(str))
}

// getClusterChecksMetadata collects cluster checks metadata from cluster agent
func getClusterChecksMetadata(cfg model.Reader, fb flaretypes.FlareBuilder, client ipc.HTTPClient) error {
	targetURL := url.URL{
		Scheme: "https",
		Host:   fmt.Sprintf("localhost:%v", cfg.GetInt("cluster_agent.cmd_port")),
		Path:   "/metadata/cluster-checks",
	}

	r, err := client.Get(targetURL.String(), ipchttp.WithCloseConnection)
	if err != nil {
		if len(r) > 0 {
			// If cluster checks metadata return an error, create a file indicating this
			return fb.AddFile("cluster-checks-metadata.json", []byte(fmt.Sprintf(`{"error": "cluster checks metadata unavailable: %s"}`, string(r))))
		}
		// If completely failed to query, create error file
		return fb.AddFile("cluster-checks-metadata.json", []byte(fmt.Sprintf(`{"error": "failed to query cluster checks metadata endpoint: %s"}`, err.Error())))
	}

	return fb.AddFile("cluster-checks-metadata.json", r)
}

func getClusterAgentClusterChecks(cfg model.Reader, fb flaretypes.FlareBuilder, client ipc.HTTPClient) error {
	var b bytes.Buffer

	writer := bufio.NewWriter(&b)
	GetClusterChecks(cfg, writer, ClusterChecksOptions{Verbose: true}, client) //nolint:errcheck
	writer.Flush()

	return fb.AddFile("clusterchecks.log", b.Bytes())
}

func getHPAStatus(_ context.Context, fb flaretypes.FlareBuilder) error {
	stats := make(map[string]interface{})
	apiCl, err := apiserver.GetAPIClient()
	if err != nil {
		stats["custommetrics"] = map[string]string{"Error": err.Error()}
	} else {
		stats["custommetrics"] = custommetrics.GetStatus(apiCl.Cl)
	}
	statsBytes, err := json.Marshal(stats)
	if err != nil {
		return log.Errorf("Error while marshalling the cluster level metadata: %q", err)
	}

	str, err := render.FormatHPAStatus(statsBytes)
	if err != nil {
		return log.Errorf("Could not collect custommetricsprovider.log: %s", err)
	}

	return fb.AddFile("custommetricsprovider.log", []byte(str))
}

func getClusterAgentConfigCheck(cfg model.Reader, fb flaretypes.FlareBuilder, client ipc.HTTPClient) error {
	var b bytes.Buffer

	writer := bufio.NewWriter(&b)
	GetClusterAgentConfigCheck(cfg, writer, true, client) //nolint:errcheck
	writer.Flush()

	return fb.AddFile("config-check.log", b.Bytes())
}

// GetClusterAgentConfigCheck gets config check from the server for cluster agent
func GetClusterAgentConfigCheck(cfg model.Reader, w io.Writer, withDebug bool, client ipc.HTTPClient) error {
	targetURL := url.URL{
		Scheme: "https",
		Host:   fmt.Sprintf("localhost:%v", cfg.GetInt("cluster_agent.cmd_port")),
		Path:   "config-check",
	}

	r, err := client.Get(targetURL.String(), ipchttp.WithLeaveConnectionOpen)
	if err != nil {
		if r != nil && string(r) != "" {
			return fmt.Errorf("the agent ran into an error while checking config: %s", string(r))
		}
		return fmt.Errorf("failed to query the agent (running?): %s", err)
	}

	cr := integration.ConfigCheckResponse{}
	err = json.Unmarshal(r, &cr)
	if err != nil {
		return err
	}

	flare.PrintConfigCheck(w, cr, withDebug)

	return nil
}

func getClusterAgentDiagnose(fb flaretypes.FlareBuilder, diagnose diagnose.Component) error {
	bytes, err := GetClusterAgentDiagnose(diagnose)
	if err != nil {
		return err
	}

	return fb.AddFile("diagnose.log", bytes)
}

func getLocalClusterAgentDiagnose(fb flaretypes.FlareBuilder, diagnose diagnose.Component) error {
	bytes, err := GetLocalClusterAgentDiagnose(diagnose)
	if err != nil {
		return err
	}

	return fb.AddFile("diagnose.log", bytes)
}

// dcaIPCHostPort returns `host:port` for the local cluster agent IPC
// endpoint, with IPv6 hosts properly bracketed.
func dcaIPCHostPort(cfg model.Reader) (string, error) {
	ipcAddress, err := pkgconfighelper.GetIPCAddress(cfg)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(ipcAddress, strconv.Itoa(cfg.GetInt("cluster_agent.cmd_port"))), nil
}

func getDCAAutoscalerList(cfg model.Reader, remote *flare.RemoteFlareProvider) ([]byte, error) {
	addr, err := dcaIPCHostPort(cfg)
	if err != nil {
		return nil, err
	}

	autoscalerListURL := fmt.Sprintf("https://%s/autoscaler-list", addr)

	r, err := remote.IPC.GetClient().Get(autoscalerListURL, ipchttp.WithCloseConnection)
	if err != nil {
		return nil, err
	}

	// Pretty print JSON output
	var b bytes.Buffer
	writer := bufio.NewWriter(&b)
	err = json.Indent(&b, r, "", "\t")
	if err != nil {
		return r, nil
	}
	writer.Flush()
	return b.Bytes(), nil
}

func getDCALocalAutoscalingWorkloadList(cfg model.Reader, remote *flare.RemoteFlareProvider) ([]byte, error) {
	addr, err := dcaIPCHostPort(cfg)
	if err != nil {
		return nil, err
	}
	localAutoscalingWorkloadListURL := fmt.Sprintf("https://%s/local-autoscaling-check", addr)
	r, err := remote.IPC.GetClient().Get(localAutoscalingWorkloadListURL, ipchttp.WithCloseConnection)
	if err != nil {
		return nil, err
	}

	// Pretty print JSON output
	var b bytes.Buffer
	writer := bufio.NewWriter(&b)
	err = json.Indent(&b, r, "", "\t")
	if err != nil {
		return r, nil
	}
	writer.Flush()
	return b.Bytes(), nil
}

func getDCATaggerList(cfg model.Reader, remote *flare.RemoteFlareProvider) ([]byte, error) {
	addr, err := dcaIPCHostPort(cfg)
	if err != nil {
		return nil, err
	}

	taggerListURL := fmt.Sprintf("https://%s/tagger-list", addr)

	return remote.GetTaggerList(taggerListURL)
}

func getDCAWorkloadList(cfg model.Reader, remote *flare.RemoteFlareProvider) ([]byte, error) {
	addr, err := dcaIPCHostPort(cfg)
	if err != nil {
		return nil, err
	}

	return remote.GetWorkloadList(fmt.Sprintf("https://%s/workload-list?verbose=true", addr))
}

func getClusterAgentMetadataPayload(cfg model.Reader, client ipc.HTTPClient) ([]byte, error) {
	targetURL := url.URL{
		Scheme: "https",
		Host:   fmt.Sprintf("localhost:%v", cfg.GetInt("cluster_agent.cmd_port")),
		Path:   "metadata/cluster-agent",
	}

	r, err := client.Get(targetURL.String(), ipchttp.WithCloseConnection)
	if err != nil {
		if r != nil && string(r) != "" {
			return nil, fmt.Errorf("the agent ran into an error while checking dca metadata: %s", string(r))
		}
		return nil, fmt.Errorf("failed to query the agent (running?): %s", err)
	}

	return r, nil
}

func getPerformanceProfileDCA(fb flaretypes.FlareBuilder, pdata ProfileData) {
	for name, data := range pdata {
		fb.AddFileWithoutScrubbing(filepath.Join("profiles", name), data) //nolint:errcheck
	}
}

// getProfilingDataDCA collects pprof data from the cluster agent when enable_profiling is set via RC.
func getProfilingDataDCA(cfg model.Reader, fb flaretypes.FlareBuilder) {
	args := fb.GetFlareArgs()
	if args.ProfileDuration <= 0 {
		return
	}

	// Apply blocking and mutex rates before collecting so the profiles contain data.
	// Go keeps both disabled at rate 0 by default; restore previous values when done.
	if args.ProfileBlockingRate > 0 {
		oldRate := profiling.GetBlockProfileRate()
		profiling.SetBlockProfileRate(args.ProfileBlockingRate)
		defer profiling.SetBlockProfileRate(oldRate)
	}
	if args.ProfileMutexFraction > 0 {
		oldFraction := profiling.GetMutexProfileFraction()
		profiling.SetMutexProfileFraction(args.ProfileMutexFraction)
		defer profiling.SetMutexProfileFraction(oldFraction)
	}

	seconds := int(args.ProfileDuration.Seconds())
	baseURL := fmt.Sprintf("http://127.0.0.1:%d/debug/pprof", cfg.GetInt("metrics_port"))

	for _, prof := range []struct{ name, path string }{
		{name: "cluster-agent-1st-heap.pprof", path: "/heap"},
		{name: "cluster-agent-cpu.pprof", path: fmt.Sprintf("/profile?seconds=%d", seconds)},
		{name: "cluster-agent-2nd-heap.pprof", path: "/heap"},
		{name: "cluster-agent-mutex.pprof", path: "/mutex"},
		{name: "cluster-agent-block.pprof", path: "/block"},
		{name: "cluster-agent.trace", path: fmt.Sprintf("/trace?seconds=%d", seconds)},
	} {
		b, err := dcaPprofGet(baseURL + prof.path)
		if err != nil {
			_ = fb.Logf("Error collecting pprof %s: %v", prof.name, err)
			continue
		}
		fb.AddFileWithoutScrubbing(filepath.Join("profiles", prof.name), b) //nolint:errcheck
	}
}

func dcaPprofGet(pprofURL string) ([]byte, error) {
	r, err := http.Get(pprofURL) //nolint:noctx
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pprof endpoint returned HTTP %d", r.StatusCode)
	}
	return io.ReadAll(r.Body)
}
