// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package module

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	sbompb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/sbom"
	sbompkg "github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom"
	sbomtypes "github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom/types"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/usersessions"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/serializers"
)

// TestPendingMsgIsResolvedSSHSession makes sure that an event of an SSH session waits for its
// authentication log line to be tailed, but only for a bounded number of retries, and only once per
// session: the retry queue is ordered, so waiting longer would delay all the following events.
func TestPendingMsgIsResolvedSSHSession(t *testing.T) {
	resolver, err := usersessions.NewResolver(64, true)
	require.NoError(t, err)

	newPatcher := func() sshSessionPatcher {
		return probe.NewSSHUserSessionPatcher(
			&serializers.SSHSessionContextSerializer{
				SSHClientIP:   "127.0.0.1",
				SSHClientPort: 38835,
			},
			resolver,
			4242,
		)
	}
	newMsg := func(retry int) *pendingMsg {
		return &pendingMsg{
			ruleID:            "test-rule",
			retry:             retry,
			sshSessionPatcher: newPatcher(),
		}
	}
	maxRetry := newPatcher().MaxRetry()

	// the auth log line has not been tailed yet, the event must be held back
	assert.False(t, newMsg(0).isResolved(), "event must wait for the ssh session to be resolved")
	assert.False(t, newMsg(maxRetry-1).isResolved(), "event must wait until its retry budget is exhausted")

	// budget exhausted: the event is sent as is, and the session is flagged so that the next events
	// of the same session are not delayed anymore
	key := usersessions.SSHSessionKey{SSHDPid: "4242", IP: "127.0.0.1", Port: "38835"}
	assert.False(t, resolver.IsSSHSessionUnresolved(key))
	assert.True(t, newMsg(maxRetry).isResolved(), "event must be sent once the retry budget is exhausted")
	assert.True(t, resolver.IsSSHSessionUnresolved(key), "the ssh session must be flagged as unresolved")

	// following events of that session must not be delayed
	assert.True(t, newMsg(0).isResolved(), "events of an unresolved session must not be delayed")
}

// sbomStream hands over the messages GetSBOMStream sends, or fails to send
// them when broken.
type sbomStream struct {
	ctx context.Context
	grpc.ServerStream
	sent   chan *sbompb.SBOMMessage
	broken bool
}

func (s *sbomStream) Context() context.Context {
	return s.ctx
}

func (s *sbomStream) Send(msg *sbompb.SBOMMessage) error {
	if s.broken {
		return errors.New("broken stream")
	}
	s.sent <- msg
	return nil
}

// TestGetSBOMStreamKind checks that the report of the host, the one with an
// empty container ID, reaches the core agent under the host kind, and the
// report of a container under the container kind.
func TestGetSBOMStreamKind(t *testing.T) {
	tests := []struct {
		requestID string
		want      string
	}{
		{requestID: "", want: sbompkg.HostKind},
		{requestID: "0123456789ab", want: string(workloadmeta.KindContainer)},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			server := &SBOMAPIServer{
				sboms:    newSBOMStreams(1),
				stopChan: make(chan struct{}),
			}
			server.sboms.push(&sbompkg.ScanResult{
				Report:    sbom.NewPackagesReport(nil, containerutils.ContainerID(tt.requestID)),
				RequestID: tt.requestID,
			})

			stream := &sbomStream{ctx: t.Context(), sent: make(chan *sbompb.SBOMMessage, 1)}
			done := make(chan error)
			go func() {
				done <- server.GetSBOMStream(&sbompb.SBOMStreamParams{}, stream)
			}()

			var msg *sbompb.SBOMMessage
			select {
			case msg = <-stream.sent:
			case err := <-done:
				t.Fatalf("GetSBOMStream returned before sending: %v", err)
			}

			close(server.stopChan)
			if err := <-done; err != nil {
				t.Fatalf("GetSBOMStream: %v", err)
			}

			if msg.Kind != tt.want {
				t.Errorf("kind = %q, want %q", msg.Kind, tt.want)
			}
			if msg.ID != tt.requestID {
				t.Errorf("ID = %q, want %q", msg.ID, tt.requestID)
			}
		})
	}
}

