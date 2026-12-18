// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy

// Package sbomcollector implements the remote SBOM collector for
// Workloadmeta.
package sbomcollector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"
	"go.uber.org/fx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/grpclog"
	"google.golang.org/grpc/status"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/internal/remote"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/sbomutil"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup" //nolint:depguard
	sbompb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/sbom"
	sbompkg "github.com/DataDog/datadog-agent/pkg/sbom"
	sbomtelemetry "github.com/DataDog/datadog-agent/pkg/sbom/telemetry"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/security/common"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	grpcutil "github.com/DataDog/datadog-agent/pkg/util/grpc"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/system/socket"
	"google.golang.org/protobuf/proto"
)

const (
	collectorID = "sbom-collector"

	// maxPendingReports bounds the reports waiting for the SBOM of their image.
	maxPendingReports = 256

	// Runtime property names, aliased from pkg/sbom so that the producer of
	// the enriched SBOM and this merger agree on them.
	LastAccessProperty    = sbompkg.LastAccessProperty
	HasSetSuidBitProperty = sbompkg.HasSetSuidBitProperty
	RunningAsRootProperty = sbompkg.RunningAsRootProperty
)

type client struct {
	cl    sbompb.SBOMCollectorClient
	usage *sbompkg.UsageStream
}

func (c *client) StreamEntities(ctx context.Context) (remote.Stream, error) {
	log.Debug("starting a new stream")
	streamcl, err := c.cl.GetSBOMStream(
		ctx,
		&sbompb.SBOMStreamParams{},
	)
	if err != nil {
		c.usage.Lost(time.Now())
		return nil, err
	}
	c.usage.Opened(time.Now())
	return &stream{ctx: ctx, cl: streamcl, usage: c.usage}, nil
}

type stream struct {
	ctx   context.Context // of the stream, which the collector cancels
	cl    sbompb.SBOMCollector_GetSBOMStreamClient
	usage *sbompkg.UsageStream
}

// Recv returns the next report of the stream. A server without the usage
// service ends each stream at once with codes.Unimplemented, which Recv warns
// of once and returns as io.EOF, so that the collector opens the next stream
// quietly, and a report of the files that ran in another version than this
// Agent reads counts the same way, as an answer without usage. A stream that
// system-probe ends, as when it stops or rejects the token of the client, puts
// it out of reach until the next stream opens. A stream that the collector
// cancels itself, as at its receive timeout, tells nothing of system-probe.
func (s *stream) Recv() (interface{}, error) {
	log.Trace("calling stream recv")
	msg, err := s.cl.Recv()
	switch {
	case err == nil:
		if v := msg.GetUsage().GetVersion(); msg.GetUsage() != nil && v != usage.Version {
			if s.usage.Unserved() {
				log.Warnf("system-probe reports runtime usage in version %d, which this Agent reads in version %d, so SBOMs go out without waiting for it", v, usage.Version)
			}
			return msg, nil
		}
		s.usage.Reported()
	case status.Code(err) == codes.Unimplemented:
		if s.usage.Unserved() {
			log.Warnf("system-probe serves no runtime usage of packages, SBOMs go out without waiting for it: %v", err)
		}
		return msg, io.EOF
	case s.ctx.Err() == nil:
		s.usage.Lost(time.Now())
	}
	return msg, err
}

type streamHandler struct {
	agentConfig       model.Reader
	systemProbeConfig model.Reader
	pending           *pendingReports
	usage             *sbompkg.UsageStream
	ipc               ipc.Component
}

// errNotReady marks a report that arrived before its container, its image or
// the SBOM of its image, which the collector keeps to merge later.
var errNotReady = errors.New("not ready")

// pendingReports holds the latest report of each container that arrived before
// the SBOM of its image could take it.
type pendingReports struct {
	mu      sync.Mutex
	reports *simplelru.LRU[string, pendingReport]
	next    uint64            // order of the next report to arrive
	merged  map[string]uint64 // per image, the order below which reports are stale
	changed chan struct{}     // wakes the merges
}

// pendingReport is a report and its order of arrival.
type pendingReport struct {
	msg   *sbompb.SBOMMessage
	order uint64
}

func newPendingReports() *pendingReports {
	reports, _ := simplelru.NewLRU[string, pendingReport](maxPendingReports, nil)
	return &pendingReports{reports: reports, merged: make(map[string]uint64), changed: make(chan struct{}, 1)}
}

// add keeps msg as the latest report of its container, and wakes the merges.
func (p *pendingReports) add(msg *sbompb.SBOMMessage) {
	p.mu.Lock()
	p.reports.Add(msg.ID, pendingReport{msg: msg, order: p.next})
	p.next++
	p.mu.Unlock()
	p.wake()
}

