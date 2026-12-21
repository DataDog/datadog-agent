// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker

package compliance

import (
	"context"
	"fmt"

	"github.com/distribution/reference"
	docker "github.com/moby/moby/client"

	dockerutil "github.com/DataDog/datadog-agent/pkg/util/docker"
)

// DockerClient is the Docker API client interface used by compliance inputs.
type DockerClient = docker.APIClient

func newDockerClient(ctx context.Context) (DockerClient, error) {
	cl, err := dockerutil.ConnectToDocker(ctx)
	if err != nil {
		return nil, ErrIncompatibleEnvironment
	}
	return cl, nil
}

func parseImageRepo(name string) string {
	ref, err := reference.ParseNormalizedNamed(name)
	if err == nil {
		return reference.Path(ref)
	}
	return ""
}

func (r *defaultResolver) resolveDocker(ctx context.Context, spec InputSpecDocker) (interface{}, error) {
	cl := r.dockerCl
	if cl == nil {
		return nil, ErrIncompatibleEnvironment
	}

	var resolved []interface{}
	switch spec.Kind {
	case "image":
		listResult, err := cl.ImageList(ctx, docker.ImageListOptions{All: true})
		if err != nil {
			return nil, err
		}
		for _, im := range listResult.Items {
			imageResult, err := cl.ImageInspect(ctx, im.ID)
			if err != nil {
				return nil, err
			}
			resolved = append(resolved, map[string]interface{}{
				"id":      imageResult.ID,
				"tags":    imageResult.RepoTags,
				"inspect": imageResult.InspectResponse,
			})
		}
	case "container":
		listResult, err := cl.ContainerList(ctx, docker.ContainerListOptions{All: true})
		if err != nil {
			return nil, err
		}
		for _, cn := range listResult.Items {
			inspectResult, err := cl.ContainerInspect(ctx, cn.ID, docker.ContainerInspectOptions{})
			if err != nil {
				return nil, err
			}
			imageRepo := parseImageRepo(inspectResult.Container.Config.Image)
			resolved = append(resolved, map[string]interface{}{
				"id":         inspectResult.Container.ID,
				"name":       inspectResult.Container.Name,
				"image":      inspectResult.Container.Image,
				"image_repo": imageRepo,
				"inspect":    inspectResult.Container,
			})
		}
	case "network":
		networkResult, err := cl.NetworkList(ctx, docker.NetworkListOptions{})
		if err != nil {
			return nil, err
		}
		for _, nw := range networkResult.Items {
			resolved = append(resolved, map[string]interface{}{
				"id":      nw.ID,
				"name":    nw.Name,
				"inspect": nw,
			})
		}
	case "info":
		infoResult, err := cl.Info(ctx, docker.InfoOptions{})
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, map[string]interface{}{
			"inspect": infoResult.Info,
		})
	case "version":
		versionResult, err := cl.ServerVersion(ctx, docker.ServerVersionOptions{})
		if err != nil {
			return nil, err
		}
		// KernelVersion was removed from client.ServerVersionResult in v29
		// but is still available in the Engine component details.
		kernelVersion := ""
		for _, comp := range versionResult.Components {
			if comp.Name == "Engine" {
				if kv, ok := comp.Details["KernelVersion"]; ok {
					kernelVersion = kv
				}
			}
		}
		resolved = append(resolved, map[string]interface{}{
			"version":       versionResult.Version,
			"apiVersion":    versionResult.APIVersion,
			"platform":      versionResult.Platform.Name,
			"experimental":  versionResult.Experimental, //nolint:staticcheck // SA1019: field is deprecated upstream but still needed for compliance checks
			"os":            versionResult.Os,
			"arch":          versionResult.Arch,
			"kernelVersion": kernelVersion,
		})
	default:
		return nil, fmt.Errorf("unsupported docker object kind '%q'", spec.Kind)
	}

	return resolved, nil
}
