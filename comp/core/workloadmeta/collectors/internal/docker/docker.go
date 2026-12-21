// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker

// Package docker implements the Docker Workloadmeta collector.
package docker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"
	dockerclient "github.com/moby/moby/client"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"go.uber.org/fx"

	config "github.com/DataDog/datadog-agent/comp/core/config"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/sbomutil"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	errorspkg "github.com/DataDog/datadog-agent/pkg/errors"
	sbompkg "github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/scanner"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	"github.com/DataDog/datadog-agent/pkg/util/containers"
	pkgcontainersimage "github.com/DataDog/datadog-agent/pkg/util/containers/image"
	"github.com/DataDog/datadog-agent/pkg/util/docker"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

const (
	collectorID   = "docker"
	componentName = "workloadmeta-docker"

	// nvidiaVisibleDevicesEnvVar is the environment variable set by NVIDIA container runtime
	// to specify which GPUs are visible to the container. Values can be:
	// - GPU UUIDs: "GPU-uuid" or "GPU-uuid1,GPU-uuid2" (ECS, some K8s setups)
	// - Device indices: "0", "1", "0,1" (local Docker)
	// - Special values: "all", "none", "void"
	nvidiaVisibleDevicesEnvVar = "NVIDIA_VISIBLE_DEVICES"
)

// imageEventActionSbom is an event that we set to create a fake docker event.
const imageEventActionSbom = events.Action("sbom")

// imageEventActionRefresh is an event on which the collector reads an image
// again.
const imageEventActionRefresh = events.Action("refresh")

// imageRefreshDelays are the waits before the collector reads again an image
// that lost a tag, when Docker fails to inspect it or its tag moved after its
// read. A pull on the containerd image store logs its event before it keeps
// the image that held the tag as a dangling image
// (moby daemon/containerd/image_pull.go), and the later waits give a busy
// daemon time before the collector treats the image as gone.
var imageRefreshDelays = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute}

type resolveHook func(ctx context.Context, co container.InspectResponse) (string, error)

// imageClient is the part of DockerUtil the collector reads and names images
// through.
type imageClient interface {
	Images(ctx context.Context, includeIntermediate bool) ([]image.Summary, error)
	ImageInspect(ctx context.Context, imageID string) (image.InspectResponse, error)
	ImageHistory(ctx context.Context, imageID string) ([]image.HistoryResponseItem, error)
	UpdateImageName(imageID string, repoTags []string, repoDigests []string) string
	ForgetImageName(imageID string)
	ForgetMissingImageNames()
}

type dependencies struct {
	fx.In

	Config      config.Component
	FilterStore workloadfilter.Component
}

type collector struct {
	id      string
	cfg     config.Component
	store   workloadmeta.Component
	catalog workloadmeta.AgentType

	dockerUtil        *docker.DockerUtil
	images            imageClient // dockerUtil, or a fake in tests
	containerEventsCh <-chan *docker.ContainerEvent
	imageEventsCh     <-chan *docker.ImageEvent

	// Images are updated from several goroutines: the one that lists them at
	// start, the one that handles docker events, the one that extracts SBOMS,
	// and the timers that read images again.
	// This mutex is used to handle images one at a time to avoid
	// inconsistencies like trying to set an SBOM for an image that is being
	// deleted.
	handleImagesMut sync.Mutex
	// imagesByTag maps each repo tag to the image that took it last, and
	// tagsByImage each image to the tags it took. Docker logs an event only
	// for the image that takes a tag, so the image that held it is read again
	// from here. handleImagesMut guards both.
	imagesByTag map[string]string
	tagsByImage map[string][]string

	// SBOM Scanning
	sbomScanner *scanner.Scanner //nolint: unused

	filterPausedContainers workloadfilter.FilterBundle
	filterSBOMContainers   workloadfilter.FilterBundle
}

// NewCollector returns a new docker collector provider and an error
func NewCollector(deps dependencies) (workloadmeta.CollectorProvider, error) {
	return workloadmeta.CollectorProvider{
		Collector: &collector{
			id:                     collectorID,
			cfg:                    deps.Config,
			catalog:                workloadmeta.NodeAgent,
			filterPausedContainers: deps.FilterStore.GetContainerPausedFilters(),
			filterSBOMContainers:   deps.FilterStore.GetContainerSBOMFilters(),
		},
	}, nil
}