// wake asks the merge goroutine for a pass.
func (p *pendingReports) wake() {
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

// remove drops the report of container id, or only msg when msg is set, and
// reports whether it dropped one.
func (p *pendingReports) remove(id string, msg *sbompb.SBOMMessage) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if kept, ok := p.reports.Peek(id); ok && (msg == nil || kept.msg == msg) {
		return p.reports.Remove(id)
	}
	return false
}

// list returns the pending reports, oldest first.
func (p *pendingReports) list() []pendingReport {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reports.Values()
}

// took notes that image took a report newer than every report below order.
func (p *pendingReports) took(image string, order uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.merged[image] = max(p.merged[image], order)
}

// tookLatest notes that image took a report newer than every pending one.
func (p *pendingReports) tookLatest(image string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.merged[image] = p.next
}

// stale reports whether image took a report newer than the report of order.
func (p *pendingReports) stale(image string, order uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return order < p.merged[image]
}

// forget drops the reports of the containers that events remove, and the order
// of the reports the removed images took.
func (p *pendingReports) forget(events []workloadmeta.Event) {
	for _, ev := range events {
		if ev.Type != workloadmeta.EventTypeUnset {
			continue
		}
		switch id := ev.Entity.GetID(); id.Kind {
		case workloadmeta.KindContainer:
			p.remove(id.ID, nil)
		case workloadmeta.KindContainerImageMetadata:
			p.mu.Lock()
			delete(p.merged, id.ID)
			p.mu.Unlock()
		}
	}
}

// merge returns the events merging the newest report of each ready image, and
// drops the reports older than one the image took. Every store change calls it,
// so it decodes only the reports it merges.
func (p *pendingReports) merge(store workloadmeta.Component) []workloadmeta.CollectorEvent {
	var ready []pendingReport
	newest := make(map[string]int) // index in ready of the report of each image
	for _, r := range p.list() {
		image, _, err := readyImage(store, r.msg.ID)
		if err != nil {
			continue
		}
		if p.stale(image.ID, r.order) {
			p.remove(r.msg.ID, r.msg)
			continue
		}
		if i, ok := newest[image.ID]; ok {
			p.remove(ready[i].msg.ID, ready[i].msg)
			ready[i] = r
			continue
		}
		newest[image.ID] = len(ready)
		ready = append(ready, r)
	}

	var merged []workloadmeta.CollectorEvent
	for _, r := range ready {
		event, err := workloadmetaEventFromSBOMEventSet(store, r.msg)
		if errors.Is(err, errNotReady) || !p.remove(r.msg.ID, r.msg) {
			continue
		}
		if err != nil {
			log.Warnf("error converting a pending SBOM report: %v", err)
			continue
		}
		p.took(event.Entity.GetID().ID, r.order+1)
		merged = append(merged, workloadmeta.CollectorEvent{
			Type:   event.Type,
			Source: workloadmeta.SourceRemoteSBOMCollector,
			Entity: event.Entity,
		})
	}
	return merged
}

