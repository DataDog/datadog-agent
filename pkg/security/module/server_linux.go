// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package module

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	sbompb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/sbom"
	sbompkg "github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/proto/api"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	"github.com/DataDog/datadog-agent/pkg/security/serializers"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/containerd/containerd/v2/pkg/protobuf/proto"
)

// DumpDiscarders handles discarder dump requests
func (a *APIServer) DumpDiscarders(_ context.Context, _ *api.DumpDiscardersParams) (*api.DumpDiscardersMessage, error) {
	filePath, err := a.probe.DumpDiscarders()
	if err != nil {
		return nil, err
	}
	seclog.Infof("Discarder dump file path: %s", filePath)

	return &api.DumpDiscardersMessage{DumpFilename: filePath}, nil
}

// DumpProcessCache handles process cache dump requests
func (a *APIServer) DumpProcessCache(_ context.Context, params *api.DumpProcessCacheParams) (*api.SecurityDumpProcessCacheMessage, error) {
	p, ok := a.probe.PlatformProbe.(*probe.EBPFProbe)
	if !ok {
		return nil, errors.New("not supported")
	}

	var (
		filename string
		err      error
	)

	switch params.Format {
	case "json":
		jsonContent, err := p.Resolvers.ProcessResolver.ToJSON(true)
		if err != nil {
			return nil, err
		}

		dump, err := os.CreateTemp("/tmp", "process-cache-dump-*.json")
		if err != nil {
			return nil, err
		}

		defer dump.Close()

		filename = dump.Name()
		if err := os.Chmod(dump.Name(), 0400); err != nil {
			return nil, err
		}

		if _, err := dump.Write(jsonContent); err != nil {
			return nil, err
		}

	case "dot", "":
		filename, err = p.Resolvers.ProcessResolver.ToDot(params.WithArgs)
		if err != nil {
			return nil, err
		}
	}

	return &api.SecurityDumpProcessCacheMessage{
		Filename: filename,
	}, nil
}

// DumpActivity handles an activity dump request
func (a *APIServer) DumpActivity(_ context.Context, params *api.ActivityDumpParams) (*api.ActivityDumpMessage, error) {
	p, ok := a.probe.PlatformProbe.(*probe.EBPFProbe)
	if !ok {
		return nil, errors.New("not supported")
	}

	if manager := p.GetProfileManager(); manager != nil {
		msg, err := manager.DumpActivity(params)
		if err != nil {
			seclog.Errorf("%s", err.Error())
		}
		return msg, nil
	}

	return nil, errors.New("monitor not configured")
}

// ListActivityDumps returns the list of active dumps
func (a *APIServer) ListActivityDumps(_ context.Context, params *api.ActivityDumpListParams) (*api.ActivityDumpListMessage, error) {
	p, ok := a.probe.PlatformProbe.(*probe.EBPFProbe)
	if !ok {
		return nil, errors.New("not supported")
	}

	if manager := p.GetProfileManager(); manager != nil {
		msg, err := manager.ListActivityDumps(params)
		if err != nil {
			seclog.Errorf("%s", err.Error())
		}
		return msg, nil
	}

	return nil, errors.New("monitor not configured")
}

// StopActivityDump stops an active activity dump if it exists
func (a *APIServer) StopActivityDump(_ context.Context, params *api.ActivityDumpStopParams) (*api.ActivityDumpStopMessage, error) {
	p, ok := a.probe.PlatformProbe.(*probe.EBPFProbe)
	if !ok {
		return nil, errors.New("not supported")
	}

	if manager := p.GetProfileManager(); manager != nil {
		msg, err := manager.StopActivityDump(params)
		if err != nil {
			seclog.Errorf("%s", err.Error())
		}
		return msg, nil
	}

	return nil, errors.New("monitor not configured")
}

