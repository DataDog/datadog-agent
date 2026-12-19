// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadmetafilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/util/workloadmeta"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	dderrors "github.com/DataDog/datadog-agent/pkg/errors"
	"github.com/DataDog/datadog-agent/pkg/util/cache"
	containersimage "github.com/DataDog/datadog-agent/pkg/util/containers/image"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/retry"
	cerrdefs "github.com/containerd/errdefs"
	dcontainer "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
)

// DockerUtil wraps interactions with a local docker API.
type DockerUtil struct {
	// used to setup the DockerUtil
	initRetry retry.Retrier

	sync.Mutex
	cli          *client.Client
	queryTimeout time.Duration
	// image sha mapping cache
	imageNameBySha map[string]string
	// event subscribers and state
	eventState *eventStreamState
}

// init makes an empty DockerUtil bootstrap itself.
// This is not exposed as public API but is called by the retrier embed.
func (d *DockerUtil) init() error {
	d.queryTimeout = pkgconfigsetup.Datadog().GetDuration("docker_query_timeout") * time.Second

	// Major failure risk is here, do that first
	ctx, cancel := context.WithTimeout(context.Background(), d.queryTimeout)
	defer cancel()
	cli, err := ConnectToDocker(ctx)
	if err != nil {
		return err
	}

	d.cli = cli
	d.imageNameBySha = make(map[string]string)
	d.eventState = newEventStreamState()

	return nil
}

// ConnectToDocker connects to docker and negotiates the API version
func ConnectToDocker(ctx context.Context) (*client.Client, error) {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return nil, err
	}
	// client.New does not actually contact the server. Force a round-trip to
	// verify availability. Use Ping rather than Info: Ping only reads HTTP
	// headers, while Info decodes the full /info JSON payload. Some daemons
	// emit DefaultAddressPools[].Base values that are not valid CIDRs, which
	// fail moby v29's strict netip.Prefix decoding and would prevent
	// DockerUtil from initializing at all.
	if _, err := cli.Ping(ctx, client.PingOptions{}); err != nil {
		return nil, err
	}

	log.Debugf("Successfully connected to Docker server")

	return cli, nil
}

// Images returns a slice of all images.
func (d *DockerUtil) Images(ctx context.Context, includeIntermediate bool) ([]image.Summary, error) {
	ctx, cancel := context.WithTimeout(ctx, d.queryTimeout)
	defer cancel()
	result, err := d.cli.ImageList(ctx, client.ImageListOptions{All: includeIntermediate})
	if err != nil {
		return nil, fmt.Errorf("unable to list docker images: %s", err)
	}
	return result.Items, nil
}

// CountVolumes returns the number of attached and dangling volumes.
func (d *DockerUtil) CountVolumes(ctx context.Context) (int, int, error) {
	attachedFilter, _ := buildDockerFilter("dangling", "false")
	danglingFilter, _ := buildDockerFilter("dangling", "true")
	ctx, cancel := context.WithTimeout(ctx, d.queryTimeout)
	defer cancel()

	attachedVolumes, err := d.cli.VolumeList(ctx, attachedFilter)
	if err != nil {
		return 0, 0, fmt.Errorf("unable to list attached docker volumes: %s", err)
	}
	danglingVolumes, err := d.cli.VolumeList(ctx, danglingFilter)
	if err != nil {
		return 0, 0, fmt.Errorf("unable to list dangling docker volumes: %s", err)
	}

	return len(attachedVolumes.Items), len(danglingVolumes.Items), nil
}

// RawClient returns the underlying docker client being used by this object.
func (d *DockerUtil) RawClient() *client.Client {
	return d.cli
}

// RawContainerList wraps around the docker client's ContainerList method.
// Value validation and error handling are the caller's responsibility.
func (d *DockerUtil) RawContainerList(ctx context.Context, options client.ContainerListOptions) ([]dcontainer.Summary, error) {
	ctx, cancel := context.WithTimeout(ctx, d.queryTimeout)
	defer cancel()
	result, err := d.cli.ContainerList(ctx, options)
	if err != nil {
		return nil, err
	}
	return result.Items, nil
}