// workloadmetaEventFromSBOMEventSet converts the given SBOM message into a workloadmeta event
func workloadmetaEventFromSBOMEventSet(store workloadmeta.Component, event *sbompb.SBOMMessage) (workloadmeta.Event, error) {
	if event == nil {
		return workloadmeta.Event{}, nil
	}

	var newBom cyclonedx_v1_4.Bom
	err := proto.Unmarshal(event.Data, &newBom)
	if err != nil {
		return workloadmeta.Event{}, fmt.Errorf("failed to unmarshal SBOM: %w", err)
	}

	// The host SBOM stays out of workloadmeta, so the sbom check merges the
	// report of the host itself.
	if event.Kind == sbompkg.HostKind {
		log.Debug("Received forwarded SBOM for the host")
		sbompkg.SetHostUsage(&newBom)
		return workloadmeta.Event{}, nil
	}

	if event.Kind != string(workloadmeta.KindContainer) {
		return workloadmeta.Event{}, fmt.Errorf("expected KindContainer, got %s", event.Kind)
	}

	if event.ID == "" {
		return workloadmeta.Event{}, errors.New("expected container ID, got empty")
	}

	log.Debugf("Received forwarded SBOM for container %s", event.ID)

	existingImage, imageID, err := readyImage(store, event.ID)
	if err != nil {
		return workloadmeta.Event{}, err
	}

	log.Debugf("Container %s uses image %s, updating image SBOM", event.ID, imageID)

	// Decompress existing image SBOM to get CycloneDXBOM
	existingSBOM, err := sbomutil.UncompressSBOM(existingImage.SBOM)
	if err != nil || existingSBOM == nil || existingSBOM.CycloneDXBOM == nil {
		return workloadmeta.Event{}, fmt.Errorf("Failed to decompress existing SBOM for image %s: %v, using new SBOM", imageID, err)
	}

	// Merge runtime properties from new BOM into existing image SBOM
	finalBom := sbomutil.MergeRuntimeProperties(existingSBOM.CycloneDXBOM, &newBom)
	log.Debugf("Merged runtime properties for image %s SBOM", imageID)

	// Compress the final merged SBOM, preserving scan metadata from the existing
	// SBOM so Status/GenerationTime/etc. survive the runtime-enrichment update.
	sbomToCompress := &workloadmeta.SBOM{
		CycloneDXBOM:       finalBom,
		Status:             existingImage.SBOM.Status,
		GenerationTime:     existingImage.SBOM.GenerationTime,
		GenerationDuration: existingImage.SBOM.GenerationDuration,
		GenerationMethod:   existingImage.SBOM.GenerationMethod,
		Error:              existingImage.SBOM.Error,
		OSFallback:         existingImage.SBOM.OSFallback,
		// This copy takes precedence in the store, so it keeps the index of
		// the SBOM it copies for the sbom check to stamp it.
		UsageIndex: existingImage.SBOM.UsageIndex,
	}

	finalCompressedSBOM, err := sbomutil.CompressSBOM(sbomToCompress)
	if err != nil {
		return workloadmeta.Event{}, fmt.Errorf("failed to compress SBOM for image %s: %w", imageID, err)
	}

	// Emit the enriched SBOM under the resolved image's own EntityID, so it lands
	// on the same ContainerImageMetadata the runtime collector populates and
	// workloadmeta merges the two sources. existingImage is looked up by
	// container.Image.ID, or by matching RepoDigest when the kubelet reports that
	// ID as a manifest/repo digest, so its ID can differ from imageID.
	return workloadmeta.Event{
		Type: workloadmeta.EventTypeSet,
		Entity: &workloadmeta.ContainerImageMetadata{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindContainerImageMetadata,
				ID:   existingImage.EntityID.ID,
			},
			SBOM: finalCompressedSBOM,
		},
	}, nil
}

// readyImage returns the image of container id and the ID the container gives it,
// once its SBOM can take a report, or else an error wrapping errNotReady.
func readyImage(store workloadmeta.Component, id string) (*workloadmeta.ContainerImageMetadata, string, error) {
	// Get container to find its image
	container, err := store.GetContainer(id)
	if err != nil || container == nil {
		return nil, "", fmt.Errorf("container %s not found in workloadmeta: %w", id, errNotReady)
	}

	// Get the image ID from the container
	imageID := container.Image.ID
	if imageID == "" {
		return nil, "", fmt.Errorf("container %s has no image ID: %w", id, errNotReady)
	}

	// Get existing image to merge SBOM data
	existingImage, err := store.GetImage(imageID)
	if err != nil || existingImage == nil {
		// Kubelet reports Image.ID as the manifest/repo digest (e.g. "docker.io/foo@sha256:9fb3...")
		// but images are stored by config digest. Fall back to a linear search on RepoDigests.
		for _, img := range store.ListImages() {
			for _, digest := range img.RepoDigests {
				if digest == imageID {
					existingImage = img
					break
				}
			}
			if existingImage != nil {
				break
			}
		}
	}
	if existingImage == nil {
		return nil, "", fmt.Errorf("image %s not found in workloadmeta: %w", imageID, errNotReady)
	}

	if existingImage.SBOM == nil {
		return nil, "", fmt.Errorf("existing image %s has no SBOM to merge with: %w", imageID, errNotReady)
	}

	// A failed scan merged here would outlive the retry that replaces it, since
	// this collector's source takes precedence in the store. So would an SBOM
	// of the OS packages alone, left by a scan that failed or ran out of time,
	// which a later scan replaces.
	if existingImage.SBOM.Status != workloadmeta.Success {
		return nil, "", fmt.Errorf("image %s SBOM is in state %q: %w", imageID, existingImage.SBOM.Status, errNotReady)
	}
	if existingImage.SBOM.OSFallback {
		return nil, "", fmt.Errorf("image %s SBOM lists the OS packages alone: %w", imageID, errNotReady)
	}

	return existingImage, imageID, nil
}

// collector merges the reports of system-probe into image SBOMs, and forgets
// them once the runtime removes their image.
type collector struct {
	*remote.GenericCollector
}