// TranscodingRequest encodes an activity dump following the requested parameters
func (a *APIServer) TranscodingRequest(_ context.Context, params *api.TranscodingRequestParams) (*api.TranscodingRequestMessage, error) {
	p, ok := a.probe.PlatformProbe.(*probe.EBPFProbe)
	if !ok {
		return nil, errors.New("not supported")
	}

	if manager := p.GetProfileManager(); manager != nil {
		msg, err := manager.GenerateTranscoding(params)
		if err != nil {
			seclog.Errorf("%s", err.Error())
		}
		return msg, nil
	}

	return nil, errors.New("monitor not configured")
}

// ListSecurityProfiles returns the list of security profiles
func (a *APIServer) ListSecurityProfiles(_ context.Context, params *api.SecurityProfileListParams) (*api.SecurityProfileListMessage, error) {
	p, ok := a.probe.PlatformProbe.(*probe.EBPFProbe)
	if !ok {
		return nil, errors.New("not supported")
	}

	if manager := p.GetProfileManager(); manager != nil {
		msg, err := manager.ListSecurityProfiles(params)
		if err != nil {
			seclog.Errorf("%s", err.Error())
		}
		return msg, nil
	}

	return nil, errors.New("monitor not configured")
}

// SaveSecurityProfile saves the requested security profile to disk
func (a *APIServer) SaveSecurityProfile(_ context.Context, params *api.SecurityProfileSaveParams) (*api.SecurityProfileSaveMessage, error) {
	p, ok := a.probe.PlatformProbe.(*probe.EBPFProbe)
	if !ok {
		return nil, errors.New("not supported")
	}

	if manager := p.GetProfileManager(); manager != nil {
		msg, err := manager.SaveSecurityProfile(params)
		if err != nil {
			seclog.Errorf("%s", err.Error())
		}
		return msg, nil
	}

	return nil, errors.New("monitor not configured")
}

func (a *APIServer) fillStatusPlatform(apiStatus *api.Status) error {
	p, ok := a.probe.PlatformProbe.(*probe.EBPFProbe)
	if ok {
		status := p.GetConstantFetcherStatus()

		constants := make([]*api.ConstantValueAndSource, 0, len(status.Values))
		for _, v := range status.Values {
			constants = append(constants, &api.ConstantValueAndSource{
				ID:     v.ID,
				Value:  v.Value,
				Source: v.FetcherName,
			})
		}

		apiStatus.Environment = &api.EnvironmentStatus{
			Constants: &api.ConstantFetcherStatus{
				Fetchers: status.Fetchers,
				Values:   constants,
			},
			KernelLockdown:  string(kernel.GetLockdownMode()),
			UseMmapableMaps: p.GetKernelVersion().HaveMmapableMaps(),
			UseRingBuffer:   p.GetUseRingBuffers(),
			UseFentry:       p.GetUseFentry(),
			UseTCX:          p.GetUseTCX(),
		}

		envErrors := p.VerifyEnvironment()
		if envErrors != nil {
			apiStatus.Environment.Warnings = make([]string, len(envErrors.Errors))
			for i, err := range envErrors.Errors {
				apiStatus.Environment.Warnings[i] = err.Error()
			}
		}
	}
	return nil
}

// DumpNetworkNamespace handles network namespace cache dump requests
func (a *APIServer) DumpNetworkNamespace(_ context.Context, params *api.DumpNetworkNamespaceParams) (*api.DumpNetworkNamespaceMessage, error) {
	p, ok := a.probe.PlatformProbe.(*probe.EBPFProbe)
	if !ok {
		return nil, errors.New("not supported")
	}

	return p.Resolvers.NamespaceResolver.DumpNetworkNamespaces(params), nil
}