// GetFxOptions returns the FX framework options for the collector
func GetFxOptions() fx.Option {
	return fx.Provide(NewCollector)
}

func (c *collector) Start(ctx context.Context, store workloadmeta.Component) error {
	if !env.IsFeaturePresent(env.Docker) {
		return errorspkg.NewDisabled(componentName, "Agent is not running on Docker")
	}

	c.store = store

	var err error
	c.dockerUtil, err = docker.GetDockerUtil()
	if err != nil {
		return err
	}
	c.images = c.dockerUtil

	if err = c.startSBOMCollection(ctx); err != nil {
		return err
	}

	c.containerEventsCh, c.imageEventsCh, err = c.dockerUtil.SubscribeToEvents(componentName, c.filterPausedContainers)
	if err != nil {
		return err
	}

	err = c.generateEventsFromImageList(ctx)
	if err != nil {
		return err
	}

	err = c.generateEventsFromContainerList(ctx, c.filterPausedContainers)
	if err != nil {
		return err
	}

	go c.stream(ctx)

	return nil
}

func (c *collector) Pull(_ context.Context) error {
	return nil
}

func (c *collector) GetID() string {
	return c.id
}

func (c *collector) GetTargetCatalog() workloadmeta.AgentType {
	return c.catalog
}

func (c *collector) stream(ctx context.Context) {
	health := health.RegisterLiveness(componentName)
	ctx, cancel := context.WithCancel(ctx)

	for {
		select {
		case <-health.C:

		case ev := <-c.containerEventsCh:
			err := c.handleContainerEvent(ctx, ev)
			if err != nil {
				log.Warnf("%s", err.Error())
			}

		case ev := <-c.imageEventsCh:
			err := c.handleImageEvent(ctx, ev, nil)
			if err != nil {
				log.Warnf("%s", err.Error())
			}

		case <-ctx.Done():
			var err error

			err = c.dockerUtil.UnsubscribeFromContainerEvents("DockerCollector")
			if err != nil {
				log.Warnf("error unsubscribing from container events: %s", err)
			}

			err = health.Deregister()
			if err != nil {
				log.Warnf("error de-registering health check: %s", err)
			}

			cancel()

			return
		}
	}
}

func (c *collector) generateEventsFromContainerList(ctx context.Context, filter workloadfilter.FilterBundle) error {
	if c.store == nil {
		return errors.New("Start was not called")
	}

	containers, err := c.dockerUtil.RawContainerListWithFilter(ctx, dockerclient.ContainerListOptions{}, filter, c.store)
	if err != nil {
		return err
	}

	evs := make([]workloadmeta.CollectorEvent, 0, len(containers))
	for _, container := range containers {
		ev, err := c.buildCollectorEvent(ctx, &docker.ContainerEvent{
			ContainerID: container.ID,
			Action:      events.ActionStart,
		})
		if err != nil {
			log.Warnf("%s", err.Error())
			continue
		}

		evs = append(evs, ev)
	}

	if len(evs) > 0 {
		c.store.Notify(evs)
	}

	return nil
}

func (c *collector) generateEventsFromImageList(ctx context.Context) error {
	images, err := c.images.Images(ctx, true)
	if err != nil {
		return err
	}

	events, err := collectInitialImageEvents(ctx, images, func(ctx context.Context, imageID string) (*workloadmeta.ContainerImageMetadata, error) {
		return c.getImageMetadata(ctx, imageID, nil)
	})
	if err != nil {
		return err
	}

	c.handleImagesMut.Lock()
	var holders []string
	for _, event := range events {
		img := event.Entity.(*workloadmeta.ContainerImageMetadata)
		holders = append(holders, c.takeTags(img.ID, img.RepoTags)...)
	}
	// The images are read at different times, so a tag that moved meanwhile
	// shows on two of them.
	events = append(events, c.readTagHolders(ctx, holders, false)...)
	c.handleImagesMut.Unlock()

	if len(events) > 0 {
		c.store.Notify(events)
	}

	return nil
}

