// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker && trivy && containerd

package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	cutil "github.com/DataDog/datadog-agent/pkg/util/containerd"
	"github.com/DataDog/datadog-agent/pkg/util/docker"
)

// store caches the client of the daemon's containerd image store.
var store = containerdStore{lookup: lookupContainerdStore}

// storeRetryDelay is how long a failed lookup of the containerd image store
// stands before the next scan looks again.
const storeRetryDelay = 5 * time.Minute

// containerdStore is the containerd image store of the Docker daemon.
type containerdStore struct {
	lookup func(context.Context) (cutil.ContainerdItf, string, error)

	mu      sync.Mutex
	cl      cutil.ContainerdItf
	ns      string
	err     error
	retryAt time.Time
}

// scanContainerdStore scans in place an image of the daemon's containerd
// image store, through containerd's snapshotter. Each scan holds a lease and
// a view snapshot in the daemon's namespace while it runs.
func (c *Collector) scanContainerdStore(ctx context.Context, imgMeta *workloadmeta.ContainerImageMetadata) (sbom.Report, error) {
	cl, ns, err := store.get(ctx)
	if err != nil {
		return nil, err
	}
	// The image ID of the containerd image store is the image's target digest.
	imgs, err := cl.ListImagesWithDigest(ns, imgMeta.ID)
	if err != nil {
		return nil, err
	}
	if len(imgs) == 0 {
		return nil, fmt.Errorf("image %s is missing from containerd namespace %s", imgMeta.ID, ns)
	}
	meta := *imgMeta
	meta.Namespace = ns
	return c.trivyCollector.ScanContainerdImageFromSnapshotter(ctx, &meta, imgs[0], cl, c.opts)
}

// get returns a client of the daemon's containerd image store and the
// namespace of its images. It keeps a client and errNoContainerdStore, and
// returns any other lookup error until storeRetryDelay has passed.
func (s *containerdStore) get(ctx context.Context) (cutil.ContainerdItf, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cl != nil || errors.Is(s.err, errNoContainerdStore) || time.Now().Before(s.retryAt) {
		return s.cl, s.ns, s.err
	}
	s.cl, s.ns, s.err = s.lookup(ctx)
	if s.err != nil && !errors.Is(s.err, errNoContainerdStore) && ctx.Err() == nil {
		s.retryAt = time.Now().Add(storeRetryDelay)
	}
	return s.cl, s.ns, s.err
}

// lookupContainerdStore connects to the daemon's containerd image store, and
// returns errNoContainerdStore when the daemon keeps its images with a graph
// driver.
func lookupContainerdStore(ctx context.Context) (cutil.ContainerdItf, string, error) {
	du, err := docker.GetDockerUtil()
	if err != nil {
		return nil, "", err
	}
	info, ok, err := du.ContainerdStore(ctx)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "", errNoContainerdStore
	}
	socket, err := findSocket(containerdSocketCandidates(info.Address, hostRoot()))
	if err != nil {
		return nil, "", err
	}
	cl, err := cutil.NewContainerdUtilWithSocket(socket)
	if err != nil {
		return nil, "", err
	}
	return cl, info.Namespace, nil
}

// hostRoot returns the directory where the Agent sees the root of the host.
func hostRoot() string {
	if !env.IsContainerized() {
		return ""
	}
	if root := os.Getenv("HOST_ROOT"); root != "" {
		return root
	}
	return "/host"
}

// containerdSocketCandidates returns the paths where the Agent may find the
// containerd socket that the daemon reports at addr: under root, where /run
// can also show as /var/run, then at addr itself.
func containerdSocketCandidates(addr, root string) []string {
	var paths []string
	if root != "" {
		paths = append(paths, filepath.Join(root, addr))
		if strings.HasPrefix(addr, "/run/") {
			paths = append(paths, filepath.Join(root, "var", addr))
		}
	}
	return append(paths, addr)
}

// findSocket returns the first of paths that is a socket. The containerd
// dialer retries a missing socket until its connection timeout, so the
// Agent checks the paths first.
func findSocket(paths []string) (string, error) {
	var errs []error
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if fi.Mode()&os.ModeSocket != 0 {
			return p, nil
		}
		errs = append(errs, fmt.Errorf("%s is not a socket", p))
	}
	return "", fmt.Errorf("containerd socket: %w", errors.Join(errs...))
}
