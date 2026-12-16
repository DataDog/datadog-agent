// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2022-present Datadog, Inc.

package containerimage

import (
	"testing"
	"testing/synctest"
	"time"

	model "github.com/DataDog/agent-payload/v5/contimage"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"google.golang.org/protobuf/proto"
	timestamp "google.golang.org/protobuf/types/known/timestamppb"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	pkgconfigmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

func TestProcessEvents(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)

	tests := []struct {
		name           string
		inputEvents    []workloadmeta.Event
		expectedImages []*model.ContainerImage
	}{
		{
			name: "standard case",
			inputEvents: []workloadmeta.Event{
				{
					Type: workloadmeta.EventTypeSet,
					Entity: &workloadmeta.ContainerImageMetadata{
						EntityID: workloadmeta.EntityID{
							Kind: workloadmeta.KindContainerImageMetadata,
							ID:   "sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						},
						RepoTags: []string{
							"datadog/agent:7-rc",
							"datadog/agent:7.41.1-rc.1",
							"gcr.io/datadoghq/agent:7-rc",
							"gcr.io/datadoghq/agent:7.41.1-rc.1",
							"public.ecr.aws/datadog/agent:7-rc",
							"public.ecr.aws/datadog/agent:7.41.1-rc.1",
						},
						RepoDigests: []string{
							"datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
							"gcr.io/datadoghq/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
							"public.ecr.aws/datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
						},
						SizeBytes:    42,
						OS:           "DOS",
						OSVersion:    "6.22",
						Architecture: "80486DX",
						Created:      time.Unix(1000, 1001),
						Layers: []workloadmeta.ContainerImageLayer{
							{
								MediaType: "media",
								DiffID:    "digest_layer_1",
								SizeBytes: 43,
								URLs:      []string{"url"},
								History: &v1.History{
									Created: pointer.Ptr(time.Unix(42, 43)),
								},
							},
							{
								MediaType: "media",
								DiffID:    "digest_layer_2",
								URLs:      []string{"url"},
								SizeBytes: 44,
								History: &v1.History{
									Created: pointer.Ptr(time.Unix(43, 44)),
								},
							},
						},
					},
				},
			},
			expectedImages: []*model.ContainerImage{
				{
					Id: "datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:datadog/agent",
						"short_image:agent",
						"image_tag:7-rc",
						"image_tag:7.41.1-rc.1",
					},
					Name:      "datadog/agent",
					Registry:  "",
					ShortName: "agent",
					RepoTags: []string{
						"7-rc",
						"7.41.1-rc.1",
					},
					Digest:      "sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					Size:        42,
					RepoDigests: []string{"datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409"},
					Os: &model.ContainerImage_OperatingSystem{
						Name:         "DOS",
						Version:      "6.22",
						Architecture: "80486DX",
					},
					Layers: []*model.ContainerImage_ContainerImageLayer{
						{
							Urls:      []string{"url"},
							MediaType: "media",
							Digest:    "digest_layer_1",
							Size:      43,
							History: &model.ContainerImage_ContainerImageLayer_History{
								Created: &timestamp.Timestamp{
									Seconds: 42,
									Nanos:   43,
								},
							},
						},
						{
							Urls:      []string{"url"},
							MediaType: "media",
							Digest:    "digest_layer_2",
							Size:      44,
							History: &model.ContainerImage_ContainerImageLayer_History{
								Created: &timestamp.Timestamp{
									Seconds: 43,
									Nanos:   44,
								},
							},
						},
					},
					BuiltAt: &timestamp.Timestamp{
						Seconds: 1000,
						Nanos:   1001,
					},
				},
				{
					Id: "gcr.io/datadoghq/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:gcr.io/datadoghq/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:gcr.io/datadoghq/agent",
						"short_image:agent",
						"image_tag:7-rc",
						"image_tag:7.41.1-rc.1",
					},
					Name:      "gcr.io/datadoghq/agent",
					Registry:  "gcr.io",
					ShortName: "agent",
					RepoTags: []string{
						"7-rc",
						"7.41.1-rc.1",
					},
					Digest:      "sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					Size:        42,
					RepoDigests: []string{"gcr.io/datadoghq/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409"},
					Os: &model.ContainerImage_OperatingSystem{
						Name:         "DOS",
						Version:      "6.22",
						Architecture: "80486DX",
					},
					Layers: []*model.ContainerImage_ContainerImageLayer{
						{
							Urls:      []string{"url"},
							MediaType: "media",
							Digest:    "digest_layer_1",
							Size:      43,
							History: &model.ContainerImage_ContainerImageLayer_History{
								Created: &timestamp.Timestamp{
									Seconds: 42,
									Nanos:   43,
								},
							},
						},
						{
							Urls:      []string{"url"},
							MediaType: "media",
							Digest:    "digest_layer_2",
							Size:      44,
							History: &model.ContainerImage_ContainerImageLayer_History{
								Created: &timestamp.Timestamp{
									Seconds: 43,
									Nanos:   44,
								},
							},
						},
					},
					BuiltAt: &timestamp.Timestamp{
						Seconds: 1000,
						Nanos:   1001,
					},
				},
				{
					Id: "public.ecr.aws/datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:public.ecr.aws/datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:public.ecr.aws/datadog/agent",
						"short_image:agent",
						"image_tag:7-rc",
						"image_tag:7.41.1-rc.1",
					},
					Name:      "public.ecr.aws/datadog/agent",
					Registry:  "public.ecr.aws",
					ShortName: "agent",
					RepoTags: []string{
						"7-rc",
						"7.41.1-rc.1",
					},
					Digest:      "sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					Size:        42,
					RepoDigests: []string{"public.ecr.aws/datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409"},
					Os: &model.ContainerImage_OperatingSystem{
						Name:         "DOS",
						Version:      "6.22",
						Architecture: "80486DX",
					},
					Layers: []*model.ContainerImage_ContainerImageLayer{
						{
							Urls:      []string{"url"},
							MediaType: "media",
							Digest:    "digest_layer_1",
							Size:      43,
							History: &model.ContainerImage_ContainerImageLayer_History{
								Created: &timestamp.Timestamp{
									Seconds: 42,
									Nanos:   43,
								},
							},
						},
						{
							Urls:      []string{"url"},
							MediaType: "media",
							Digest:    "digest_layer_2",
							Size:      44,
							History: &model.ContainerImage_ContainerImageLayer_History{
								Created: &timestamp.Timestamp{
									Seconds: 43,
									Nanos:   44,
								},
							},
						},
					},
					BuiltAt: &timestamp.Timestamp{
						Seconds: 1000,
						Nanos:   1001,
					},
				},
			},
		},
		{
			// Registry hosts that include a port (e.g. `artifactory.local:443/...`)
			// must not be split on the first colon, otherwise the registry host
			// becomes the image name and the port becomes part of the tag.
			name: "registry with port in repo tag",
			inputEvents: []workloadmeta.Event{
				{
					Type: workloadmeta.EventTypeSet,
					Entity: &workloadmeta.ContainerImageMetadata{
						EntityID: workloadmeta.EntityID{
							Kind: workloadmeta.KindContainerImageMetadata,
							ID:   "sha256:ff5c1c9a1d939df9ef782c329eb88db50f3c5a80e7c9f90a30e549da6000adb6",
						},
						RepoTags: []string{
							"artifactory.local:443/team/service:2.54.3",
						},
						RepoDigests: []string{
							"artifactory.local:443/team/service@sha256:ff5c1c9a1d939df9ef782c329eb88db50f3c5a80e7c9f90a30e549da6000adb6",
						},
						SizeBytes:    42,
						OS:           "linux",
						OSVersion:    "1",
						Architecture: "amd64",
					},
				},
			},
			expectedImages: []*model.ContainerImage{
				{
					Id: "artifactory.local:443/team/service@sha256:ff5c1c9a1d939df9ef782c329eb88db50f3c5a80e7c9f90a30e549da6000adb6",
					DdTags: []string{
						"image_id:artifactory.local:443/team/service@sha256:ff5c1c9a1d939df9ef782c329eb88db50f3c5a80e7c9f90a30e549da6000adb6",
						"image_name:artifactory.local:443/team/service",
						"short_image:service",
						"image_tag:2.54.3",
					},
					Name:      "artifactory.local:443/team/service",
					Registry:  "artifactory.local:443",
					ShortName: "service",
					RepoTags: []string{
						"2.54.3",
					},
					Digest:      "sha256:ff5c1c9a1d939df9ef782c329eb88db50f3c5a80e7c9f90a30e549da6000adb6",
					Size:        42,
					RepoDigests: []string{"artifactory.local:443/team/service@sha256:ff5c1c9a1d939df9ef782c329eb88db50f3c5a80e7c9f90a30e549da6000adb6"},
					Os: &model.ContainerImage_OperatingSystem{
						Name:         "linux",
						Version:      "1",
						Architecture: "amd64",
					},
				},
			},
		},
		{
			// A registry host with a port followed by a single path component
			// (e.g. `localhost:5000/service`) is still a registry, even though the
			// repo name only has two slash-separated components.
			name: "registry with port and single path component",
			inputEvents: []workloadmeta.Event{
				{
					Type: workloadmeta.EventTypeSet,
					Entity: &workloadmeta.ContainerImageMetadata{
						EntityID: workloadmeta.EntityID{
							Kind: workloadmeta.KindContainerImageMetadata,
							ID:   "sha256:ff5c1c9a1d939df9ef782c329eb88db50f3c5a80e7c9f90a30e549da6000adb6",
						},
						RepoTags: []string{
							"localhost:5000/service:1",
						},
						RepoDigests: []string{
							"localhost:5000/service@sha256:ff5c1c9a1d939df9ef782c329eb88db50f3c5a80e7c9f90a30e549da6000adb6",
						},
						SizeBytes:    42,
						OS:           "linux",
						OSVersion:    "1",
						Architecture: "amd64",
					},
				},
			},
			expectedImages: []*model.ContainerImage{
				{
					Id: "localhost:5000/service@sha256:ff5c1c9a1d939df9ef782c329eb88db50f3c5a80e7c9f90a30e549da6000adb6",
					DdTags: []string{
						"image_id:localhost:5000/service@sha256:ff5c1c9a1d939df9ef782c329eb88db50f3c5a80e7c9f90a30e549da6000adb6",
						"image_name:localhost:5000/service",
						"short_image:service",
						"image_tag:1",
					},
					Name:      "localhost:5000/service",
					Registry:  "localhost:5000",
					ShortName: "service",
					RepoTags: []string{
						"1",
					},
					Digest:      "sha256:ff5c1c9a1d939df9ef782c329eb88db50f3c5a80e7c9f90a30e549da6000adb6",
					Size:        42,
					RepoDigests: []string{"localhost:5000/service@sha256:ff5c1c9a1d939df9ef782c329eb88db50f3c5a80e7c9f90a30e549da6000adb6"},
					Os: &model.ContainerImage_OperatingSystem{
						Name:         "linux",
						Version:      "1",
						Architecture: "amd64",
					},
				},
			},
		},
		{
			// In containerd some images are created without a repo digest, and it's
			// also possible to remove repo digests manually. To test that scenario, in
			// this test, we define an image with 2 repo tags: one for the gcr.io
			// registry and another for the public.ecr.aws registry, but there's only
			// one repo digest.
			// We expect to send 2 events, one for each registry.
			name: "repo tag with no matching repo digest",
			inputEvents: []workloadmeta.Event{
				{
					Type: workloadmeta.EventTypeSet,
					Entity: &workloadmeta.ContainerImageMetadata{
						EntityID: workloadmeta.EntityID{
							Kind: workloadmeta.KindContainerImageMetadata,
							ID:   "sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						},
						RepoTags: []string{
							"gcr.io/datadoghq/agent:7-rc",
							"public.ecr.aws/datadog/agent:7-rc",
						},
						RepoDigests: []string{
							// Notice that there's a repo tag for gcr.io, but no repo digest.
							"public.ecr.aws/datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
						},
						SizeBytes:    42,
						OS:           "DOS",
						OSVersion:    "6.22",
						Architecture: "80486DX",
						Created:      time.Unix(1000, 1001),
						Layers: []workloadmeta.ContainerImageLayer{
							{
								MediaType: "media",
								DiffID:    "digest_layer_1",
								SizeBytes: 43,
								URLs:      []string{"url"},
								History: &v1.History{
									Created: pointer.Ptr(time.Unix(42, 43)),
								},
							},
							{
								MediaType: "media",
								DiffID:    "digest_layer_2",
								URLs:      []string{"url"},
								SizeBytes: 44,
								History: &v1.History{
									Created: pointer.Ptr(time.Unix(43, 44)),
								},
							},
						},
					},
				},
			},
			expectedImages: []*model.ContainerImage{
				{
					Id: "public.ecr.aws/datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:public.ecr.aws/datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:public.ecr.aws/datadog/agent",
						"short_image:agent",
						"image_tag:7-rc",
					},
					Name:      "public.ecr.aws/datadog/agent",
					Registry:  "public.ecr.aws",
					ShortName: "agent",
					RepoTags: []string{
						"7-rc",
					},
					Digest:      "sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					Size:        42,
					RepoDigests: []string{"public.ecr.aws/datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409"},
					Os: &model.ContainerImage_OperatingSystem{
						Name:         "DOS",
						Version:      "6.22",
						Architecture: "80486DX",
					},
					Layers: []*model.ContainerImage_ContainerImageLayer{
						{
							Urls:      []string{"url"},
							MediaType: "media",
							Digest:    "digest_layer_1",
							Size:      43,
							History: &model.ContainerImage_ContainerImageLayer_History{
								Created: &timestamp.Timestamp{
									Seconds: 42,
									Nanos:   43,
								},
							},
						},
						{
							Urls:      []string{"url"},
							MediaType: "media",
							Digest:    "digest_layer_2",
							Size:      44,
							History: &model.ContainerImage_ContainerImageLayer_History{
								Created: &timestamp.Timestamp{
									Seconds: 43,
									Nanos:   44,
								},
							},
						},
					},
					BuiltAt: &timestamp.Timestamp{
						Seconds: 1000,
						Nanos:   1001,
					},
				},
				{
					Id: "gcr.io/datadoghq/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:gcr.io/datadoghq/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:gcr.io/datadoghq/agent",
						"short_image:agent",
						"image_tag:7-rc",
					},
					Name:      "gcr.io/datadoghq/agent",
					Registry:  "gcr.io",
					ShortName: "agent",
					RepoTags: []string{
						"7-rc",
					},
					Digest:      "sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					Size:        42,
					RepoDigests: []string{},
					Os: &model.ContainerImage_OperatingSystem{
						Name:         "DOS",
						Version:      "6.22",
						Architecture: "80486DX",
					},
					Layers: []*model.ContainerImage_ContainerImageLayer{
						{
							Urls:      []string{"url"},
							MediaType: "media",
							Digest:    "digest_layer_1",
							Size:      43,
							History: &model.ContainerImage_ContainerImageLayer_History{
								Created: &timestamp.Timestamp{
									Seconds: 42,
									Nanos:   43,
								},
							},
						},
						{
							Urls:      []string{"url"},
							MediaType: "media",
							Digest:    "digest_layer_2",
							Size:      44,
							History: &model.ContainerImage_ContainerImageLayer_History{
								Created: &timestamp.Timestamp{
									Seconds: 43,
									Nanos:   44,
								},
							},
						},
					},
					BuiltAt: &timestamp.Timestamp{
						Seconds: 1000,
						Nanos:   1001,
					},
				},
			},
		},
		{
			// Tools built on go-containerregistry record an unset created as the
			// zero time, as on the base layers of the Kubernetes control plane
			// images.
			name: "layer created at the zero time",
			inputEvents: []workloadmeta.Event{
				{
					Type: workloadmeta.EventTypeSet,
					Entity: &workloadmeta.ContainerImageMetadata{
						EntityID: workloadmeta.EntityID{
							Kind: workloadmeta.KindContainerImageMetadata,
							ID:   "sha256:c3994bc6961024917ec0aeee02e62828108c21a52d87648e30f3080d9cbadc97",
						},
						RepoDigests: []string{
							"registry.k8s.io/kube-apiserver@sha256:b9d7c117f8ac52bed4b13aeed973dc5198f9d93a926e6fe9e0b384f155baa902",
						},
						OS:           "linux",
						Architecture: "amd64",
						Layers: []workloadmeta.ContainerImageLayer{
							{
								DiffID:  "sha256:f464af4b9b251ebe8a7c2f186aff656f0892f6cb159837a6ce8fd63842e83e35",
								History: &v1.History{Created: &time.Time{}},
							},
						},
					},
				},
			},
			expectedImages: []*model.ContainerImage{
				{
					Id: "registry.k8s.io/kube-apiserver@sha256:c3994bc6961024917ec0aeee02e62828108c21a52d87648e30f3080d9cbadc97",
					DdTags: []string{
						"image_id:registry.k8s.io/kube-apiserver@sha256:c3994bc6961024917ec0aeee02e62828108c21a52d87648e30f3080d9cbadc97",
						"image_name:registry.k8s.io/kube-apiserver",
						"short_image:kube-apiserver",
					},
					Name:        "registry.k8s.io/kube-apiserver",
					Registry:    "registry.k8s.io",
					ShortName:   "kube-apiserver",
					Digest:      "sha256:c3994bc6961024917ec0aeee02e62828108c21a52d87648e30f3080d9cbadc97",
					RepoDigests: []string{"registry.k8s.io/kube-apiserver@sha256:b9d7c117f8ac52bed4b13aeed973dc5198f9d93a926e6fe9e0b384f155baa902"},
					Os: &model.ContainerImage_OperatingSystem{
						Name:         "linux",
						Architecture: "amd64",
					},
					Layers: []*model.ContainerImage_ContainerImageLayer{
						{
							Digest:  "sha256:f464af4b9b251ebe8a7c2f186aff656f0892f6cb159837a6ce8fd63842e83e35",
							History: &model.ContainerImage_ContainerImageLayer_History{},
						},
					},
				},
			},
		},
	}

	// Resolve the hostname outside of the bubble, from the configuration so that
	// no provider is probed: the other providers start goroutines that never stop.
	pkgconfigmock.New(t).SetInTest("hostname", "test-hostname")
	_, _ = hostname.Get(t.Context())

	// Create the demultiplexer outside of the bubble too. Its aggregator registers
	// with the process-wide health catalog, whose first registration creates the
	// catalog's channel and goroutine. Created in a bubble, they would outlive it
	// once the fake tagger's workloadmeta registers as well, and workloadmeta,
	// running outside the bubble, would then close that channel: a fatal error.
	demux := mocksender.CreateDefaultDemultiplexer(t)

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sender := mocksender.NewMockSenderWithSenderManager("", demux)
				sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()

				// Define a max size of 1 for the queue. With a size > 1, it's difficult to
				// control the number of events sent on each call.
				p := newProcessor(sender, 1, 50*time.Millisecond, fakeTagger)

				p.processEvents(workloadmeta.EventBundle{
					Events: test.inputEvents,
					Ch:     make(chan struct{}),
				})

				p.stop()

				// The queue is processing the events in a different goroutine.
				// Wait for it to be done with them.
				synctest.Wait()
				sender.AssertNumberOfCalls(t, "EventPlatformEvent", len(test.expectedImages))

				hname, _ := hostname.Get(t.Context())
				for _, expectedImage := range test.expectedImages {
					encoded, err := proto.Marshal(&model.ContainerImagePayload{
						Version: "v1",
						Host:    hname,
						Source:  &sourceAgent,
						Images:  []*model.ContainerImage{expectedImage},
					})
					assert.Nil(t, err)
					sender.AssertEventPlatformEvent(t, encoded, eventplatform.EventTypeContainerImages)
				}
			})
		})
	}
}