func (c *collector) handleContainerEvent(ctx context.Context, ev *docker.ContainerEvent) error {
	event, err := c.buildCollectorEvent(ctx, ev)
	if err != nil {
		return err
	}

	c.store.Notify([]workloadmeta.CollectorEvent{event})

	return nil
}

func (c *collector) buildCollectorEvent(ctx context.Context, ev *docker.ContainerEvent) (workloadmeta.CollectorEvent, error) {
	event := workloadmeta.CollectorEvent{
		Source: workloadmeta.SourceRuntime,
	}

	entityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindContainer,
		ID:   ev.ContainerID,
	}

	switch ev.Action {
	case events.ActionStart, events.ActionRename, events.ActionHealthStatusRunning, events.ActionHealthStatusHealthy, events.ActionHealthStatusUnhealthy, events.ActionHealthStatus:
		container, err := c.dockerUtil.InspectNoCache(ctx, ev.ContainerID, false)
		if err != nil {
			return event, fmt.Errorf("could not inspect container %q: %s", ev.ContainerID, err)
		}

		if ev.Action != events.ActionStart && !container.State.Running {
			return event, fmt.Errorf("received event: %s on dead container: %q, discarding", ev.Action, ev.ContainerID)
		}

		var createdAt time.Time
		if container.Created != "" {
			createdAt, err = time.Parse(time.RFC3339, container.Created)
			if err != nil {
				log.Debugf("Could not parse creation time '%q' for container %q: %s", container.Created, container.ID, err)
			}
		}

		var startedAt time.Time
		if container.State.StartedAt != "" {
			startedAt, err = time.Parse(time.RFC3339, container.State.StartedAt)
			if err != nil {
				log.Debugf("Cannot parse StartedAt %q for container %q: %s", container.State.StartedAt, container.ID, err)
			}
		}

		var finishedAt time.Time
		if container.State.FinishedAt != "" {
			finishedAt, err = time.Parse(time.RFC3339, container.State.FinishedAt)
			if err != nil {
				log.Debugf("Cannot parse FinishedAt %q for container %q: %s", container.State.FinishedAt, container.ID, err)
			}
		}

		event.Type = workloadmeta.EventTypeSet
		event.Entity = &workloadmeta.Container{
			EntityID: entityID,
			EntityMeta: workloadmeta.EntityMeta{
				Name:   strings.TrimPrefix(container.Name, "/"),
				Labels: container.Config.Labels,
			},
			Image:   extractImage(ctx, container, c.dockerUtil.ResolveImageNameFromContainer, c.store),
			EnvVars: extractEnvVars(container.Config.Env),
			Ports:   extractPorts(container),
			Runtime: workloadmeta.ContainerRuntimeDocker,
			State: workloadmeta.ContainerState{
				Running:    container.State.Running,
				Status:     extractStatus(container.State),
				Health:     extractHealth(container.Config.Labels, container.State.Health),
				StartedAt:  startedAt,
				FinishedAt: finishedAt,
				CreatedAt:  createdAt,
			},
			NetworkIPs:   extractNetworkIPs(container.NetworkSettings.Networks),
			Hostname:     container.Config.Hostname,
			PID:          container.State.Pid,
			RestartCount: container.RestartCount,
			Resources:    extractResources(container),
			GPUDeviceIDs: extractGPUDeviceIDsForECS(container.Config.Env),
		}

	case events.ActionDie, docker.ActionDied:
		var exitCode *int64
		if exitCodeString, found := ev.Attributes["exitCode"]; found {
			exitCodeInt, err := strconv.ParseInt(exitCodeString, 10, 64)
			if err != nil {
				log.Debugf("Cannot convert exit code %q: %v", exitCodeString, err)
			} else {
				exitCode = pointer.Ptr(exitCodeInt)
			}
		}

		event.Type = workloadmeta.EventTypeUnset
		event.Entity = &workloadmeta.Container{
			EntityID: entityID,
			State: workloadmeta.ContainerState{
				Running:    false,
				FinishedAt: ev.Timestamp,
				ExitCode:   exitCode,
			},
		}

	default:
		return event, fmt.Errorf("unknown action type %q, ignoring", ev.Action)
	}

	return event, nil
}

