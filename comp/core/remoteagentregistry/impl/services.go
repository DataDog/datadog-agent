// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package remoteagentregistryimpl implements the remoteagentregistry component interface
package remoteagentregistryimpl

import (
	"context"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	flarebuilder "github.com/DataDog/datadog-agent/comp/core/flare/builder"
	registryutil "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/util"

	remoteagentregistry "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/def"
	remotehealth "github.com/DataDog/datadog-agent/comp/healthplatform/remotehealth/def"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/healthprovider"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// emitterMetricTagName is the label added to all metrics forwarded from a remote agent
	// to identify which agent produced them. Its value is the registered sanitized display name.
	emitterMetricTagName = "emitter"
)

// getRegisteredAgentStatuses queries every registered remote agent exposing the status service for its status details.
func (ra *remoteAgentRegistry) getRegisteredAgentStatuses() []remoteagentregistry.StatusData {
	client := func(ctx context.Context, remoteAgent *remoteAgentClient, opts ...grpc.CallOption) (*pb.GetStatusDetailsResponse, error) {
		return remoteAgent.GetStatusDetails(ctx, &pb.GetStatusDetailsRequest{}, opts...)
	}
	processor := func(details remoteagentregistry.RegisteredAgent, in *pb.GetStatusDetailsResponse, err error) remoteagentregistry.StatusData {
		out := remoteagentregistry.StatusData{
			RegisteredAgent: details,
		}

		if err != nil {
			out.FailureReason = fmt.Sprintf("Failed to query for status: %v", err)
			return out
		}

		// converting main section
		if in.MainSection != nil {
			out.MainSection = in.MainSection.Fields
		}

		// converting named sections
		sections := make(map[string]remoteagentregistry.StatusSection, len(in.NamedSections))
		for name, section := range in.NamedSections {
			if section != nil {
				sections[name] = section.Fields
			}
		}
		out.NamedSections = sections

		return out
	}

	return callAgentsForService(ra, StatusServiceName, client, processor)
}

func (ra *remoteAgentRegistry) collectHealth(ctx context.Context) []remotehealth.Snapshot {
	type healthResult struct {
		sessionID string
		remotehealth.Snapshot
	}
	client := func(ctx context.Context, agent *remoteAgentClient, opts ...grpc.CallOption) (*healthprovider.GetHealthIssuesResponse, error) {
		return agent.GetHealthIssues(ctx, &healthprovider.GetHealthIssuesRequest{}, opts...)
	}
	processor := func(agent remoteagentregistry.RegisteredAgent, response *healthprovider.GetHealthIssuesResponse, err error) healthResult {
		out := healthResult{sessionID: agent.SessionID, Snapshot: remotehealth.Snapshot{Owner: agent.Flavor, Failed: err != nil}}
		if err != nil {
			log.Debugf("Failed to query %s for health: %v", agent.Flavor, err)
			return out
		}
		for _, report := range response.GetReports() {
			out.Reports = append(out.Reports, proto.CloneOf(report))
		}
		return out
	}
	results := callAgentsForServiceFiltered(ctx, ra, HealthProviderServiceName, nil, ra.conf.GetDuration("remote_agent.registry.query_timeout"), client, processor)
	registered := make(map[string]string)
	for _, agent := range ra.GetRegisteredAgents() {
		registered[agent.SessionID] = agent.Flavor
	}
	byFlavor := make(map[string]remotehealth.Snapshot)
	for _, result := range results {
		if flavor, ok := registered[result.sessionID]; !ok || flavor != result.Owner {
			continue
		}
		snapshot := byFlavor[result.Owner]
		snapshot.Owner = result.Owner
		snapshot.Failed = snapshot.Failed || result.Failed
		snapshot.Reports = append(snapshot.Reports, result.Reports...)
		byFlavor[result.Owner] = snapshot
	}
	snapshots := make([]remotehealth.Snapshot, 0, len(byFlavor))
	for _, snapshot := range byFlavor {
		snapshots = append(snapshots, snapshot)
	}
	return snapshots
}

