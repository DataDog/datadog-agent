// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker

package docker

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveImageName(t *testing.T) {
	ctx := context.Background()
	imageName := "datadog/docker-dd-agent:latest"
	imageSha := "sha256:bdc7dc8ba08c2ac8c8e03550d8ebf3297a669a3f03e36c377b9515f08c1b4ef4"
	imageWithShaTag := "datadog/docker-dd-agent@sha256:9aab42bf6a2a068b797fe7d91a5d8d915b10dbbc3d6f2b10492848debfba6044"

	assert := assert.New(t)
	globalDockerUtil = &DockerUtil{
		cli:            nil,
		imageNameBySha: make(map[string]string),
	}
	globalDockerUtil.imageNameBySha[imageWithShaTag] = imageName
	globalDockerUtil.imageNameBySha[imageSha] = imageName
	for i, tc := range []struct {
		input    string
		expected string
	}{
		{
			input:    "",
			expected: "",
		}, {
			input:    imageName,
			expected: imageName,
		}, {
			input:    imageWithShaTag,
			expected: imageName,
		}, {
			input:    imageSha,
			expected: imageName,
		},
	} {
		t.Run(fmt.Sprintf("case %d", i), func(*testing.T) {
			name, err := globalDockerUtil.ResolveImageName(ctx, tc.input)
			assert.Equal(tc.expected, name, "test %s failed", i)
			assert.Nil(err, "test %s failed", i)
		})
	}
}

// TestResolveImageNameMissingImage checks that ResolveImageName resolves an
// image the daemon no longer has to its own reference, from the first call.
func TestResolveImageNameMissingImage(t *testing.T) {
	const image = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/images/"+image+"/json") {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	cli, err := client.New(client.WithHost(dockerHostFromTestServer(srv.URL)), client.WithAPIVersion("1.54"))
	require.NoError(t, err)
	d := &DockerUtil{cli: cli, queryTimeout: 30 * time.Second, imageNameBySha: make(map[string]string)}

	for i := range 2 {
		name, err := d.ResolveImageName(t.Context(), image)
		require.NoErrorf(t, err, "call %d", i)
		assert.Equalf(t, image, name, "call %d", i)
	}
}

// TestImageInspectMissingImage checks that ImageInspect returns, for an image
// the daemon is missing, an error that cerrdefs.IsNotFound reports.
func TestImageInspectMissingImage(t *testing.T) {
	const image = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/images/"+image+"/json") {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	cli, err := client.New(client.WithHost(dockerHostFromTestServer(srv.URL)), client.WithAPIVersion("1.54"))
	require.NoError(t, err)
	d := &DockerUtil{cli: cli, queryTimeout: 30 * time.Second, imageNameBySha: make(map[string]string)}

	_, err = d.ImageInspect(t.Context(), image)
	assert.Truef(t, cerrdefs.IsNotFound(err), "error %v", err)
}

func TestResolveImageNameFromContainer(t *testing.T) {
	ctx := context.Background()
	imageName := "datadog/docker-dd-agent:latest"
	imageSha := "sha256:bdc7dc8ba08c2ac8c8e03550d8ebf3297a669a3f03e36c377b9515f08c1b4ef4"
	imageWithShaTag := "datadog/docker-dd-agent@sha256:9aab42bf6a2a068b797fe7d91a5d8d915b10dbbc3d6f2b10492848debfba6044"

	assert := assert.New(t)
	globalDockerUtil = &DockerUtil{
		cli:            nil,
		imageNameBySha: make(map[string]string),
	}
	globalDockerUtil.imageNameBySha[imageWithShaTag] = imageName
	globalDockerUtil.imageNameBySha[imageSha] = imageName

	for _, tc := range []struct {
		name          string
		input         container.InspectResponse
		expectedImage string
	}{
		{
			name: "test empty config image name",
			input: container.InspectResponse{
				Image:  imageSha,
				Config: &container.Config{},
			},
			expectedImage: imageName,
		},
		{
			name: "test standard config image name",
			input: container.InspectResponse{
				Image:  "ignored",
				Config: &container.Config{Image: imageName},
			},
			expectedImage: imageName,
		},
		{
			name: "test config image name as sha tag",
			input: container.InspectResponse{
				Image:  imageSha,
				Config: &container.Config{Image: imageSha},
			},
			expectedImage: imageName,
		},
		{
			name: "test config image name with sha tag",
			input: container.InspectResponse{
				Image:  imageSha,
				Config: &container.Config{Image: imageWithShaTag},
			},
			expectedImage: imageName,
		},
	} {
		t.Run("case "+tc.name, func(*testing.T) {
			result, err := globalDockerUtil.ResolveImageNameFromContainer(ctx, tc.input)
			assert.Equal(tc.expectedImage, result, "%s test failed; expected %s but got %s", tc.name, tc.expectedImage, result)
			assert.Nil(err, "%s test failed; expected nil error but got %s", tc.name, err)
		})
	}
}

func TestResolveImageNameFromContainerError(t *testing.T) {
	ctx := context.Background()
	imageSha := "sha256:bdc7dc8ba08c2ac8c8e03550d8ebf3297a669a3f03e36c377b9515f08c1b4ef4"
	assert := assert.New(t)

	// This returns a nil client because the transport verification fails
	cli, _ := client.New(client.FromEnv)

	globalDockerUtil = &DockerUtil{
		cli:            cli,
		imageNameBySha: make(map[string]string),
	}

	input := container.InspectResponse{
		Image:  imageSha,
		Config: &container.Config{Image: imageSha},
	}

	result, err := globalDockerUtil.ResolveImageNameFromContainer(ctx, input)
	assert.Equal(imageSha, result, "test failed; expected %s but got %s", imageSha, result)
	assert.NotNil(err, "test failed; expected an error but got %s", err)
}

func TestForgetImageNames(t *testing.T) {
	d := &DockerUtil{imageNameBySha: map[string]string{
		"sha256:1111": "alpine:3.20",
		"sha256:2222": "redis",
		// ResolveImageName caches a missing image under its own reference.
		"sha256:3333": "sha256:3333",
	}}

	d.ForgetImageName("sha256:1111")
	assert.Equal(t, map[string]string{"sha256:2222": "redis", "sha256:3333": "sha256:3333"}, d.imageNameBySha)

	d.ForgetMissingImageNames()
	assert.Equal(t, map[string]string{"sha256:2222": "redis"}, d.imageNameBySha)
}