func extractImage(ctx context.Context, container container.InspectResponse, resolve resolveHook, store workloadmeta.Component) workloadmeta.ContainerImage {
	imageSpec := container.Config.Image
	image := workloadmeta.ContainerImage{
		RawName: imageSpec,
		Name:    imageSpec,
	}

	var (
		name      string
		registry  string
		shortName string
		tag       string
		err       error
	)

	if strings.Contains(imageSpec, "@sha256") {
		name, registry, shortName, tag, err = pkgcontainersimage.SplitImageName(imageSpec)
		if err != nil {
			log.Debugf("cannot split image name %q for container %q: %s", imageSpec, container.ID, err)
		}
	}

	if name == "" && tag == "" {
		resolvedImageSpec, err := resolve(ctx, container)
		if err != nil {
			log.Debugf("cannot resolve image name %q for container %q: %s", imageSpec, container.ID, err)
			return image
		}

		name, registry, shortName, tag, err = pkgcontainersimage.SplitImageName(resolvedImageSpec)
		if err != nil {
			log.Debugf("cannot split image name %q for container %q: %s", resolvedImageSpec, container.ID, err)

			// fallback and try to parse the original imageSpec anyway
			if errors.Is(err, pkgcontainersimage.ErrImageIsSha256) {
				name, registry, shortName, tag, err = pkgcontainersimage.SplitImageName(imageSpec)
				if err != nil {
					log.Debugf("cannot split image name %q for container %q: %s", imageSpec, container.ID, err)
					return image
				}
			} else {
				return image
			}
		}
	}

	image.Name = name
	image.Registry = registry
	image.ShortName = shortName
	image.Tag = tag
	image.ID = container.Image
	image.RepoDigest = util.ExtractRepoDigestFromImage(image.ID, image.Registry, store) // "sha256:digest"
	return image
}

func extractEnvVars(env []string) map[string]string {
	envMap := make(map[string]string)

	for _, e := range env {
		envSplit := strings.SplitN(e, "=", 2)
		if len(envSplit) != 2 {
			log.Debugf("cannot parse env var from string: %q", e)
			continue
		}

		if containers.EnvVarFilterFromConfig().IsIncluded(envSplit[0]) {
			envMap[envSplit[0]] = envSplit[1]
		}
	}

	return envMap
}

func extractPorts(container container.InspectResponse) []workloadmeta.ContainerPort {
	var ports []workloadmeta.ContainerPort

	// yes, the code in both branches is exactly the same. unfortunately.
	// Ports and ExposedPorts are different types.
	switch {
	case len(container.NetworkSettings.Ports) > 0:
		for p := range container.NetworkSettings.Ports {
			ports = append(ports, extractPort(p)...)
		}
	case len(container.Config.ExposedPorts) > 0:
		for p := range container.Config.ExposedPorts {
			ports = append(ports, extractPort(p)...)
		}
	}

	return ports
}

func extractPort(port network.Port) []workloadmeta.ContainerPort {
	var output []workloadmeta.ContainerPort

	pr := port.Range()
	first := int(pr.Start())
	last := int(pr.End())

	if last > first {
		output = make([]workloadmeta.ContainerPort, 0, last-first+1)
		for p := first; p <= last; p++ {
			output = append(output, workloadmeta.ContainerPort{
				Port:     p,
				Protocol: string(port.Proto()),
			})
		}

		return output
	}

	// Single port (most common case)
	p := int(port.Num())
	if p > 0 {
		output = []workloadmeta.ContainerPort{
			{
				Port:     p,
				Protocol: string(port.Proto()),
			},
		}
	}

	return output
}

func extractNetworkIPs(networks map[string]*network.EndpointSettings) map[string]string {
	networkIPs := make(map[string]string)

	for net, settings := range networks {
		if settings.IPAddress.IsValid() {
			networkIPs[net] = settings.IPAddress.String()
		}
	}

	return networkIPs
}

func extractStatus(containerState *container.State) workloadmeta.ContainerStatus {
	if containerState == nil {
		return workloadmeta.ContainerStatusUnknown
	}

	switch containerState.Status {
	case "created":
		return workloadmeta.ContainerStatusCreated
	case "running":
		return workloadmeta.ContainerStatusRunning
	case "paused":
		return workloadmeta.ContainerStatusPaused
	case "restarting":
		return workloadmeta.ContainerStatusRestarting
	case "removing", "exited", "dead":
		return workloadmeta.ContainerStatusStopped
	}

	return workloadmeta.ContainerStatusUnknown
}

