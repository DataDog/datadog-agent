// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !docker

package compliance

import "context"

// DockerClient is a minimal stub interface used when built without the docker tag.
type DockerClient interface {
	Close() error
}

func newDockerClient(_ context.Context) (DockerClient, error) {
	return nil, ErrIncompatibleEnvironment
}

func (r *defaultResolver) resolveDocker(_ context.Context, _ InputSpecDocker) (interface{}, error) {
	return nil, ErrIncompatibleEnvironment
}