// RunSelfTest runs self test and then reload the current policies
func (a *APIServer) RunSelfTest(_ context.Context, _ *api.RunSelfTestParams) (*api.SecuritySelfTestResultMessage, error) {
	if a.cwsConsumer == nil {
		return nil, errors.New("failed to found module in APIServer")
	}

	if a.selfTester == nil {
		return &api.SecuritySelfTestResultMessage{
			Ok:    false,
			Error: "self-tests are disabled",
		}, nil
	}

	if _, err := a.cwsConsumer.RunSelfTest(true); err != nil {
		return &api.SecuritySelfTestResultMessage{
			Ok:    false,
			Error: err.Error(),
		}, nil
	}

	return &api.SecuritySelfTestResultMessage{
		Ok:    true,
		Error: "",
	}, nil
}

func (a *APIServer) collectOSReleaseData() {
	p, ok := a.probe.PlatformProbe.(*probe.EBPFProbe)
	if !ok {
		return
	}

	kv := p.GetKernelVersion()

	a.kernelVersion = kv.Code.String()
	a.distribution = fmt.Sprintf("%s - %s", kv.OsRelease["ID"], kv.OsRelease["VERSION_ID"])
}

type sshSessionPatcher = *probe.SSHUserSessionPatcher

// createSSHSessionPatcher creates an SSH session patcher for Linux
func createSSHSessionPatcher(ev *model.Event, p *probe.Probe) sshSessionPatcher {
	// Early return if SSH user sessions are disabled
	if !p.Config.RuntimeSecurity.SSHUserSessionsEnabled {
		return nil
	}

	// Check if SSH session exists
	if ev.ProcessContext.UserSession.SSHSessionID != 0 {
		// Access the EBPFProbe to get the UserSessionsResolver
		if ebpfProbe, ok := p.PlatformProbe.(*probe.EBPFProbe); ok {
			// without the auth log tailer nothing will ever resolve the session, don't make the
			// event wait for it
			if !ebpfProbe.Resolvers.UserSessionsResolver.SSHSessionsResolvable() {
				return nil
			}

			// Create the user session context serializer
			userSessionCtx := &serializers.SSHSessionContextSerializer{
				SSHSessionID:  strconv.FormatUint(uint64(ev.ProcessContext.UserSession.SSHSessionID), 16),
				SSHClientPort: ev.ProcessContext.UserSession.SSHClientPort,
				SSHClientIP:   utils.GetIPStringFromIPNet(ev.ProcessContext.UserSession.SSHClientIP),
			}
			return probe.NewSSHUserSessionPatcher(
				userSessionCtx,
				ebpfProbe.Resolvers.UserSessionsResolver,
				ev.ProcessContext.UserSession.SSHDPid,
			)
		}
	}
	return nil
}

// collectSBOMS queues the reports of the SBOM resolver of the probe for the
// streams, and returns the resolver, which replays them to a stream that
// opens, or nil without one.
func (a *SBOMAPIServer) collectSBOMS() sbomReplayer {
	ebpfProbe, ok := a.probe.PlatformProbe.(*probe.EBPFProbe)
	if !ok {
		return nil
	}
	sbomResolver := ebpfProbe.Resolvers.SBOMResolver
	if sbomResolver == nil {
		return nil
	}

	seclog.Debugf("registering SBOM listener")
	if err := sbomResolver.RegisterListener(sbom.SBOMComputed, func(sbom *sbompkg.ScanResult) {
		if dropped := a.sboms.push(sbom); dropped > 0 {
			for range dropped {
				sbomResolver.CountEnrichedSBOMForwardDropped()
			}
			seclog.Warnf("dropping the oldest SBOM report waiting to be sent")
		}
		seclog.Debugf("SBOM for %s queued for the core agent", sbomWorkload(sbom))
	}); err != nil {
		seclog.Errorf("failed to register SBOM listener: %s", err)
	}
	return sbomResolver
}

// sbomWorkload names the workload of an SBOM report in logs. The report of the
// host has an empty container ID.
func sbomWorkload(report *sbompkg.ScanResult) string {
	if report.RequestID == "" {
		return "the host"
	}
	return report.RequestID
}