func extractHealth(containerLabels map[string]string, containerHealth *container.Health) workloadmeta.ContainerHealth {
	// When we're running in Kubernetes, do not report health from Docker but from Kubelet readiness
	if _, ok := containerLabels[kubernetes.CriContainerNamespaceLabel]; ok {
		return ""
	}

	if containerHealth == nil {
		return workloadmeta.ContainerHealthUnknown
	}

	switch containerHealth.Status {
	case container.NoHealthcheck, container.Starting:
		return workloadmeta.ContainerHealthUnknown
	case container.Healthy:
		return workloadmeta.ContainerHealthHealthy
	case container.Unhealthy:
		return workloadmeta.ContainerHealthUnhealthy
	}

	return workloadmeta.ContainerHealthUnknown
}

// imageScan is the SBOM a scan made of an image, with the metadata workloadmeta
// held for the image when the scan began.
type imageScan struct {
	sbom  *workloadmeta.SBOM
	image *workloadmeta.ContainerImageMetadata
}

// handleScanResult stores the SBOM of result, a scan of the image in its
// ImgMeta.
func (c *collector) handleScanResult(ctx context.Context, result *sbompkg.ScanResult) {
	if result.ImgMeta == nil {
		log.Errorf("Scan result does not hold the image identifier. Error: %s", result.Error)
		return
	}

	// Updating workloadmeta entities directly is not thread-safe, that's why we
	// generate an update event here instead.
	event := &docker.ImageEvent{
		ImageID:   result.ImgMeta.ID,
		Action:    imageEventActionSbom,
		Timestamp: time.Now(),
	}
	scan := &imageScan{sbom: result.ConvertScanResultToSBOM(), image: result.ImgMeta}
	if err := c.handleImageEvent(ctx, event, scan); err != nil {
		log.Warnf("Error extracting SBOM for image: namespace=%s name=%s, err: %s", result.ImgMeta.Namespace, result.ImgMeta.Name, err)
	}
}

func (c *collector) handleImageEvent(ctx context.Context, event *docker.ImageEvent, scan *imageScan) error {
	c.handleImagesMut.Lock()
	defer c.handleImagesMut.Unlock()
	return c.handleImageEventLocked(ctx, event, scan)
}

// handleImageEventLocked is handleImageEvent for a caller that holds
// handleImagesMut.
func (c *collector) handleImageEventLocked(ctx context.Context, event *docker.ImageEvent, scan *imageScan) error {
	if event.Action == events.ActionPull || event.Action == events.ActionLoad {
		// A pull or a load can bring back an image that was missing.
		c.images.ForgetMissingImageNames()
	}

	switch event.Action {
	case events.ActionPull, events.ActionTag, events.ActionUnTag, events.ActionLoad, imageEventActionSbom, imageEventActionRefresh:
		imgMetadata, err := c.getImageMetadata(ctx, event.ImageID, scan)
		if err != nil {
			return fmt.Errorf("could not get image metadata for image %q: %w", event.ImageID, err)
		}

		collectorEvents := []workloadmeta.CollectorEvent{{
			Source: workloadmeta.SourceRuntime,
			Type:   workloadmeta.EventTypeSet,
			Entity: imgMetadata,
		}}
		collectorEvents = append(collectorEvents, c.readTagHolders(ctx, c.takeTags(imgMetadata.ID, imgMetadata.RepoTags), event.Action == imageEventActionRefresh)...)
		c.store.Notify(collectorEvents)
	case events.ActionDelete:
		c.dropImage(event.ImageID)
	}

	return nil
}

// dropImage removes the image of id from the store, with its tag records and
// its cached name. getImageMetadata caches the names of images, so the name goes
// here, after its last write.
func (c *collector) dropImage(id string) {
	c.images.ForgetImageName(id)
	c.takeTags(id, nil)
	c.store.Notify([]workloadmeta.CollectorEvent{{
		Source: workloadmeta.SourceRuntime,
		Type:   workloadmeta.EventTypeUnset,
		Entity: &workloadmeta.ContainerImageMetadata{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindContainerImageMetadata,
				ID:   id,
			},
		},
	}})
}