// RawContainerListWithFilter is like RawContainerList but with a container filter.
func (d *DockerUtil) RawContainerListWithFilter(ctx context.Context, options client.ContainerListOptions, filter workloadfilter.FilterBundle, wmeta workloadmeta.Component) ([]dcontainer.Summary, error) {
	containers, err := d.RawContainerList(ctx, options)
	if err != nil {
		return nil, err
	}

	if filter == nil {
		return containers, nil
	}

	isExcluded := func(container dcontainer.Summary) bool {
		pod, _ := wmeta.GetKubernetesPodForContainer(container.ID)
		filterablePod := workloadmetafilter.CreatePod(pod)
		for _, name := range container.Names {
			filterableContainer := workloadfilter.CreateContainer(container.ID, name, container.Image, filterablePod)
			if filter.IsExcluded(filterableContainer) {
				log.Tracef("Container with ID %q and image %q is filtered-out", container.ID, container.Image)
				return true
			}
		}

		return false
	}

	filtered := []dcontainer.Summary{}
	for _, container := range containers {
		if !isExcluded(container) {
			filtered = append(filtered, container)
		}
	}

	return filtered, nil
}

// GetHostname returns the hostname from the docker api
func (d *DockerUtil) GetHostname(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, d.queryTimeout)
	defer cancel()
	info, err := safeInfo(ctx, d.cli)
	if err != nil {
		return "", fmt.Errorf("unable to get Docker info: %s", err)
	}
	return info.Name, nil
}

// GetStorageStats returns the docker global storage stats if available
// or ErrStorageStatsNotAvailable
func (d *DockerUtil) GetStorageStats(ctx context.Context) ([]*StorageStats, error) {
	ctx, cancel := context.WithTimeout(ctx, d.queryTimeout)
	defer cancel()
	info, err := safeInfo(ctx, d.cli)
	if err != nil {
		return []*StorageStats{}, fmt.Errorf("unable to get Docker info: %s", err)
	}
	return parseStorageStatsFromInfo(info)
}

func isImageShaOrRepoDigest(image string) bool {
	return strings.HasPrefix(image, "sha256:") || strings.Contains(image, "@sha256:")
}

// ResolveImageName will resolve sha image name to their user-friendly name.
// For non-sha/non-repodigest names we will just return the name as-is.
func (d *DockerUtil) ResolveImageName(ctx context.Context, image string) (string, error) {
	if !isImageShaOrRepoDigest(image) {
		return image, nil
	}

	d.Lock()
	if preferredName, found := d.imageNameBySha[image]; found {
		d.Unlock()
		return preferredName, nil
	}

	ctx, cancel := context.WithTimeout(ctx, d.queryTimeout)
	defer cancel()
	r, err := d.cli.ImageInspect(ctx, image)
	if err != nil {
		// Only log errors that aren't "not found" because some images may
		// just not be available in docker inspect.
		if !cerrdefs.IsNotFound(err) {
			d.Unlock()
			return image, err
		}
		d.imageNameBySha[image] = image
		d.Unlock()
		return image, nil
	}

	name := d.cachedImageName(r.InspectResponse.ID, r.InspectResponse.RepoTags, r.InspectResponse.RepoDigests)
	d.Unlock()
	return name, nil
}

// GetPreferredImageName returns the cached name of the image of imageID, and on
// a cache miss names it as UpdateImageName does and caches the name.
func (d *DockerUtil) GetPreferredImageName(imageID string, repoTags []string, repoDigests []string) string {
	d.Lock()
	defer d.Unlock()
	return d.cachedImageName(imageID, repoTags, repoDigests)
}

// cachedImageName is GetPreferredImageName for a caller that holds the lock.
func (d *DockerUtil) cachedImageName(imageID string, repoTags []string, repoDigests []string) string {
	if preferredName, found := d.imageNameBySha[imageID]; found {
		return preferredName
	}

	preferredName := PreferredImageName(imageID, repoTags, repoDigests)
	d.imageNameBySha[imageID] = preferredName
	return preferredName
}

// UpdateImageName names the image of imageID from repoTags and repoDigests,
// caches the name for GetPreferredImageName and ResolveImageName, and returns
// it.
func (d *DockerUtil) UpdateImageName(imageID string, repoTags []string, repoDigests []string) string {
	name := PreferredImageName(imageID, repoTags, repoDigests)
	d.Lock()
	defer d.Unlock()
	d.imageNameBySha[imageID] = name
	return name
}

