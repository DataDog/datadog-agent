// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux || windows

package docker

import (
	"errors"
	"maps"
	"os"
	"path"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	runnerdef "github.com/DataDog/datadog-agent/comp/healthplatform/runner/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/util/system/socket"
)

const (
	defaultLinuxDockerSocket       = "/var/run/docker.sock"
	defaultWindowsDockerSocketPath = "//./pipe/docker_engine"
	defaultHostMountPrefix         = "/host"

	unixSocketPrefix   = "unix://"
	winNamedPipePrefix = "npipe://"

	socketTimeout = 500 * time.Millisecond
)

// otherContainerRuntimeFeatures lists non-Docker runtimes that can still feed container data.
var otherContainerRuntimeFeatures = []env.Feature{env.Containerd, env.Crio, env.Podman}

func (c *checker) impactContext() map[string]string {
	ctx := map[string]string{}
	if c.detectedFeatures == nil {
		return ctx
	}
	features, ok := c.detectedFeatures()
	if !ok {
		return ctx
	}

	_, dockerDetected := features[env.Docker]
	ctx[contextKeyDockerFeatureDetected] = strconv.FormatBool(dockerDetected)

	var runtimes []string
	for _, f := range otherContainerRuntimeFeatures {
		if _, present := features[f]; present {
			runtimes = append(runtimes, string(f))
		}
	}
	sort.Strings(runtimes)
	ctx[contextKeyOtherContainerRuntimes] = strings.Join(runtimes, ",")
	if !dockerDetected {
		ctx[contextKeyImpactSince] = c.startedAt.UTC().Format(time.RFC3339)
	}
	return ctx
}

// applyImpactContext copies the impact keys into every report's Context.
func applyImpactContext(reports []runnerdef.IssueReport, impact map[string]string) {
	for i := range reports {
		if reports[i].Context == nil {
			reports[i].Context = map[string]string{}
		}
		maps.Copy(reports[i].Context, impact)
	}
}

// Check reports an issue for every Docker socket/named pipe that is unreachable, split by permission-denied vs. other dial failures, skipping or narrowing to the DOCKER_HOST-selected socket when it's set.
func (c *checker) Check() ([]runnerdef.IssueReport, error) {
	socketPaths := getDockerSocketPaths()
	if host, ok := os.LookupEnv("DOCKER_HOST"); ok {
		matched, isDefault := matchingDefaultSocketPath(host, socketPaths)
		if !isDefault {
			return nil, nil
		}
		socketPaths = []string{matched}
	}

	permissionSockets, unavailableSockets := classifySockets(socketPaths)
	// Sort so the socketPaths string and the id digest are order-independent.
	sort.Strings(permissionSockets)
	sort.Strings(unavailableSockets)

	var reports []runnerdef.IssueReport
	if len(permissionSockets) > 0 {
		socketPaths := strings.Join(permissionSockets, ",")
		reports = append(reports, runnerdef.IssueReport{
			IssueID:   c.instanceIssueID(PermissionIssueID, socketPaths),
			IssueName: PermissionIssueName,
			Source:    "docker",
			Context: map[string]string{
				"socketPaths": socketPaths,
				"os":          runtime.GOOS,
			},
			Tags: []string{"docker-socket", "permissions"},
		})
	}
	if len(unavailableSockets) > 0 {
		socketPaths := strings.Join(unavailableSockets, ",")
		reports = append(reports, runnerdef.IssueReport{
			IssueID:   c.instanceIssueID(SocketUnavailableIssueID, socketPaths),
			IssueName: SocketUnavailableIssueName,
			Source:    "docker",
			Context: map[string]string{
				"socketPaths": socketPaths,
				"os":          runtime.GOOS,
			},
			Tags: []string{"docker-socket", "unavailable"},
		})
	}

	if len(reports) > 0 {
		applyImpactContext(reports, c.impactContext())
	}
	return reports, nil
}

// classifySockets partitions socketPaths into permission-denied and other-dial-failure paths, omitting ones that don't exist or are reachable.
func classifySockets(socketPaths []string) (permissionSockets, unavailableSockets []string) {
	for _, socketPath := range socketPaths {
		exists, err := socket.IsAvailable(socketPath, socketTimeout)
		switch {
		case !exists || err == nil:
			// absent or reachable -> not an issue
		case errors.Is(err, os.ErrPermission):
			permissionSockets = append(permissionSockets, socketPath)
		default:
			unavailableSockets = append(unavailableSockets, socketPath)
		}
	}
	return permissionSockets, unavailableSockets
}

// matchingDefaultSocketPath reports which entry in socketPaths host resolves to, as opposed to a genuine user-configured custom endpoint.
func matchingDefaultSocketPath(host string, socketPaths []string) (path string, ok bool) {
	prefix := unixSocketPrefix
	if runtime.GOOS == "windows" {
		prefix = winNamedPipePrefix
	}
	for _, p := range socketPaths {
		if host == prefix+p {
			return p, true
		}
	}
	return "", false
}

// getDockerSocketPaths returns the default Docker socket paths to check
func getDockerSocketPaths() []string {
	if runtime.GOOS == "windows" {
		return []string{defaultWindowsDockerSocketPath}
	}

	// On Linux, check both with and without host mount prefix
	paths := []string{defaultLinuxDockerSocket}
	if isContainerized() {
		paths = append(paths, path.Join(defaultHostMountPrefix, defaultLinuxDockerSocket))
	}
	return paths
}

// isContainerized checks if the agent is running in a container
func isContainerized() bool {
	// Check common container indicators
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if _, err := os.Stat("/run/.containerenv"); err == nil {
		return true
	}
	return false
}