// takeTags records tags as the repo tags of the image of id, and returns the
// other images that took one of them before.
func (c *collector) takeTags(id string, tags []string) []string {
	if c.imagesByTag == nil {
		c.imagesByTag = make(map[string]string)
		c.tagsByImage = make(map[string][]string)
	}
	for _, tag := range c.tagsByImage[id] {
		if c.imagesByTag[tag] == id && !slices.Contains(tags, tag) {
			delete(c.imagesByTag, tag)
		}
	}
	var previous []string
	for _, tag := range tags {
		if old, ok := c.imagesByTag[tag]; ok && old != id && !slices.Contains(previous, old) {
			previous = append(previous, old)
		}
		c.imagesByTag[tag] = id
	}
	if len(tags) == 0 {
		delete(c.tagsByImage, id)
	} else {
		c.tagsByImage[id] = slices.Clone(tags)
	}
	return previous
}

// readTagHolders reads again the images of ids, which held a tag another
// image took, and in turn the images that held one of theirs. It returns
// their events, and reads again later an image Docker fails to inspect. Unless
// refreshing, it also reads again later an image whose tag moved after its
// read. A refresh stops there, so a tag Docker reports on two images stays on
// both.
func (c *collector) readTagHolders(ctx context.Context, ids []string, refreshing bool) []workloadmeta.CollectorEvent {
	var events []workloadmeta.CollectorEvent
	read := make(map[string]bool)
	for len(ids) > 0 {
		id := ids[0]
		ids = ids[1:]
		if read[id] {
			continue
		}
		read[id] = true
		img, err := c.getImageMetadata(ctx, id, nil)
		if err != nil {
			log.Debugf("could not get image metadata for image %q, reading it again in %s: %v", id, imageRefreshDelays[0], err)
			c.refreshImageLater(ctx, id, 0)
			continue
		}
		for _, holder := range c.takeTags(img.ID, img.RepoTags) {
			if !read[holder] {
				ids = append(ids, holder)
			} else if !refreshing {
				c.refreshImageLater(ctx, holder, 0)
			}
		}
		events = append(events, workloadmeta.CollectorEvent{
			Source: workloadmeta.SourceRuntime,
			Type:   workloadmeta.EventTypeSet,
			Entity: img,
		})
	}
	return events
}

// refreshImageLater reads the image of id again after the delay of attempt in
// imageRefreshDelays, and tries the next delay when Docker fails to inspect
// it. An image Docker still reports missing after the last delay leaves the
// store, as on a delete event: a BuildKit build on the containerd image store
// repoints the record of the tag, and an image that held only that tag is
// gone. The last read and the drop take handleImagesMut together, so an event
// that brings the image back comes before or after both.
func (c *collector) refreshImageLater(ctx context.Context, id string, attempt int) {
	time.AfterFunc(imageRefreshDelays[attempt], func() {
		c.handleImagesMut.Lock()
		defer c.handleImagesMut.Unlock()
		if ctx.Err() != nil {
			return
		}
		err := c.handleImageEventLocked(ctx, &docker.ImageEvent{ImageID: id, Action: imageEventActionRefresh}, nil)
		if err == nil {
			return
		}
		switch {
		case attempt+1 < len(imageRefreshDelays):
			c.refreshImageLater(ctx, id, attempt+1)
		case cerrdefs.IsNotFound(err):
			log.Infof("image %q, which lost a tag, is gone: %v", id, err)
			c.dropImage(id)
		default:
			log.Warnf("could not read again image %q, which lost a tag: %v", id, err)
		}
	})
}