// PreferredImageName returns the first tag of an image in sorted order, else
// the repository of its first digest reference in sorted order, else imageID.
func PreferredImageName(imageID string, repoTags []string, repoDigests []string) string {
	if tags := TagRefs(repoTags); len(tags) > 0 {
		return slices.Min(tags)
	}
	refs := DigestRefs(repoTags, repoDigests)
	if len(refs) == 0 {
		return imageID
	}
	repo, _, _ := strings.Cut(slices.Min(refs), "@")
	return repo
}

// TagRefs returns, in a new slice, the refs that are tags. Docker's containerd
// image store lists digest references in an image's RepoTags too.
func TagRefs(refs []string) []string {
	return slices.DeleteFunc(slices.Clone(refs), func(ref string) bool {
		return strings.Contains(ref, "@")
	})
}

// DigestRefs returns, in a new slice, the digest references in repoDigests
// then repoTags, each once with its tag dropped, as the classic store has them.
func DigestRefs(repoTags []string, repoDigests []string) []string {
	var digests []string
	for _, ref := range slices.Concat(repoDigests, repoTags) {
		if !strings.Contains(ref, "@") {
			continue
		}
		ref = containersimage.RepoDigest(ref)
		if !slices.Contains(digests, ref) {
			digests = append(digests, ref)
		}
	}
	return digests
}

// ForgetImageName drops the cached name of the image of imageID.
func (d *DockerUtil) ForgetImageName(imageID string) {
	d.Lock()
	defer d.Unlock()
	delete(d.imageNameBySha, imageID)
}

// ForgetMissingImageNames drops the names cached under their own key, as
// ResolveImageName caches a missing image. An image with no tags and no
// digests, which its ID names, gets its name back on its next read.
func (d *DockerUtil) ForgetMissingImageNames() {
	d.Lock()
	defer d.Unlock()
	maps.DeleteFunc(d.imageNameBySha, func(ref, name string) bool { return ref == name })
}

// ImageInspect returns an image inspect object for a given image ID
func (d *DockerUtil) ImageInspect(ctx context.Context, imageID string) (image.InspectResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, d.queryTimeout)
	defer cancel()

	result, err := d.cli.ImageInspect(ctx, imageID)
	if err != nil {
		return result.InspectResponse, fmt.Errorf("error inspecting image: %w", err)
	}

	return result.InspectResponse, nil
}

// ImageHistory returns the history for a given image ID
func (d *DockerUtil) ImageHistory(ctx context.Context, imageID string) ([]image.HistoryResponseItem, error) {
	ctx, cancel := context.WithTimeout(ctx, d.queryTimeout)
	defer cancel()

	result, err := d.cli.ImageHistory(ctx, imageID)
	if err != nil {
		return result.Items, fmt.Errorf("error getting image history: %w", err)
	}

	return result.Items, nil
}

// ResolveImageNameFromContainer will resolve the container sha image name to their user-friendly name.
// It is similar to ResolveImageName except it tries to match the image to the container Config.Image.
// For non-sha names we will just return the name as-is.
func (d *DockerUtil) ResolveImageNameFromContainer(ctx context.Context, co dcontainer.InspectResponse) (string, error) {
	if co.Config.Image != "" && !isImageShaOrRepoDigest(co.Config.Image) {
		return co.Config.Image, nil
	}

	return d.ResolveImageName(ctx, co.Image)
}

// Inspect returns a docker inspect object for a given container ID.
// It tries to locate the container in the inspect cache before making the docker inspect call
func (d *DockerUtil) Inspect(ctx context.Context, id string, withSize bool) (dcontainer.InspectResponse, error) {
	cacheKey := GetInspectCacheKey(id, withSize)
	var container dcontainer.InspectResponse

	cached, hit := cache.Cache.Get(cacheKey)
	// Try to get sized hit if we got a miss and withSize=false
	if !hit && !withSize {
		cached, hit = cache.Cache.Get(GetInspectCacheKey(id, true))
	}

	if hit {
		container, ok := cached.(dcontainer.InspectResponse)
		if !ok {
			log.Errorf("Invalid inspect cache format, forcing a cache miss")
		} else {
			return container, nil
		}
	}

	container, err := d.InspectNoCache(ctx, id, withSize)
	if err != nil {
		return container, err
	}

	// cache the inspect for 10 seconds to reduce pressure on the daemon
	cache.Cache.Set(cacheKey, container, 10*time.Second)

	return container, nil
}