// Start starts the stream of reports, the watch of removed images and the merges
// of the pending reports.
func (c *collector) Start(ctx context.Context, store workloadmeta.Component) error {
	if err := c.GenericCollector.Start(ctx, store); err != nil {
		return err
	}
	forgetRemovedImages(ctx, store)
	if handler, ok := c.StreamHandler.(*streamHandler); ok && handler.pending != nil {
		mergePendingReports(ctx, store, handler.pending)
	}
	return nil
}

// mergePendingReports merges the pending reports as the store changes. Merges
// notify the store from a second goroutine, as the subscription gets the events.
func mergePendingReports(ctx context.Context, store workloadmeta.Component, pending *pendingReports) {
	filter := workloadmeta.NewFilterBuilder().
		AddKind(workloadmeta.KindContainer).
		AddKind(workloadmeta.KindContainerImageMetadata).
		Build()
	ch := store.Subscribe(collectorID+"-pending", workloadmeta.NormalPriority, filter)

	go func() {
		defer store.Unsubscribe(ch)
		for {
			select {
			case <-ctx.Done():
				return
			case bundle, ok := <-ch:
				if !ok {
					return
				}
				bundle.Acknowledge()
				pending.forget(bundle.Events)
				pending.wake()
			}
		}
	}()

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-pending.changed:
				if events := pending.merge(store); len(events) > 0 {
					store.Notify(events)
				}
			}
		}
	}()
}

// forgetRemovedImages unsets the image entities of this collector once the
// runtime removes their image.
func forgetRemovedImages(ctx context.Context, store workloadmeta.Component) {
	filter := workloadmeta.NewFilterBuilder().
		AddKind(workloadmeta.KindContainerImageMetadata).
		SetSource(workloadmeta.SourceRuntime).
		SetEventType(workloadmeta.EventTypeUnset).
		Build()
	ch := store.Subscribe(collectorID, workloadmeta.NormalPriority, filter)

	go func() {
		defer store.Unsubscribe(ch)
		for {
			select {
			case <-ctx.Done():
				return
			case bundle, ok := <-ch:
				if !ok {
					return
				}
				bundle.Acknowledge()
				if len(bundle.Events) == 0 {
					continue
				}
				events := make([]workloadmeta.CollectorEvent, 0, len(bundle.Events))
				for _, ev := range bundle.Events {
					events = append(events, workloadmeta.CollectorEvent{
						Type:   workloadmeta.EventTypeUnset,
						Source: workloadmeta.SourceRemoteSBOMCollector,
						Entity: &workloadmeta.ContainerImageMetadata{EntityID: ev.Entity.GetID()},
					})
				}
				store.Notify(events)
			}
		}
	}()
}

// NewCollector returns a remote process collector for workloadmeta if any
func NewCollector(ipc ipc.Component) (workloadmeta.CollectorProvider, error) {
	cfg := pkgconfigsetup.Datadog() //nolint:depguard
	// TODO(components): make sure StreamHandler uses the config component not pkg/config
	handler := &streamHandler{agentConfig: cfg, systemProbeConfig: pkgconfigsetup.SystemProbe(), usage: sbompkg.Usage(), ipc: ipc}
	// A report waits only for an image SBOM that the runtime collectors scan.
	if cfg.GetBool("container_image.enabled") && cfg.GetBool("sbom.container_image.enabled") {
		handler.pending = newPendingReports()
	}
	return workloadmeta.CollectorProvider{
		Collector: &collector{
			GenericCollector: &remote.GenericCollector{
				CollectorID:   collectorID,
				StreamHandler: handler,
				Config:        cfg,
				Catalog:       workloadmeta.NodeAgent,
				IPC:           ipc,
			},
		},
	}, nil
}

// GetFxOptions returns the FX framework options for the collector
func GetFxOptions() fx.Option {
	return fx.Provide(NewCollector)
}

func init() {
	// TODO(components): verify the grpclogin is initialized elsewhere and clean up
	grpclog.SetLoggerV2(grpcutil.NewLogger())
}

func (s *streamHandler) Port() int {
	return 0
}

func (s *streamHandler) Address() string {
	// SBOM collector service is on the command socket, not the main runtime security socket
	cmdSocket, err := common.GetCmdSocketPath(
		s.systemProbeConfig.GetString("runtime_security_config.socket"),
		s.systemProbeConfig.GetString("runtime_security_config.cmd_socket"),
	)
	if err != nil {
		log.Debugf("unable to get the runtime security cmd socket: %v", err)
		return ""
	}
	return cmdSocket
}