// TestSendSBOMDropsUnmarshalableReport checks that a report that fails to
// marshal goes nowhere and reads as unsent.
func TestSendSBOMDropsUnmarshalableReport(t *testing.T) {
	stream := &sbomStream{ctx: t.Context(), sent: make(chan *sbompb.SBOMMessage, 1)}
	report := sbom.NewPackagesReport([]sbomtypes.Package{{Name: "\xff"}}, "0123456789ab")

	sent, err := sendSBOM(stream, &sbompkg.ScanResult{Report: report, RequestID: "0123456789ab"})
	require.NoError(t, err)
	assert.False(t, sent)
	assert.Empty(t, stream.sent)
}

// TestGetSBOMStreamRequeuesFailedSend checks that a report the stream fails to
// send waits for the next stream, as the core agent reconnects.
func TestGetSBOMStreamRequeuesFailedSend(t *testing.T) {
	server := &SBOMAPIServer{
		sboms:    newSBOMStreams(1),
		stopChan: make(chan struct{}),
	}
	server.sboms.push(&sbompkg.ScanResult{
		Report:    sbom.NewPackagesReport(nil, "0123456789ab"),
		RequestID: "0123456789ab",
	})

	broken := &sbomStream{ctx: t.Context(), broken: true}
	if err := server.GetSBOMStream(&sbompb.SBOMStreamParams{}, broken); err == nil {
		t.Fatalf("GetSBOMStream returned no error on a broken stream")
	}

	stream := &sbomStream{ctx: t.Context(), sent: make(chan *sbompb.SBOMMessage, 1)}
	done := make(chan error)
	go func() {
		done <- server.GetSBOMStream(&sbompb.SBOMStreamParams{}, stream)
	}()

	select {
	case msg := <-stream.sent:
		if msg.ID != "0123456789ab" {
			t.Errorf("ID = %q, want 0123456789ab", msg.ID)
		}
	case err := <-done:
		t.Fatalf("GetSBOMStream returned before sending: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatalf("the requeued report was never sent")
	}

	close(server.stopChan)
	if err := <-done; err != nil {
		t.Fatalf("GetSBOMStream: %v", err)
	}
}

// replayedSBOMs replays its reports to each stream that opens, as the SBOM
// resolver does.
type replayedSBOMs []*sbompkg.ScanResult

func (r replayedSBOMs) Replay(push func(*sbompkg.ScanResult), flush func() error) error {
	for _, result := range r {
		push(result)
		if err := flush(); err != nil {
			return err
		}
	}
	return nil
}

func (r replayedSBOMs) Ready() <-chan struct{} {
	ready := make(chan struct{})
	close(ready)
	return ready
}

// snapshotSBOMs replays its reports once ready closes, as the SBOM resolver
// does once the probe has played its snapshot.
type snapshotSBOMs struct {
	replayedSBOMs
	ready chan struct{}
}

func (s snapshotSBOMs) Ready() <-chan struct{} {
	return s.ready
}

// streamOnce runs GetSBOMStream on stream until it waits, stops it, and returns
// the report it sent, if any. It must run in a synctest bubble.
func streamOnce(server *SBOMAPIServer, stream *sbomStream) (*sbompb.SBOMMessage, error) {
	done := make(chan error, 1)
	go func() {
		done <- server.GetSBOMStream(&sbompb.SBOMStreamParams{}, stream)
	}()
	synctest.Wait()

	var msg *sbompb.SBOMMessage
	select {
	case msg = <-stream.sent:
	default:
	}
	close(server.stopChan)
	return msg, <-done
}

// TestGetSBOMStreamReplays checks that a stream that opens gets the current
// report of every SBOM, as the core agent does when it reconnects or restarts.
func TestGetSBOMStreamReplays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &SBOMAPIServer{
			sboms: newSBOMStreams(1),
			replayer: replayedSBOMs{{
				Report:    sbom.NewPackagesReport(nil, "0123456789ab"),
				RequestID: "0123456789ab",
			}},
			stopChan: make(chan struct{}),
		}

		msg, err := streamOnce(server, &sbomStream{ctx: t.Context(), sent: make(chan *sbompb.SBOMMessage, 1)})
		if err != nil {
			t.Fatalf("GetSBOMStream: %v", err)
		}
		if msg == nil {
			t.Fatalf("GetSBOMStream sent no report")
		}
		if msg.ID != "0123456789ab" {
			t.Errorf("ID = %q, want 0123456789ab", msg.ID)
		}
	})
}