// InspectNoCache returns a docker inspect object for a given container ID. It
// ignores the inspect cache, always collecting fresh data from the docker
// daemon.
func (d *DockerUtil) InspectNoCache(ctx context.Context, id string, withSize bool) (dcontainer.InspectResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, d.queryTimeout)
	defer cancel()

	result, err := d.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{Size: withSize})
	container := result.Container
	if cerrdefs.IsNotFound(err) {
		return container, dderrors.NewNotFound("docker container " + id)
	}
	if err != nil {
		// A port key the strict decoder rejects fails the entire inspect, so try
		// to recover it rather than dropping the container. recoverInspect
		// confirms the payload was really at fault; anything else falls through
		// to the original error. See CONS-8441.
		if !isInvalidPortKeyError(err) {
			return container, err
		}
		if c, ok := d.recoverInspect(ctx, id, withSize); ok {
			log.Debugf("recovered inspect for container %s after decode error: %s", id, err)
			container = c
		} else {
			return container, err
		}
	}

	// Check for empty inspect data
	if container.ID == "" {
		return container, errors.New("invalid inspect data")
	}

	return container, nil
}

// AllContainerLabels retrieves all running containers (`docker ps`) and returns
// a map mapping containerID to container labels as a map[string]string
func (d *DockerUtil) AllContainerLabels(ctx context.Context) (map[string]map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, d.queryTimeout)
	defer cancel()
	result, err := d.cli.ContainerList(ctx, client.ContainerListOptions{})
	if err != nil {
		return nil, fmt.Errorf("error listing containers: %s", err)
	}
	containers := result.Items

	labelMap := make(map[string]map[string]string)

	for _, container := range containers {
		if len(container.ID) == 0 {
			continue
		}
		labelMap[container.ID] = container.Labels
	}

	return labelMap, nil
}

// GetContainerStats returns docker container stats
func (d *DockerUtil) GetContainerStats(ctx context.Context, containerID string) (*dcontainer.StatsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, d.queryTimeout)
	defer cancel()
	stats, err := d.cli.ContainerStats(ctx, containerID, client.ContainerStatsOptions{})
	if err != nil {
		return nil, fmt.Errorf("unable to get Docker stats: %s", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, stats.Body)
		stats.Body.Close()
	}()
	containerStats := &dcontainer.StatsResponse{}
	err = json.NewDecoder(stats.Body).Decode(&containerStats)
	if err != nil {
		return nil, fmt.Errorf("error listing containers: %s", err)
	}
	return containerStats, nil
}

// ContainerLogs returns a container logs reader
func (d *DockerUtil) ContainerLogs(ctx context.Context, container string, options client.ContainerLogsOptions) (io.ReadCloser, error) {
	return d.cli.ContainerLogs(ctx, container, options)
}

// GetContainerPIDs returns a list of containerID's running PIDs
func (d *DockerUtil) GetContainerPIDs(ctx context.Context, containerID string) ([]int, error) {

	// Index into the returned [][]string slice for process IDs
	pidIdx := -1

	// Docker API to collect PIDs associated with containerID
	procs, err := d.cli.ContainerTop(ctx, containerID, client.ContainerTopOptions{})
	if err != nil {
		return nil, fmt.Errorf("unable to get PIDs for container %s: %s", containerID, err)
	}

	// get the offset into the string[][] slice for the process ID index
	for idx, val := range procs.Titles {
		if val == "PID" {
			pidIdx = idx
			break
		}
	}
	if pidIdx == -1 {
		return nil, errors.New("unable to locate PID index into returned process slice")
	}

	// Create slice large enough to hold each PID
	pids := make([]int, len(procs.Processes))

	// Iterate returned Processes and pull out their PIDs
	for idx, entry := range procs.Processes {
		// Convert to ints
		pid, sterr := strconv.Atoi(entry[pidIdx])
		if sterr != nil {
			log.Debugf("unable to convert PID to int: %s", sterr)
			continue
		}
		pids[idx] = pid
	}
	return pids, nil
}