func (s *streamHandler) Credentials() credentials.TransportCredentials {
	// system-probe requires TLS on a TCP command socket, a unix socket is protected by its permissions
	if address := s.Address(); address != "" && s.ipc != nil {
		if family, _ := socket.GetSocketAddress(address); family == "tcp" {
			return credentials.NewTLS(s.ipc.GetTLSClientConfig())
		}
	}
	return insecure.NewCredentials()
}

func (s *streamHandler) IsEnabled() bool {
	if flavor.GetFlavor() != flavor.DefaultAgent {
		return false
	}

	// system-probe serves runtime usage on this setting alone
	return sbompkg.UsageEnrichmentEnabled(s.agentConfig)
}

func (s *streamHandler) NewClient(cc grpc.ClientConnInterface) remote.GrpcClient {
	log.Debug("creating grpc client")

	return &client{cl: sbompb.NewSBOMCollectorClient(cc), usage: s.usage}
}

func (s *streamHandler) HandleResponse(store workloadmeta.Component, resp interface{}) ([]workloadmeta.CollectorEvent, error) {
	log.Trace("handling response")
	response, ok := resp.(*sbompb.SBOMMessage)
	if !ok {
		return nil, errors.New("incorrect response type")
	}

	var collectorEvents []workloadmeta.CollectorEvent
	collectorEvents = s.handleEvents(store, collectorEvents, []*sbompb.SBOMMessage{response}, workloadmetaEventFromSBOMEventSet)
	log.Tracef("collected [%d] events", len(collectorEvents))
	return collectorEvents, nil
}

func (s *streamHandler) handleEvents(store workloadmeta.Component, collectorEvents []workloadmeta.CollectorEvent, sbomEvents []*sbompb.SBOMMessage, convertFunc func(workloadmeta.Component, *sbompb.SBOMMessage) (workloadmeta.Event, error)) []workloadmeta.CollectorEvent {
	for _, protoEvent := range sbomEvents {
		// A report of the files that ran leaves a report of packages of the
		// same container waiting for its image.
		if protoEvent != nil && protoEvent.Usage != nil {
			if err := s.setUsage(protoEvent); err != nil {
				log.Warnf("%v", err)
			}
			continue
		}
		workloadmetaEvent, err := convertFunc(store, protoEvent)
		if errors.Is(err, errNotReady) {
			if s.pending == nil {
				log.Debugf("dropping an SBOM report: %v", err)
				continue
			}
			log.Debugf("keeping an SBOM report for later: %v", err)
			s.pending.add(protoEvent)
			continue
		}
		if err != nil {
			log.Warnf("error converting workloadmeta event: %v", err)
			continue
		}
		if s.pending != nil && protoEvent != nil {
			s.pending.remove(protoEvent.ID, nil)
		}
		if workloadmetaEvent.Entity == nil {
			continue
		}
		if s.pending != nil {
			s.pending.tookLatest(workloadmetaEvent.Entity.GetID().ID)
		}

		collectorEvent := workloadmeta.CollectorEvent{
			Type:   workloadmetaEvent.Type,
			Source: workloadmeta.SourceRemoteSBOMCollector,
			Entity: workloadmetaEvent.Entity,
		}

		collectorEvents = append(collectorEvents, collectorEvent)
	}
	return collectorEvents
}

// IsResyncComplete always returns true because the SBOM collector does not
// use chunked snapshots.
func (s *streamHandler) IsResyncComplete(_ interface{}) bool {
	return true
}

// setUsage hands msg, a report of the files that ran, to the usage stream of
// s, for the sbom check, which stamps the SBOMs it sends from the usage index
// of each.
func (s *streamHandler) setUsage(msg *sbompb.SBOMMessage) error {
	if msg.Usage.GetVersion() != usage.Version {
		// Recv logged the version, and usage reads as unserved.
		sbomtelemetry.SBOMUsageReports.Inc(msg.Kind, "unknown_version")
		return nil
	}
	report, err := sbompkg.UsageFromProto(msg.Usage)
	if err != nil {
		sbomtelemetry.SBOMUsageReports.Inc(msg.Kind, "rejected")
		return fmt.Errorf("invalid usage report of %s %q: %w", msg.Kind, msg.ID, err)
	}
	sbomtelemetry.SBOMUsageReports.Inc(msg.Kind, "accepted")
	stream := s.usage
	if stream == nil {
		stream = sbompkg.Usage()
	}
	stream.Set(report)
	return nil
}

// HandleResync notifies the events of the first response after a reconnect, as
// Run does for any other response. The SBOM stream sends each report as it
// comes, so the first one after a reconnect is one update among the others.
func (s *streamHandler) HandleResync(store workloadmeta.Component, events []workloadmeta.CollectorEvent) {
	store.Notify(events)
}