// flareQueryTimeout is the budget for collecting remote agents' flare files:
// they run their flare providers in parallel with flare_provider_timeout each,
// so allow double.
func (ra *remoteAgentRegistry) flareQueryTimeout(flarebuilder.FlareBuilder) time.Duration {
	return 2 * ra.conf.GetDuration("flare_provider_timeout")
}

func (ra *remoteAgentRegistry) fillFlare(ctx context.Context, builder flarebuilder.FlareBuilder) error {
	client := func(ctx context.Context, remoteAgent *remoteAgentClient, opts ...grpc.CallOption) (*pb.GetFlareFilesResponse, error) {
		return remoteAgent.GetFlareFiles(ctx, &pb.GetFlareFilesRequest{}, opts...)
	}
	processor := func(details remoteagentregistry.RegisteredAgent, resp *pb.GetFlareFilesResponse, err error) *remoteagentregistry.FlareData {
		if err != nil {
			// The remote agent is registered but unreachable (crashed, gRPC failure, timeout).
			// Surface the error as UNREACHABLE.txt without blocking the rest of the flare.
			log.Warnf("Remote agent %q could not be reached during flare collection: %v", details.DisplayName, err)
			return &remoteagentregistry.FlareData{
				RegisteredAgent: details,
				Files: map[string][]byte{
					"UNREACHABLE.txt": []byte(fmt.Sprintf("%s could not be reached: %v\n", details.DisplayName, err)),
				},
			}
		}
		return &remoteagentregistry.FlareData{
			RegisteredAgent: details,
			Files:           resp.Files,
		}
	}

	// We've collected all the flare data we can, so now we add it to the flare builder.
	for _, flareData := range callAgentsForServiceWithTimeout(ctx, ra, FlareServiceName, ra.flareQueryTimeout(builder), client, processor) {
		if flareData == nil {
			continue
		}

		for fileName, fileData := range flareData.Files {
			// The flare builder already logs errors, so we can ignore them here.
			// an error here should not prevent the flare from being created.
			//nolint:errcheck
			builder.AddFile(fmt.Sprintf("%s/%s", flareData.RegisteredAgent.SanitizedDisplayName, registryutil.SanitizeFileName(fileName)), fileData)
		}
	}

	return nil
}

type registryCollector struct {
	registry       *remoteAgentRegistry
	telemetryStore *telemetryStore
}

func newRegistryCollector(registry *remoteAgentRegistry, telemetryStore *telemetryStore) prometheus.Collector {
	return &registryCollector{
		registry:       registry,
		telemetryStore: telemetryStore,
	}
}

func (ra *remoteAgentRegistry) registerCollector() {
	ra.telemetry.RegisterCollector(newRegistryCollector(ra, ra.telemetryStore))
}

func (c *registryCollector) Describe(_ chan<- *prometheus.Desc) {
}

func (c *registryCollector) Collect(ch chan<- prometheus.Metric) {
	c.GetRegisteredAgentsTelemetry(ch)
}

func (c *registryCollector) GetRegisteredAgentsTelemetry(ch chan<- prometheus.Metric) {
	// Counters and histograms are exposed as the increases observed since the Core Agent first saw each remote process
	// (see remote_telemetry.go), not as the running totals of the remote process.
	c.registry.collectTelemetry(c.registry.newestRegistrationFilter(), func(m prometheus.Metric) { ch <- m })
}

func canonicalMetricLabels(incoming []*dto.LabelPair, registeredEmitter string) ([]string, []string) {
	labelNames := make([]string, 0, len(incoming)+1)
	labelValues := make([]string, 0, len(incoming)+1)
	labelNames = append(labelNames, emitterMetricTagName)
	labelValues = append(labelValues, registeredEmitter)
	for _, label := range incoming {
		if label.GetName() == emitterMetricTagName {
			continue
		}
		labelNames = append(labelNames, label.GetName())
		labelValues = append(labelValues, label.GetValue())
	}
	return labelNames, labelValues
}
