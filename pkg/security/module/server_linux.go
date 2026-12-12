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
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/proto/api"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/inuse"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	"github.com/DataDog/datadog-agent/pkg/security/serializers"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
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

// collectSBOMS queues the usage reports of the recorder of the probe for the
// streams, and returns the recorder, which replays them to a stream that
// opens, or nil without one. A queue holds one report of each workload, so the
// report of a workload always takes its place there.
func (a *SBOMAPIServer) collectSBOMS() usageReplayer {
	recorder := a.usageRecorder()
	if recorder == nil {
		return nil
	}
	recorder.SetSend(func(report *usage.Report) bool {
		if dropped := a.sboms.push(report); dropped > 0 {
			recorder.CountForwardDropped(dropped)
			seclog.Warnf("dropping the oldest usage report waiting to be sent")
		}
		return true
	})
	return recorder
}

// GetSBOMStream handles SBOM stream requests. A stream starts with the current
// usage report of every workload, then gets each report that comes while it is
// open.
func (a *SBOMAPIServer) GetSBOMStream(_ *sbompb.SBOMStreamParams, stream sbompb.SBOMCollector_GetSBOMStreamServer) error {
	recorder := a.usageRecorder()
	q := a.sboms.subscribe()
	seclog.Infof("DIAG SBOM stream opened")
	var unsent []*usage.Report
	defer func() {
		seclog.Infof("DIAG SBOM stream ended, %d unsent", len(unsent))
		if dropped := a.sboms.unsubscribe(q, unsent); dropped > 0 && recorder != nil {
			recorder.CountForwardDropped(dropped)
		}
	}()

	if a.replayer != nil {
		a.replayer.Replay(func(report *usage.Report) {
			if q.push(report) && recorder != nil {
				recorder.CountForwardDropped(1)
			}
		})
	}

	for {
		select {
		case <-stream.Context().Done():
			return nil
		case <-a.stopChan:
			return nil
		case <-q.ready:
			var err error
			batch := q.take()
			seclog.Infof("DIAG SBOM stream sending %d reports", len(batch))
			if unsent, err = sendUsage(stream, batch, recorder); err != nil {
				seclog.Infof("DIAG SBOM stream send failed: %v", err)
				return err
			}
		}
	}
}

// sendUsage sends reports on stream, and counts them on recorder, if any. It
// returns the reports from the first that it failed to send.
func sendUsage(stream sbompb.SBOMCollector_GetSBOMStreamServer, reports []*usage.Report, recorder *inuse.Recorder) ([]*usage.Report, error) {
	for i, report := range reports {
		if err := stream.Send(usageMessage(report)); err != nil {
			return reports[i:], fmt.Errorf("failed to send a usage report: %w", err)
		}
		if recorder != nil {
			recorder.CountForwarded()
		}
	}
	return nil, nil
}

// servesUsage reports whether the server sends the runtime usage of packages:
// the probe must record it, as the eBPF probe does.
func (a *SBOMAPIServer) servesUsage() bool {
	return a.usageRecorder() != nil
}

// usageRecorder returns the usage recorder of the probe, if any.
func (a *SBOMAPIServer) usageRecorder() *inuse.Recorder {
	if a.probe == nil {
		return nil
	}
	if ebpfProbe, ok := a.probe.PlatformProbe.(*probe.EBPFProbe); ok {
		return ebpfProbe.Resolvers.UsageRecorder
	}
	return nil
}

// usageMessage returns the message of report on the SBOM stream, whose kind and
// ID name the workload of the report.
func usageMessage(report *usage.Report) *sbompb.SBOMMessage {
	msg := &sbompb.SBOMMessage{Usage: sbompkg.UsageToProto(report)}
	switch key := sbompkg.UsageKeyOf(report); key.Kind {
	case usage.KeyHost:
		msg.Kind = sbompkg.HostKind
	case usage.KeyImage:
		msg.Kind, msg.ID = string(workloadmeta.KindContainerImageMetadata), key.ID
	default:
		msg.Kind, msg.ID = string(workloadmeta.KindContainer), key.ID
	}
	return msg
}