// GetSBOMStream handles SBOM stream requests. A stream starts with the current
// report of every SBOM forwarded at least once, once the probe has played its
// snapshot, then gets each report that comes while it is open.
func (a *SBOMAPIServer) GetSBOMStream(_ *sbompb.SBOMStreamParams, stream sbompb.SBOMCollector_GetSBOMStreamServer) error {
	resolver := a.sbomResolver()
	q := a.sboms.subscribe()
	var unsent []*sbompkg.ScanResult
	defer func() {
		for range a.sboms.unsubscribe(q, unsent) {
			if resolver != nil {
				resolver.CountEnrichedSBOMForwardDropped()
			}
		}
	}()

	if a.replayer != nil {
		select {
		case <-a.replayer.Ready():
		case <-stream.Context().Done():
			return nil
		case <-a.stopChan:
			return nil
		}
		push := func(report *sbompkg.ScanResult) {
			if q.push(report) && resolver != nil {
				resolver.CountEnrichedSBOMForwardDropped()
			}
		}
		flush := func() error {
			var err error
			unsent, err = sendSBOMs(stream, q.take(), resolver)
			return err
		}
		if err := a.replayer.Replay(push, flush); err != nil {
			return err
		}
	}

	for {
		select {
		case <-stream.Context().Done():
			return nil
		case <-a.stopChan:
			return nil
		case <-q.ready:
			var err error
			if unsent, err = sendSBOMs(stream, q.take(), resolver); err != nil {
				return err
			}
		}
	}
}

// sendSBOMs sends reports on stream, and counts them on resolver, if any. It
// returns the reports from the first that it failed to send.
func sendSBOMs(stream sbompb.SBOMCollector_GetSBOMStreamServer, reports []*sbompkg.ScanResult, resolver *sbom.Resolver) ([]*sbompkg.ScanResult, error) {
	for i, report := range reports {
		sent, err := sendSBOM(stream, report)
		if err != nil {
			return reports[i:], err
		}
		if resolver == nil {
			continue
		}
		if sent {
			resolver.CountEnrichedSBOMForwarded()
		} else {
			resolver.CountEnrichedSBOMForwardDropped()
		}
	}
	return nil, nil
}

// servesUsage reports whether the server sends the runtime usage of packages:
// the probe must resolve SBOMs, as the eBPF probe does.
func (a *SBOMAPIServer) servesUsage() bool {
	return a.sbomResolver() != nil
}

// sbomResolver returns the SBOM resolver of the probe, if any.
func (a *SBOMAPIServer) sbomResolver() *sbom.Resolver {
	if a.probe == nil {
		return nil
	}
	if ebpfProbe, ok := a.probe.PlatformProbe.(*probe.EBPFProbe); ok {
		return ebpfProbe.Resolvers.SBOMResolver
	}
	return nil
}

// sendSBOM sends sbom on stream and reports whether it did. A report that fails
// to marshal is dropped.
func sendSBOM(stream sbompb.SBOMCollector_GetSBOMStreamServer, sbom *sbompkg.ScanResult) (bool, error) {
	seclog.Debugf("received SBOM for %s, forwarding to core agent", sbomWorkload(sbom))

	data, err := proto.Marshal(sbom.Report.ToCycloneDX())
	if err != nil {
		seclog.Errorf("failed to marshal SBOM for %s: %v", sbomWorkload(sbom), err)
		return false, nil
	}

	// The report of the host is the one with an empty container ID.
	kind := string(workloadmeta.KindContainer)
	if sbom.RequestID == "" {
		kind = sbompkg.HostKind
	}

	msg := &sbompb.SBOMMessage{
		Data: data,
		Kind: kind,
		ID:   sbom.RequestID,
	}

	if err := stream.Send(msg); err != nil {
		return false, fmt.Errorf("failed to send SBOM: %s", err)
	}

	log.Debugf("Forwarding SBOM for %s to core agent", sbomWorkload(sbom))
	return true, nil
}