// TestGetSBOMStreamWaitsForSnapshot checks that a stream that opens before the
// probe plays its snapshot gets the report of the host only after it.
func TestGetSBOMStreamWaitsForSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ready := make(chan struct{})
		server := &SBOMAPIServer{
			sboms: newSBOMStreams(1),
			replayer: snapshotSBOMs{
				replayedSBOMs: replayedSBOMs{{Report: sbom.NewPackagesReport(nil, "")}},
				ready:         ready,
			},
			stopChan: make(chan struct{}),
		}
		stream := &sbomStream{ctx: t.Context(), sent: make(chan *sbompb.SBOMMessage, 1)}
		done := make(chan error, 1)
		go func() {
			done <- server.GetSBOMStream(&sbompb.SBOMStreamParams{}, stream)
		}()

		synctest.Wait()
		select {
		case <-stream.sent:
			t.Fatalf("GetSBOMStream sent the report of the host before the snapshot")
		default:
		}

		close(ready)
		synctest.Wait()
		select {
		case msg := <-stream.sent:
			if msg.Kind != sbompkg.HostKind {
				t.Errorf("kind = %q, want %q", msg.Kind, sbompkg.HostKind)
			}
		default:
			t.Errorf("GetSBOMStream sent no report after the snapshot")
		}

		close(server.stopChan)
		if err := <-done; err != nil {
			t.Fatalf("GetSBOMStream: %v", err)
		}
	})
}

// TestGetSBOMStreamBroadcast checks that every open stream gets a report, as a
// command such as agent check streams next to the core agent.
func TestGetSBOMStreamBroadcast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &SBOMAPIServer{
			sboms:    newSBOMStreams(1),
			stopChan: make(chan struct{}),
		}
		streams := []*sbomStream{
			{ctx: t.Context(), sent: make(chan *sbompb.SBOMMessage, 1)},
			{ctx: t.Context(), sent: make(chan *sbompb.SBOMMessage, 1)},
		}
		done := make(chan error, len(streams))
		for _, stream := range streams {
			go func() {
				done <- server.GetSBOMStream(&sbompb.SBOMStreamParams{}, stream)
			}()
		}
		synctest.Wait()

		server.sboms.push(&sbompkg.ScanResult{
			Report:    sbom.NewPackagesReport(nil, "0123456789ab"),
			RequestID: "0123456789ab",
		})
		synctest.Wait()

		for i, stream := range streams {
			select {
			case msg := <-stream.sent:
				if msg.ID != "0123456789ab" {
					t.Errorf("stream %d: ID = %q, want 0123456789ab", i, msg.ID)
				}
			default:
				t.Errorf("stream %d got no report", i)
			}
		}

		close(server.stopChan)
		for range streams {
			if err := <-done; err != nil {
				t.Errorf("GetSBOMStream: %v", err)
			}
		}
	})
}

// TestRegisterSBOMCollector checks that system-probe serves the SBOM collector
// where its probe resolves SBOMs, whose usage the core agent waits for.
func TestRegisterSBOMCollector(t *testing.T) {
	tests := []struct {
		name   string
		probe  *probe.Probe
		served bool
	}{
		{
			name:   "eBPF probe with an SBOM resolver",
			probe:  &probe.Probe{PlatformProbe: &probe.EBPFProbe{Resolvers: &resolvers.EBPFResolvers{SBOMResolver: &sbom.Resolver{}}}},
			served: true,
		},
		{
			name:  "eBPF probe without an SBOM resolver",
			probe: &probe.Probe{PlatformProbe: &probe.EBPFProbe{Resolvers: &resolvers.EBPFResolvers{}}},
		},
		{
			name:  "eBPF-less probe",
			probe: &probe.Probe{PlatformProbe: &probe.EBPFLessProbe{}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := grpc.NewServer()
			registerSBOMCollector(server, &SBOMAPIServer{probe: tt.probe})
			_, served := server.GetServiceInfo()[sbompb.SBOMCollector_ServiceDesc.ServiceName]
			assert.Equal(t, tt.served, served)
		})
	}
}