func (c *collector) getImageMetadata(ctx context.Context, imageID string, scan *imageScan) (*workloadmeta.ContainerImageMetadata, error) {
	imgInspect, err := c.images.ImageInspect(ctx, imageID)
	if err != nil {
		return nil, err
	}

	imageHistory, err := c.images.ImageHistory(ctx, imgInspect.ID)
	if err != nil {
		// Not sure if it's possible to get the image history in all the
		// environments. If it's not, return the rest of metadata instead of an
		// error.
		log.Warnf("error getting image history: %s", err)
	}

	labels := make(map[string]string)
	if imgInspect.Config != nil {
		labels = imgInspect.Config.Labels
	}

	imageName := c.images.UpdateImageName(imgInspect.ID, imgInspect.RepoTags, imgInspect.RepoDigests)

	var sbom *workloadmeta.SBOM
	if scan != nil {
		if samePlatform(scan.image, imgInspect) {
			sbom = scan.sbom
		} else {
			log.Debugf("Dropping the SBOM of image %s, whose platform changed since its scan began", imgInspect.ID)
		}
	}
	existingImg, err := c.store.GetImage(imgInspect.ID)
	if err == nil {
		if sbom == nil && existingImg.SBOM.Status != workloadmeta.Pending && samePlatform(existingImg, imgInspect) {
			oldSBOM, err := sbomutil.UncompressSBOM(existingImg.SBOM)
			if err != nil {
				log.Errorf("Failed to uncompress SBOM for image %s: %v", existingImg.ID, err)
			} else {
				sbom = oldSBOM
			}
		}
	}

	if sbom == nil {
		sbom = &workloadmeta.SBOM{
			Status: workloadmeta.Pending,
		}
	}

	// The CycloneDX should contain the RepoTags and RepoDigests but the scanner might
	// not be able to inject them. For example, if we use the scanner from filesystem or
	// if the `imgMeta` object does not contain all the metadata when it is sent.
	// We add them here to make sure they are present.
	sbom = sbomutil.UpdateSBOMRepoMetadata(sbom, imgInspect.RepoTags, imgInspect.RepoDigests)
	csbom, err := sbomutil.CompressSBOM(sbom)
	if err != nil {
		log.Errorf("Failed to compress SBOM for image %s: %v", imgInspect.ID, err)
		return nil, err
	}

	var created time.Time
	if imgInspect.Created != "" {
		created, err = time.Parse(time.RFC3339Nano, imgInspect.Created)
		if err != nil {
			log.Debugf("Cannot parse creation time %q for image %q: %s", imgInspect.Created, imgInspect.ID, err)
		}
	}

	return &workloadmeta.ContainerImageMetadata{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainerImageMetadata,
			ID:   imgInspect.ID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:   imageName,
			Labels: labels,
		},
		RepoTags:     imgInspect.RepoTags,
		RepoDigests:  imgInspect.RepoDigests,
		SizeBytes:    imgInspect.Size,
		OS:           imgInspect.Os,
		OSVersion:    imgInspect.OsVersion,
		Architecture: imgInspect.Architecture,
		Variant:      imgInspect.Variant,
		Created:      created,
		Layers:       layersFromDockerHistoryAndInspect(imageHistory, imgInspect),
		SBOM:         csbom,
	}, nil
}

// samePlatform reports whether img has the platform of inspect. On the
// containerd image store, ImageInspect reports another platform for the same ID
// once a pull adds the host platform.
func samePlatform(img *workloadmeta.ContainerImageMetadata, inspect image.InspectResponse) bool {
	return img.OS == inspect.Os && img.Architecture == inspect.Architecture && img.Variant == inspect.Variant
}

// it has been observed that docker can return layers that are missing all metadata when inherited from a base container
func isInheritedLayer(layer image.HistoryResponseItem) bool {
	return layer.CreatedBy == "" && layer.Size == 0
}

func layersFromDockerHistoryAndInspect(history []image.HistoryResponseItem, inspect image.InspectResponse) []workloadmeta.ContainerImageLayer {
	var layers []workloadmeta.ContainerImageLayer

	// Loop through history and check how many layers should be assigned a corresponding docker inspect digest
	layersWithDigests := 0
	for _, layer := range history {
		if isInheritedLayer(layer) || layer.Size > 0 {
			layersWithDigests++
		}
	}

	// Layers that should be assigned a digest are determined by either of the following criteria:

	// A. The layer size > 0
	// B. The layer's size == 0 AND its CreatedBy field is empty, which means it's an inherited layer

	// This checks if the number of layers that should be assigned a digest exceeds the number of RootFS digests,
	// and prevents the agent from panicking from an index out of range error.

	shouldAssignDigests := true
	if layersWithDigests > len(inspect.RootFS.Layers) {
		log.Warn("Detected more history layers with possible digests than inspect layers, will not attempt to assign digests")
		shouldAssignDigests = false
	}

	// inspectIdx tracks the current RootFS layer index (in Docker, RootFS.Layers
	// holds diff_ids in chronological order).
	inspectIdx := 0

	// Docker returns the history layers in reverse-chronological order
	for _, h := range slices.Backward(history) {
		created := time.Unix(h.Created, 0)
		isEmptyLayer := h.Size == 0
		isInheritedLayer := isInheritedLayer(h)

		diffID := ""
		if shouldAssignDigests && (isInheritedLayer || !isEmptyLayer) {
			if isInheritedLayer {
				log.Debugf("detected an inherited layer for image ID: \"%s\", assigning it diff_id: \"%s\"", inspect.ID, inspect.RootFS.Layers[inspectIdx])
			}
			diffID = inspect.RootFS.Layers[inspectIdx]
			inspectIdx++
		} else {
			// Fallback to previous behavior
			diffID = h.ID
		}

		layer := workloadmeta.ContainerImageLayer{
			DiffID:    diffID,
			SizeBytes: h.Size,
			History: &v1.History{
				Created:    &created,
				CreatedBy:  h.CreatedBy,
				Comment:    h.Comment,
				EmptyLayer: isEmptyLayer,
			},
		}

		layers = append(layers, layer)
	}

	return layers
}

// extractGPUDeviceIDsForECS extracts GPU device identifiers from NVIDIA_VISIBLE_DEVICES environment variable,
// but ONLY when running in ECS. For regular Docker containers, the NVIDIA container toolkit adds
// NVIDIA_VISIBLE_DEVICES in a way that's not visible in container.Config.Env (it's added by the
// runtime, not the container config), so we must rely on reading from procfs at metric collection time.
// In ECS, the env var IS visible in container.Config.Env because ECS sets it directly.
// ECS typically sets GPU UUIDs (e.g., "GPU-uuid1,GPU-uuid2"), but users can also set "all" for GPU sharing.
func extractGPUDeviceIDsForECS(envVars []string) []string {
	// Only extract from container config in ECS.
	// For regular Docker, NVIDIA_VISIBLE_DEVICES is added by the container runtime
	// and won't be visible here - the GPU probe will read it from procfs instead.
	if !env.IsECS() {
		return nil
	}
	return extractGPUDeviceIDs(envVars)
}

// extractGPUDeviceIDs parses GPU device identifiers from NVIDIA_VISIBLE_DEVICES environment variable.
// ECS typically sets GPU UUIDs (e.g., "GPU-uuid1,GPU-uuid2"), but users can also set "all" for GPU sharing.
// Special values "all", "none", "void" are preserved and handled in matchByGPUDeviceIDs().
// Empty value returns nil (env var set but empty).
func extractGPUDeviceIDs(envVars []string) []string {
	prefix := nvidiaVisibleDevicesEnvVar + "="
	for _, e := range envVars {
		if value, found := strings.CutPrefix(e, prefix); found {
			if value == "" {
				return nil
			}
			return strings.Split(value, ",")
		}
	}
	return nil
}

func extractResources(container container.InspectResponse) workloadmeta.ContainerResources {
	var resources workloadmeta.ContainerResources

	if container.HostConfig == nil {
		return resources
	}

	numRequestedGPUs := 0
	for _, deviceRequest := range container.HostConfig.Resources.DeviceRequests {
		for _, capabilityGroup := range deviceRequest.Capabilities {
			if slices.Contains(capabilityGroup, "gpu") {
				if deviceRequest.Count == workloadmeta.RequestAllGPUs {
					numRequestedGPUs = workloadmeta.RequestAllGPUs
				} else if numRequestedGPUs != workloadmeta.RequestAllGPUs {
					numRequestedGPUs += deviceRequest.Count
				}

				if deviceRequest.Driver != "" && !slices.Contains(resources.GPUVendorList, deviceRequest.Driver) {
					resources.GPUVendorList = append(resources.GPUVendorList, deviceRequest.Driver)
				}
			}
		}
	}

	resources.GPURequest = pointer.Ptr(int64(numRequestedGPUs))
	resources.GPULimit = pointer.Ptr(int64(numRequestedGPUs))

	return resources
}
