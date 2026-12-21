// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2022-present Datadog, Inc.

//go:build trivy || windows

package sbom

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CycloneDX/cyclonedx-go"
	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	model "github.com/DataDog/agent-payload/v5/sbom"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/fx"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/DataDog/datadog-agent/comp/core"
	configcomp "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/flare/helpers"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	workloadfilterfxmock "github.com/DataDog/datadog-agent/comp/core/workloadfilter/fx-mock"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/sbomutil"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	pkgconfigmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/collectors/host"
	sbomscanner "github.com/DataDog/datadog-agent/pkg/sbom/scanner"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

func TestProcessEvents(t *testing.T) {
	ensureBubbleGlobals(t) // also fixes the hostname used below and by the processors
	hname, _ := hostname.Get(t.Context())
	sbomGenerationTime := time.Now()

	tests := []struct {
		name          string
		inputEvents   []workloadmeta.Event
		expectedSBOMs []*model.SBOMEntity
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
						SBOM: mustCompressSBOM(t, &workloadmeta.SBOM{
							CycloneDXBOM: &cyclonedx_v1_4.Bom{
								SpecVersion: cyclonedx.SpecVersion1_4.String(),
								Version:     pointer.Ptr(int32(42)),
								Components: []*cyclonedx_v1_4.Component{
									{
										Name: "Foo",
									},
									{
										Name: "Bar",
									},
									{
										Name: "Baz",
									},
								},
							},
							GenerationTime:     sbomGenerationTime,
							GenerationDuration: 10 * time.Second,
							Status:             workloadmeta.Success,
						}),
					},
				},
			},
			expectedSBOMs: []*model.SBOMEntity{
				{
					Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS,
					Id:   "datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:datadog/agent",
						"short_image:agent",
						"image_tag:7-rc",
						"image_tag:7.41.1-rc.1",
					},
					RepoTags: []string{
						"7-rc",
						"7.41.1-rc.1",
					},
					RepoDigests: []string{
						"datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
					},
					InUse:              false,
					GeneratedAt:        timestamppb.New(sbomGenerationTime),
					GenerationDuration: durationpb.New(10 * time.Second),
					Sbom: &model.SBOMEntity_Cyclonedx{
						Cyclonedx: &cyclonedx_v1_4.Bom{
							SpecVersion: "1.4",
							Version:     pointer.Ptr(int32(42)),
							Components: []*cyclonedx_v1_4.Component{
								{
									Name: "Foo",
								},
								{
									Name: "Bar",
								},
								{
									Name: "Baz",
								},
							},
						},
					},
					Status: model.SBOMStatus_SUCCESS,
				},
				{
					Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS,
					Id:   "gcr.io/datadoghq/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:gcr.io/datadoghq/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:gcr.io/datadoghq/agent",
						"short_image:agent",
						"image_tag:7-rc",
						"image_tag:7.41.1-rc.1",
					},
					RepoTags: []string{
						"7-rc",
						"7.41.1-rc.1",
					},
					RepoDigests: []string{
						"gcr.io/datadoghq/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
					},
					InUse:              false,
					GeneratedAt:        timestamppb.New(sbomGenerationTime),
					GenerationDuration: durationpb.New(10 * time.Second),
					Sbom: &model.SBOMEntity_Cyclonedx{
						Cyclonedx: &cyclonedx_v1_4.Bom{
							SpecVersion: "1.4",
							Version:     pointer.Ptr(int32(42)),
							Components: []*cyclonedx_v1_4.Component{
								{
									Name: "Foo",
								},
								{
									Name: "Bar",
								},
								{
									Name: "Baz",
								},
							},
						},
					},
					Status: model.SBOMStatus_SUCCESS,
				},
				{
					Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS,
					Id:   "public.ecr.aws/datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:public.ecr.aws/datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:public.ecr.aws/datadog/agent",
						"short_image:agent",
						"image_tag:7-rc",
						"image_tag:7.41.1-rc.1",
					},
					RepoTags: []string{
						"7-rc",
						"7.41.1-rc.1",
					},
					RepoDigests: []string{
						"public.ecr.aws/datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
					},
					InUse:              false,
					GeneratedAt:        timestamppb.New(sbomGenerationTime),
					GenerationDuration: durationpb.New(10 * time.Second),
					Sbom: &model.SBOMEntity_Cyclonedx{
						Cyclonedx: &cyclonedx_v1_4.Bom{
							SpecVersion: "1.4",
							Version:     pointer.Ptr(int32(42)),
							Components: []*cyclonedx_v1_4.Component{
								{
									Name: "Foo",
								},
								{
									Name: "Bar",
								},
								{
									Name: "Baz",
								},
							},
						},
					},
					Status: model.SBOMStatus_SUCCESS,
				},
			},
		},
		{
			// In containerd some images are created without a repo digest, and it's
			// also possible to remove repo digests manually. To test that scenario, in
			// this test, we define an image with 2 repo tags: one for the gcr.io
			// registry and another for the public.ecr.aws registry, but there's only
			// one repo digest.
			// We expect to send only one event as the backend-end will drop
			// sbom without any repo digest anyhow.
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
						SBOM: mustCompressSBOM(t, &workloadmeta.SBOM{
							CycloneDXBOM: &cyclonedx_v1_4.Bom{
								SpecVersion: cyclonedx.SpecVersion1_4.String(),
								Version:     pointer.Ptr(int32(42)),
								Components: []*cyclonedx_v1_4.Component{
									{
										Name: "Foo",
									},
									{
										Name: "Bar",
									},
									{
										Name: "Baz",
									},
								},
							},
							GenerationTime:     sbomGenerationTime,
							GenerationDuration: 10 * time.Second,
							Status:             workloadmeta.Success,
						}),
					},
				},
			},
			expectedSBOMs: []*model.SBOMEntity{
				{
					Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS,
					Id:   "public.ecr.aws/datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:public.ecr.aws/datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:public.ecr.aws/datadog/agent",
						"short_image:agent",
						"image_tag:7-rc",
					},
					RepoTags: []string{
						"7-rc",
					},
					RepoDigests: []string{
						"public.ecr.aws/datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
					},
					InUse:              false,
					GeneratedAt:        timestamppb.New(sbomGenerationTime),
					GenerationDuration: durationpb.New(10 * time.Second),
					Sbom: &model.SBOMEntity_Cyclonedx{
						Cyclonedx: &cyclonedx_v1_4.Bom{
							SpecVersion: "1.4",
							Version:     pointer.Ptr(int32(42)),
							Components: []*cyclonedx_v1_4.Component{
								{
									Name: "Foo",
								},
								{
									Name: "Bar",
								},
								{
									Name: "Baz",
								},
							},
						},
					},
					Status: model.SBOMStatus_SUCCESS,
				},
			},
		},
		{
			name: "no repo digest",
			inputEvents: []workloadmeta.Event{
				{
					Type: workloadmeta.EventTypeSet,
					Entity: &workloadmeta.ContainerImageMetadata{
						EntityID: workloadmeta.EntityID{
							Kind: workloadmeta.KindContainerImageMetadata,
							ID:   "sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						},
						EntityMeta: workloadmeta.EntityMeta{
							Name: "my-image:latest",
						},
						RepoTags: []string{
							"my-image:latest",
						},
						SBOM: mustCompressSBOM(t, &workloadmeta.SBOM{
							CycloneDXBOM: &cyclonedx_v1_4.Bom{
								SpecVersion: cyclonedx.SpecVersion1_4.String(),
								Version:     pointer.Ptr(int32(42)),
								Components: []*cyclonedx_v1_4.Component{
									{
										Name: "Foo",
									},
									{
										Name: "Bar",
									},
									{
										Name: "Baz",
									},
								},
							},
							GenerationTime:     sbomGenerationTime,
							GenerationDuration: 10 * time.Second,
							Status:             workloadmeta.Success,
						}),
					},
				},
			},
			expectedSBOMs: []*model.SBOMEntity{
				{
					Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS,
					Id:   "my-image@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:my-image@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:my-image",
						"short_image:my-image",
						"image_tag:latest",
					},
					RepoTags: []string{
						"latest",
					},
					InUse:              false,
					GeneratedAt:        timestamppb.New(sbomGenerationTime),
					GenerationDuration: durationpb.New(10 * time.Second),
					Sbom: &model.SBOMEntity_Cyclonedx{
						Cyclonedx: &cyclonedx_v1_4.Bom{
							SpecVersion: "1.4",
							Version:     pointer.Ptr(int32(42)),
							Components: []*cyclonedx_v1_4.Component{
								{
									Name: "Foo",
								},
								{
									Name: "Bar",
								},
								{
									Name: "Baz",
								},
							},
						},
					},
					Status: model.SBOMStatus_SUCCESS,
				},
			},
		},
		{
			name: "Validate InUse flag",
			inputEvents: []workloadmeta.Event{
				{
					Type: workloadmeta.EventTypeSet,
					Entity: &workloadmeta.ContainerImageMetadata{
						EntityID: workloadmeta.EntityID{
							Kind: workloadmeta.KindContainerImageMetadata,
							ID:   "sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						},
						RepoTags:    []string{"datadog/agent:7-rc"},
						RepoDigests: []string{"datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409"},
						SBOM: mustCompressSBOM(t, &workloadmeta.SBOM{
							CycloneDXBOM: &cyclonedx_v1_4.Bom{
								SpecVersion: cyclonedx.SpecVersion1_4.String(),
								Version:     pointer.Ptr(int32(42)),
							},
							GenerationTime:     sbomGenerationTime,
							GenerationDuration: 10 * time.Second,
							Status:             workloadmeta.Success,
						}),
					},
				},
				{
					Type: workloadmeta.EventTypeSet,
					Entity: &workloadmeta.Container{
						EntityID: workloadmeta.EntityID{
							Kind: workloadmeta.KindContainer,
							ID:   "fb9843d6f3e4d9506b08f5ddada74262b7ebf1cf60edb49c71d6c856fd43b75a",
						},
						Image: workloadmeta.ContainerImage{
							ID: "datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
						},
						State: workloadmeta.ContainerState{
							Running: true,
						},
					},
				},
			},
			// A single SBOM is emitted: the store already knows about the
			// running container when the image event is processed.
			expectedSBOMs: []*model.SBOMEntity{
				{
					Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS,
					Id:   "datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:datadog/agent",
						"short_image:agent",
						"image_tag:7-rc",
					},
					RepoTags: []string{
						"7-rc",
					},
					RepoDigests: []string{
						"datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
					},
					InUse:              true,
					GeneratedAt:        timestamppb.New(sbomGenerationTime),
					GenerationDuration: durationpb.New(10 * time.Second),
					Sbom: &model.SBOMEntity_Cyclonedx{
						Cyclonedx: &cyclonedx_v1_4.Bom{
							SpecVersion: "1.4",
							Version:     pointer.Ptr(int32(42)),
						},
					},
					Status: model.SBOMStatus_SUCCESS,
				},
			},
		},
		{
			name: "pending case",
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
						SBOM: mustCompressSBOM(t, &workloadmeta.SBOM{
							Status: workloadmeta.Pending,
						}),
					},
				},
			},
			expectedSBOMs: []*model.SBOMEntity{
				{
					Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS,
					Id:   "datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:datadog/agent",
						"short_image:agent",
						"image_tag:7-rc",
						"image_tag:7.41.1-rc.1",
					},
					RepoTags: []string{
						"7-rc",
						"7.41.1-rc.1",
					},
					RepoDigests: []string{
						"datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
					},
					InUse:  false,
					Status: model.SBOMStatus_PENDING,
				},
				{
					Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS,
					Id:   "gcr.io/datadoghq/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:gcr.io/datadoghq/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:gcr.io/datadoghq/agent",
						"short_image:agent",
						"image_tag:7-rc",
						"image_tag:7.41.1-rc.1",
					},
					RepoTags: []string{
						"7-rc",
						"7.41.1-rc.1",
					},
					RepoDigests: []string{
						"gcr.io/datadoghq/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
					},
					InUse:  false,
					Status: model.SBOMStatus_PENDING,
				},
				{
					Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS,
					Id:   "public.ecr.aws/datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:public.ecr.aws/datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:public.ecr.aws/datadog/agent",
						"short_image:agent",
						"image_tag:7-rc",
						"image_tag:7.41.1-rc.1",
					},
					RepoTags: []string{
						"7-rc",
						"7.41.1-rc.1",
					},
					RepoDigests: []string{
						"public.ecr.aws/datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
					},
					InUse:  false,
					Status: model.SBOMStatus_PENDING,
				},
			},
		},
		{
			name: "error case",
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
						SBOM: mustCompressSBOM(t, &workloadmeta.SBOM{
							Status: workloadmeta.Failed,
							Error:  "error",
						}),
					},
				},
			},
			expectedSBOMs: []*model.SBOMEntity{
				{
					Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS,
					Id:   "datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:datadog/agent",
						"short_image:agent",
						"image_tag:7-rc",
						"image_tag:7.41.1-rc.1",
					},
					RepoTags: []string{
						"7-rc",
						"7.41.1-rc.1",
					},
					RepoDigests: []string{
						"datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
					},
					InUse: false,
					Sbom: &model.SBOMEntity_Error{
						Error: "error",
					},
					Status: model.SBOMStatus_FAILED,
				},
				{
					Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS,
					Id:   "gcr.io/datadoghq/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:gcr.io/datadoghq/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:gcr.io/datadoghq/agent",
						"short_image:agent",
						"image_tag:7-rc",
						"image_tag:7.41.1-rc.1",
					},
					RepoTags: []string{
						"7-rc",
						"7.41.1-rc.1",
					},
					RepoDigests: []string{
						"gcr.io/datadoghq/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
					},
					InUse: false,
					Sbom: &model.SBOMEntity_Error{
						Error: "error",
					},
					Status: model.SBOMStatus_FAILED,
				},
				{
					Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS,
					Id:   "public.ecr.aws/datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
					DdTags: []string{
						"image_id:public.ecr.aws/datadog/agent@sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
						"image_name:public.ecr.aws/datadog/agent",
						"short_image:agent",
						"image_tag:7-rc",
						"image_tag:7.41.1-rc.1",
					},
					RepoTags: []string{
						"7-rc",
						"7.41.1-rc.1",
					},
					RepoDigests: []string{
						"public.ecr.aws/datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
					},
					InUse: false,
					Sbom: &model.SBOMEntity_Error{
						Error: "error",
					},
					Status: model.SBOMStatus_FAILED,
				},
			},
		},
	}

	cfg := configcomp.NewMockWithOverrides(t, map[string]interface{}{
		"sbom.container_image.enabled":                  true,
		"sbom.container_image.allow_missing_repodigest": true,
	})

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ensureBubbleGlobals(t)
			synctest.Test(t, func(t *testing.T) {
				workloadmetaStore := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
					fx.Provide(func() log.Component { return logmock.New(t) }),
					fx.Provide(func() configcomp.Component { return configcomp.NewMock(t) }),
					fx.Supply(context.Background()),
					workloadmetafxmock.MockModule(workloadmeta.NewParams()),
				))

				sender := mocksender.NewMockSender(t, "")
				sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()

				fakeTagger := taggerfxmock.SetupFakeTagger(t)
				mockFilterStore := workloadfilterfxmock.SetupMockFilter(t)

				// Define a max size of 1 for the queue. With a size > 1, it's difficult to
				// control the number of events sent on each call.
				p, err := newProcessor(workloadmetaStore, mockFilterStore, sender, fakeTagger, cfg, 1, 50*time.Millisecond, time.Second)
				if err != nil {
					t.Fatal(err)
				}

				for _, ev := range test.inputEvents {
					switch ev.Type {
					case workloadmeta.EventTypeSet:
						workloadmetaStore.Set(ev.Entity)
					case workloadmeta.EventTypeUnset:
						workloadmetaStore.Unset(ev.Entity)
					}
				}

				p.processContainerImagesEvents(workloadmeta.EventBundle{
					Events: test.inputEvents,
					Ch:     make(chan struct{}),
				})

				p.stop()

				// The queue is processing the events in a different goroutine.
				// Wait for it to be done with them.
				synctest.Wait()
				sender.AssertNumberOfCalls(t, "EventPlatformEvent", len(test.expectedSBOMs))

				envVarEnv := cfg.GetString("env")

				for _, expectedSBOM := range test.expectedSBOMs {
					encoded, err := proto.Marshal(&model.SBOMPayload{
						Version:  1,
						Host:     hname,
						Source:   &sourceAgent,
						Entities: []*model.SBOMEntity{expectedSBOM},
						DdEnv:    &envVarEnv,
					})
					assert.Nil(t, err)
					sender.AssertEventPlatformEvent(t, encoded, eventplatform.EventTypeContainerSBOM)
				}
			})
		})
	}
}

// TestInUseFlagAccuracy covers scenarios that previously caused incorrect inUse values:
//  1. Same bundle: a container removal and an image SBOM update arrive together.
//     The SBOM should be emitted with inUse=false because the container was removed.
//  2. Container stopped (not yet removed): a container transitions to Running=false and
//     then a new SBOM update arrives. The SBOM should reflect inUse=false.
//  3. Containerd-style image ID: ctr.Image.ID is the raw image config digest rather than
//     a repo digest. The image should still be reported as inUse=true when a container runs it.
//  4. Image ID changing shape: a container is first described by the runtime alone, which
//     names its image by config digest, then also by the kubelet, which names it by repo
//     digest. Both spellings must stop being in use when the container stops.
//  5. Missed event: the container disappears from the store without the check being told.
//     The next SBOM must still report inUse=false.
//  6. Periodic refresh reporting inUse=false: a container starting the image again must
//     be reported, rather than taken for one that changes nothing.
func TestInUseFlagAccuracy(t *testing.T) {
	const (
		imageID     = "sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd"
		repoDigest  = "datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409"
		containerID = "fb9843d6f3e4d9506b08f5ddada74262b7ebf1cf60edb49c71d6c856fd43b75a"
	)
	sbomTime := time.Now()

	// The SBOM version tells the payloads emitted for the initial image apart
	// from those emitted after it is rescanned, so that an assertion on the
	// second cannot be satisfied by the first.
	imageWithSBOMVersion := func(version int32) *workloadmeta.ContainerImageMetadata {
		return &workloadmeta.ContainerImageMetadata{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindContainerImageMetadata,
				ID:   imageID,
			},
			RepoTags:    []string{"datadog/agent:7-rc"},
			RepoDigests: []string{repoDigest},
			SBOM: mustCompressSBOM(t, &workloadmeta.SBOM{
				CycloneDXBOM: &cyclonedx_v1_4.Bom{
					SpecVersion: cyclonedx.SpecVersion1_4.String(),
					Version:     pointer.Ptr(version),
				},
				GenerationTime:     sbomTime,
				GenerationDuration: time.Second,
				Status:             workloadmeta.Success,
			}),
		}
	}

	imageEntity := imageWithSBOMVersion(1)
	rescannedImageEntity := imageWithSBOMVersion(2)

	runningContainer := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
		Image:    workloadmeta.ContainerImage{ID: repoDigest},
		State:    workloadmeta.ContainerState{Running: true},
	}
	stoppedContainer := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
		Image:    workloadmeta.ContainerImage{ID: repoDigest},
		State:    workloadmeta.ContainerState{Running: false},
	}

	makeExpectedSBOM := func(inUse bool, version int32) *model.SBOMEntity {
		return &model.SBOMEntity{
			Type:               model.SBOMSourceType_CONTAINER_IMAGE_LAYERS,
			Id:                 "datadog/agent@" + imageID,
			DdTags:             []string{"image_id:datadog/agent@" + imageID, "image_name:datadog/agent", "short_image:agent", "image_tag:7-rc"},
			RepoTags:           []string{"7-rc"},
			RepoDigests:        []string{repoDigest},
			InUse:              inUse,
			GeneratedAt:        timestamppb.New(sbomTime),
			GenerationDuration: durationpb.New(time.Second),
			Sbom: &model.SBOMEntity_Cyclonedx{Cyclonedx: &cyclonedx_v1_4.Bom{
				SpecVersion: "1.4",
				Version:     pointer.Ptr(version),
			}},
			Status: model.SBOMStatus_SUCCESS,
		}
	}

	cfg := configcomp.NewMockWithOverrides(t, map[string]interface{}{
		"sbom.container_image.enabled":                  true,
		"sbom.container_image.allow_missing_repodigest": true,
	})

	assertSBOMSent := func(t *testing.T, sender *mocksender.MockSender, entity *model.SBOMEntity) {
		t.Helper()

		hname, _ := hostname.Get(t.Context())
		envVarEnv := cfg.GetString("env")
		encoded, err := proto.Marshal(&model.SBOMPayload{
			Version:  1,
			Host:     hname,
			Source:   &sourceAgent,
			Entities: []*model.SBOMEntity{entity},
			DdEnv:    &envVarEnv,
		})
		assert.Nil(t, err)
		sender.AssertEventPlatformEvent(t, encoded, eventplatform.EventTypeContainerSBOM)
	}

	if sbomscanner.GetGlobalScanner() == nil {
		wmeta := fxutil.Test[option.Option[workloadmeta.Component]](t, fx.Options(
			core.MockBundle(),
			workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		))
		_, err := sbomscanner.CreateGlobalScanner(cfg, wmeta)
		assert.NoError(t, err)
	}

	makeBundle := func(events ...workloadmeta.Event) workloadmeta.EventBundle {
		return workloadmeta.EventBundle{Events: events, Ch: make(chan struct{})}
	}

	newTestSetup := func(t *testing.T) (*processor, *mocksender.MockSender, *atomic.Int32, workloadmetamock.Mock) {
		t.Helper()
		store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
			fx.Provide(func() log.Component { return logmock.New(t) }),
			fx.Provide(func() configcomp.Component { return configcomp.NewMock(t) }),
			fx.Supply(context.Background()),
			workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		))
		counter := atomic.NewInt32(0)
		sender := mocksender.NewMockSender(t, "")
		sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return().Run(func(_ mock.Arguments) {
			counter.Inc()
		})
		fakeTagger := taggerfxmock.SetupFakeTagger(t)
		mockFilterStore := workloadfilterfxmock.SetupMockFilter(t)
		// Queue size 1 so each entity becomes its own event, matching the assertion style.
		p, err := newProcessor(store, mockFilterStore, sender, fakeTagger, cfg, 1, 50*time.Millisecond, time.Second)
		require.NoError(t, err)
		return p, sender, counter, store
	}

	// Test 1: container removal and image SBOM update in the same bundle
	t.Run("container removed in the same bundle as the image SBOM", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, sender, counter, store := newTestSetup(t)

			// Establish initial state: running container.
			store.Set(imageEntity)
			store.Set(runningContainer)
			p.processContainerImagesEvents(makeBundle(
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: imageEntity},
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: runningContainer},
			))
			// Wait for the single SBOM from the setup phase (inUse=true).
			synctest.Wait()
			assert.EqualValues(t, 1, counter.Load())
			counter.Store(0)

			// The container is removed AND a fresh SBOM arrives in the same bundle.
			// The order the two events are handled in must not matter: the store
			// has already dropped the container by the time the bundle arrives.
			store.Unset(runningContainer)
			store.Set(rescannedImageEntity)
			p.processContainerImagesEvents(makeBundle(
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: rescannedImageEntity},
				workloadmeta.Event{Type: workloadmeta.EventTypeUnset, Entity: runningContainer},
			))
			p.stop()

			synctest.Wait()
			assert.EqualValues(t, 1, counter.Load())

			assertSBOMSent(t, sender, makeExpectedSBOM(false, 2))
		})
	})

	// Test 2: container transitions stopped then image SBOM updates
	t.Run("stopped container does not keep inUse=true", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, sender, counter, store := newTestSetup(t)

			// Step 1: image + running container → one SBOM with inUse=true.
			store.Set(imageEntity)
			store.Set(runningContainer)
			p.processContainerImagesEvents(makeBundle(
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: imageEntity},
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: runningContainer},
			))
			synctest.Wait()
			assert.EqualValues(t, 1, counter.Load())
			counter.Store(0)

			// Step 2: container stops (Running=false) and a new image SBOM arrives.
			// The stopped container must no longer count as a user of the image.
			store.Set(stoppedContainer)
			store.Set(rescannedImageEntity)
			p.processContainerImagesEvents(makeBundle(
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: stoppedContainer},
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: rescannedImageEntity},
			))
			p.stop()

			synctest.Wait()
			assert.EqualValues(t, 1, counter.Load())

			assertSBOMSent(t, sender, makeExpectedSBOM(false, 2))
		})
	})

	// Test 3: containerd-style image ID (raw sha256, not repo digest)
	t.Run("container names its image by config digest", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, sender, counter, store := newTestSetup(t)

			// Container uses the raw image config digest as its Image.ID (containerd style).
			containerdContainer := &workloadmeta.Container{
				EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
				Image:    workloadmeta.ContainerImage{ID: imageID}, // raw sha256, not repo digest
				State:    workloadmeta.ContainerState{Running: true},
			}

			store.Set(imageEntity)
			store.Set(containerdContainer)
			p.processContainerImagesEvents(makeBundle(
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: imageEntity},
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: containerdContainer},
			))
			p.stop()

			// The image is matched by its ID rather than by a repo digest.
			synctest.Wait()
			assert.EqualValues(t, 1, counter.Load())

			assertSBOMSent(t, sender, makeExpectedSBOM(true, 1))
		})
	})

	// Test 4: on Kubernetes the merged container entity names its image by
	// config digest while the runtime is its only source, then by repo digest
	// once the kubelet describes it too. A check tracking container events
	// registers the container under both spellings but only ever removes it
	// from the last one, leaving the image in use forever.
	t.Run("image ID changing shape does not leave the image in use", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, sender, counter, store := newTestSetup(t)

			// The runtime is the only source: Image.ID is the config digest.
			runtimeOnly := &workloadmeta.Container{
				EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
				Image:    workloadmeta.ContainerImage{ID: imageID},
				State:    workloadmeta.ContainerState{Running: true},
			}

			store.Set(imageEntity)
			store.Set(runtimeOnly)
			p.processContainerImagesEvents(makeBundle(
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: imageEntity},
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: runtimeOnly},
			))

			// The kubelet describes the container too and wins the merge, so
			// Image.ID becomes the repo digest.
			store.Set(runningContainer)
			p.processContainerImagesEvents(makeBundle(
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: runningContainer},
			))

			synctest.Wait()
			assert.EqualValues(t, 1, counter.Load())
			counter.Store(0)

			// The container goes away and a fresh SBOM arrives for the image.
			store.Unset(runningContainer)
			store.Set(rescannedImageEntity)
			p.processContainerImagesEvents(makeBundle(
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: rescannedImageEntity},
				workloadmeta.Event{Type: workloadmeta.EventTypeUnset, Entity: runningContainer},
			))
			p.stop()

			synctest.Wait()
			assert.EqualValues(t, 1, counter.Load())

			assertSBOMSent(t, sender, makeExpectedSBOM(false, 2))
		})
	})

	// Test 5: workloadmeta drops a whole event bundle when a subscriber is too
	// slow to read it, so the container removal is never delivered. The state
	// of the store is still the truth.
	t.Run("missed container event does not leave the image in use", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, sender, counter, store := newTestSetup(t)

			store.Set(imageEntity)
			store.Set(runningContainer)
			p.processContainerImagesEvents(makeBundle(
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: imageEntity},
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: runningContainer},
			))
			synctest.Wait()
			assert.EqualValues(t, 1, counter.Load())
			counter.Store(0)

			// The container is removed but the event never reaches the check.
			store.Unset(runningContainer)
			store.Set(rescannedImageEntity)
			p.processContainerImagesEvents(makeBundle(
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: rescannedImageEntity},
			))
			p.stop()

			synctest.Wait()
			assert.EqualValues(t, 1, counter.Load())

			assertSBOMSent(t, sender, makeExpectedSBOM(false, 2))
		})
	})

	// Test 6: a periodic refresh emits SBOMs without an event bundle behind it,
	// so it is the only thing that tells the back end an image whose container
	// stop was never delivered is no longer in use. The set of images last
	// reported in use has to follow, or the container that starts the image
	// again looks like one that changes nothing and is never reported.
	t.Run("container starting an image a refresh reported idle is reported", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, sender, counter, store := newTestSetup(t)

			store.Set(imageEntity)
			store.Set(runningContainer)
			p.processContainerImagesEvents(makeBundle(
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: imageEntity},
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: runningContainer},
			))
			synctest.Wait()
			assert.EqualValues(t, 1, counter.Load())
			counter.Store(0)

			// The container goes away and the bundle saying so is dropped, so the
			// refresh is what reports inUse=false. It is rescanned meanwhile, which
			// tells the payloads emitted before and after this point apart.
			store.Unset(runningContainer)
			store.Set(rescannedImageEntity)

			refresher := newBatchRefresher(time.Hour, store, p)
			defer refresher.stop()
			refresher.step()

			synctest.Wait()
			assert.EqualValues(t, 1, counter.Load())
			assertSBOMSent(t, sender, makeExpectedSBOM(false, 2))
			counter.Store(0)

			// A container starts the image again.
			store.Set(runningContainer)
			p.processContainerImagesEvents(makeBundle(
				workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: runningContainer},
			))
			p.stop()

			synctest.Wait()
			assert.EqualValues(t, 1, counter.Load())

			assertSBOMSent(t, sender, makeExpectedSBOM(true, 2))
		})
	})
}

// TestCorruptedSBOM checks that an image whose stored SBOM cannot be
// uncompressed is skipped. Uncompressing returns no SBOM alongside its error,
// so reading the SBOM anyway panicked, and the check runs on a goroutine that
// nothing recovers.
func TestCorruptedSBOM(t *testing.T) {
	imageEntity := &workloadmeta.ContainerImageMetadata{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainerImageMetadata,
			ID:   "sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd",
		},
		RepoTags:    []string{"datadog/agent:7-rc"},
		RepoDigests: []string{"datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409"},
		SBOM: &workloadmeta.CompressedSBOM{
			Bom:    []byte("not a gzip stream"),
			Status: workloadmeta.Success,
		},
	}

	cfg := configcomp.NewMockWithOverrides(t, map[string]interface{}{
		"sbom.container_image.enabled": true,
	})
	if sbomscanner.GetGlobalScanner() == nil {
		wmeta := fxutil.Test[option.Option[workloadmeta.Component]](t, fx.Options(
			core.MockBundle(),
			workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		))
		_, err := sbomscanner.CreateGlobalScanner(cfg, wmeta)
		assert.Nil(t, err)
	}

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() configcomp.Component { return configcomp.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	sender := mocksender.NewMockSender(t, "")
	sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()

	ensureBubbleGlobals(t)
	synctest.Test(t, func(t *testing.T) {
		p, err := newProcessor(store, workloadfilterfxmock.SetupMockFilter(t), sender, taggerfxmock.SetupFakeTagger(t), cfg, 1, 50*time.Millisecond, time.Second)
		require.NoError(t, err)

		store.Set(imageEntity)
		p.processContainerImagesEvents(workloadmeta.EventBundle{
			Events: []workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: imageEntity}},
			Ch:     make(chan struct{}),
		})
		p.stop()

		// Let the queue goroutine process everything, then let the retention
		// time elapse: nothing must have been sent.
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		sender.AssertNumberOfCalls(t, "EventPlatformEvent", 0)
	})
}

func mustCompressSBOM(t *testing.T, sbom *workloadmeta.SBOM) *workloadmeta.CompressedSBOM {
	t.Helper()

	csbom, err := sbomutil.CompressSBOM(sbom)
	assert.Nil(t, err)

	return csbom
}

// hostReport is the report of a host scan: the BOM of the host and the hash of
// the packages it lists.
type hostReport struct {
	id  string
	bom *cyclonedx_v1_4.Bom
}

func (r hostReport) ToCycloneDX() *cyclonedx_v1_4.Bom { return r.bom }

func (r hostReport) ID() string { return r.id }

// newHostScan returns a successful scan, taken at createdAt, of a host holding
// bash.
func newHostScan(createdAt time.Time) sbom.ScanResult {
	return sbom.ScanResult{
		Report: hostReport{
			id: "sha256:packages",
			bom: &cyclonedx_v1_4.Bom{Components: []*cyclonedx_v1_4.Component{{
				Name:    "bash",
				Version: "5.2.26-6.el10",
				Purl:    pointer.Ptr("pkg:rpm/redhat/bash@5.2.26-6.el10"),
			}}},
		},
		CreatedAt: createdAt,
		Duration:  time.Second,
	}
}

// lastSeenRunning returns the LastSeenRunning property of the named component
// of bom, or the empty string.
func lastSeenRunning(bom *cyclonedx_v1_4.Bom, name string) string {
	for _, comp := range bom.GetComponents() {
		if comp.GetName() != name {
			continue
		}
		for _, prop := range comp.GetProperties() {
			if prop.GetName() == sbom.LastAccessProperty {
				return prop.GetValue()
			}
		}
	}
	return ""
}

// TestProcessHostUsage checks that a runtime usage report of the host rides the
// next host scan, which goes out in full, and that heartbeats resume once the
// usage holds still. A heartbeat tells the back end that the SBOM it holds is
// current, and a new report makes that SBOM stale.
func TestProcessHostUsage(t *testing.T) {
	usage := &cyclonedx_v1_4.Bom{Components: []*cyclonedx_v1_4.Component{{
		Name:    "bash",
		Version: "5.2.26-6.el10",
		Properties: []*cyclonedx_v1_4.Property{
			{Name: sbom.LastAccessProperty, Value: pointer.Ptr("1700000000")},
			{Name: sbom.HasSetSuidBitProperty, Value: pointer.Ptr("false")},
			{Name: sbom.RunningAsRootProperty, Value: pointer.Ptr("true")},
		},
	}}}
	scanned := time.Unix(1700000000, 0)

	newHostProcessor := func() *processor {
		return &processor{
			queue:                 make(chan *model.SBOMEntity, 4),
			hostname:              "host",
			hostHeartbeatValidity: time.Hour,
		}
	}

	t.Run("after a scan", func(t *testing.T) {
		p := newHostProcessor()

		p.processHostScanResult(newHostScan(scanned))
		entity := <-p.queue
		require.NotNil(t, entity.GetCyclonedx(), "the first scan goes out in full")
		assert.Empty(t, lastSeenRunning(entity.GetCyclonedx(), "bash"))

		p.processHostUsage(usage)
		assert.Empty(t, p.queue, "a report waits for the next scan")

		p.processHostScanResult(newHostScan(scanned.Add(time.Minute)))
		entity = <-p.queue
		assert.False(t, entity.GetHeartbeat())
		require.NotNil(t, entity.GetCyclonedx(), "the scan after a report goes out in full")
		assert.Equal(t, "1700000000", lastSeenRunning(entity.GetCyclonedx(), "bash"))
		assert.Equal(t, "sha256:packages", entity.GetHash())

		p.processHostScanResult(newHostScan(scanned.Add(2 * time.Minute)))
		entity = <-p.queue
		assert.True(t, entity.GetHeartbeat(), "an unchanged scan after that is a heartbeat")
		assert.Nil(t, entity.GetCyclonedx())
	})

	t.Run("before the first scan", func(t *testing.T) {
		p := newHostProcessor()

		p.processHostUsage(usage)
		assert.Empty(t, p.queue, "a report waits for the first scan")

		p.processHostScanResult(newHostScan(scanned))
		entity := <-p.queue
		require.NotNil(t, entity.GetCyclonedx())
		assert.Equal(t, "1700000000", lastSeenRunning(entity.GetCyclonedx(), "bash"))
	})
}

// TestHostSBOMForFlare checks that a flare carries the host SBOM the check sent
// last, with its usage, and notes its age and the error of a failed scan.
func TestHostSBOMForFlare(t *testing.T) {
	provider := &host.FlareProvider{Config: configcomp.NewMockWithOverrides(t, map[string]interface{}{
		"sbom.enabled":      true,
		"sbom.host.enabled": true,
	})}
	// flare returns the host-sbom.json of a new flare, and the lines of its log
	// on host-sbom.json.
	flare := func(t *testing.T) (string, []string) {
		t.Helper()
		fb := helpers.NewFlareBuilderMock(t, false)
		require.NoError(t, provider.ProvideFlare(t.Context(), fb))
		flareLog, err := os.ReadFile(filepath.Join(fb.Root, "flare_creation.log"))
		require.NoError(t, err)
		data, err := os.ReadFile(filepath.Join(fb.Root, "host-sbom.json"))
		require.NoError(t, err)
		var lines []string
		for _, line := range strings.Split(string(flareLog), "\n") {
			if strings.HasPrefix(line, "host-sbom.json: ") {
				lines = append(lines, line)
			}
		}
		return string(data), lines
	}
	asJSON := func(t *testing.T, bom *cyclonedx_v1_4.Bom) string {
		t.Helper()
		data, err := json.MarshalIndent(bom, "", "  ")
		require.NoError(t, err)
		return string(data)
	}
	scanned := time.Unix(1700000000, 0)
	stamp := func(d time.Duration) string { return scanned.Add(d).Local().Format(time.RFC3339) }
	age := func(scan time.Duration) string { return "host-sbom.json: scanned at " + stamp(scan) }
	ageBeat := func(scan, beat time.Duration) string { return age(scan) + ", last heartbeat at " + stamp(beat) }
	sender := mocksender.NewMockSender(t, "")
	sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()
	// sendIn hands the entity p queued to the callback of the queue, in the
	// environment env.
	sendIn := func(p *processor, env string) *model.SBOMEntity {
		t.Helper()
		require.Len(t, p.queue, 1, "one entity waits in the queue")
		entity := <-p.queue
		sendBatch(sender, "host", env, []*model.SBOMEntity{entity})
		return entity
	}
	send := func(p *processor) *model.SBOMEntity { return sendIn(p, "") }
	usage := &cyclonedx_v1_4.Bom{Components: []*cyclonedx_v1_4.Component{{
		Name:       "bash",
		Version:    "5.2.26-6.el10",
		Properties: []*cyclonedx_v1_4.Property{{Name: sbom.LastAccessProperty, Value: pointer.Ptr("1700000000")}},
	}}}
	// scan returns a successful scan, taken at createdAt, of a host holding
	// packages, whose list hashes to id.
	scan := func(id string, createdAt time.Time, packages ...*cyclonedx_v1_4.Component) sbom.ScanResult {
		return sbom.ScanResult{
			Report:    hostReport{id: id, bom: &cyclonedx_v1_4.Bom{Components: packages}},
			CreatedAt: createdAt,
			Duration:  time.Second,
		}
	}
	const failed = "host-sbom.json: the host scan sent last failed: rpmdb unreadable"

	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
	}
	p.processHostUsage(usage)
	p.processHostScanResult(newHostScan(scanned))
	sent := send(p).GetCyclonedx()
	require.NotNil(t, sent)
	require.Equal(t, "1700000000", lastSeenRunning(sent, "bash"))
	want := asJSON(t, sent)
	got, lines := flare(t)
	assert.Equal(t, want, got, "the flare holds the host SBOM sent, usage included")
	assert.Equal(t, []string{age(0)}, lines)

	p.processHostScanResult(newHostScan(scanned.Add(time.Minute)))
	require.True(t, send(p).GetHeartbeat())
	got, lines = flare(t)
	assert.Equal(t, want, got, "a heartbeat leaves the host SBOM")
	assert.Equal(t, []string{ageBeat(0, time.Minute)}, lines)

	p.processHostScanResult(sbom.ScanResult{Error: errors.New("rpmdb unreadable"), CreatedAt: scanned.Add(2 * time.Minute)})
	require.Equal(t, model.SBOMStatus_FAILED, send(p).GetStatus())
	got, lines = flare(t)
	assert.Equal(t, want, got, "a failed scan leaves the host SBOM")
	assert.Equal(t, []string{failed, ageBeat(0, time.Minute)}, lines)

	p.processHostScanResult(newHostScan(scanned.Add(3 * time.Minute)))
	require.True(t, send(p).GetHeartbeat(), "the next scan of the same packages is a heartbeat")
	got, lines = flare(t)
	assert.Equal(t, want, got)
	assert.Equal(t, []string{ageBeat(0, 3*time.Minute)}, lines, "the heartbeat clears the failure")

	p.processHostScanResult(scan("sha256:shells", scanned.Add(4*time.Minute), shellPackages()...))
	got, lines = flare(t)
	assert.Equal(t, want, got, "a host SBOM waiting in the queue leaves the flare")
	assert.Equal(t, []string{ageBeat(0, 3*time.Minute)}, lines)
	sent = send(p).GetCyclonedx()
	require.NotNil(t, sent)
	require.NotEqual(t, want, asJSON(t, sent))
	want = asJSON(t, sent)
	got, lines = flare(t)
	assert.Equal(t, want, got, "the next host SBOM sent replaces the flare's")
	assert.Equal(t, []string{age(4 * time.Minute)}, lines)

	// Protobuf refuses the batch for the invalid UTF-8 of its environment.
	p.processHostScanResult(newHostScan(scanned.Add(5 * time.Minute)))
	require.NotNil(t, sendIn(p, "caf\xe9").GetCyclonedx())
	sender.AssertNumberOfCalls(t, "EventPlatformEvent", 5)
	got, lines = flare(t)
	assert.Equal(t, want, got, "a host SBOM that failed to go out leaves the flare")
	assert.Equal(t, []string{age(4 * time.Minute)}, lines)

	sendBatch(sender, "host", "", []*model.SBOMEntity{
		{Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS, Id: "image@sha256:1", Status: model.SBOMStatus_SUCCESS, Sbom: &model.SBOMEntity_Cyclonedx{Cyclonedx: &cyclonedx_v1_4.Bom{Components: shellPackages()}}},
		{Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS, Id: "image@sha256:2", Status: model.SBOMStatus_FAILED, Sbom: &model.SBOMEntity_Error{Error: "image scan failed"}},
	})
	got, lines = flare(t)
	assert.Equal(t, want, got, "image SBOMs leave the flare")
	assert.Equal(t, []string{age(4 * time.Minute)}, lines)

	p.processHostScanResult(sbom.ScanResult{Error: errors.New("rpmdb unreadable"), CreatedAt: scanned.Add(6 * time.Minute)})
	p.processHostScanResult(scan("sha256:zsh", scanned.Add(7*time.Minute), shellPackages()[1]))
	require.Len(t, p.queue, 2, "a failed scan and the next wait in the queue")
	batch := []*model.SBOMEntity{<-p.queue, <-p.queue}
	require.Equal(t, model.SBOMStatus_FAILED, batch[0].GetStatus())
	require.NotNil(t, batch[1].GetCyclonedx())
	sendBatch(sender, "host", "", batch)
	want = asJSON(t, batch[1].GetCyclonedx())
	got, lines = flare(t)
	assert.Equal(t, want, got, "a host SBOM after a failed scan in one batch replaces the flare's")
	assert.Equal(t, []string{age(7 * time.Minute)}, lines)

	p.processHostScanResult(scan("sha256:bash", scanned.Add(8*time.Minute), shellPackages()[0]))
	p.processHostScanResult(sbom.ScanResult{Error: errors.New("rpmdb unreadable"), CreatedAt: scanned.Add(9 * time.Minute)})
	require.Len(t, p.queue, 2, "a host SBOM and the failed scan after it wait in the queue")
	batch = []*model.SBOMEntity{<-p.queue, <-p.queue}
	require.NotNil(t, batch[0].GetCyclonedx())
	require.Equal(t, model.SBOMStatus_FAILED, batch[1].GetStatus())
	sendBatch(sender, "host", "", batch)
	want = asJSON(t, batch[0].GetCyclonedx())
	got, lines = flare(t)
	assert.Equal(t, want, got, "a failed scan after a host SBOM in one batch leaves that SBOM")
	assert.Equal(t, []string{failed, age(8 * time.Minute)}, lines)

	// The first scan of a check that waits for usage goes out when usage comes,
	// with the time of the scan.
	held := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
	}
	held.processHostScanResult(scan("sha256:shells", scanned.Add(10*time.Minute), shellPackages()...))
	assert.Empty(t, held.queue)
	got, lines = flare(t)
	assert.Equal(t, want, got, "a scan waiting for usage leaves the host SBOM sent before it")
	assert.Equal(t, []string{failed, age(8 * time.Minute)}, lines)

	held.processHostUsage(usage)
	released := send(held).GetCyclonedx()
	require.NotNil(t, released)
	got, lines = flare(t)
	assert.Equal(t, asJSON(t, released), got)
	assert.Equal(t, []string{age(10 * time.Minute)}, lines)
}

// TestSendBatchNamesEntitiesThatFailToEncode checks that the error of a batch
// that fails to encode names the SBOMs it drops.
func TestSendBatchNamesEntitiesThatFailToEncode(t *testing.T) {
	var logs bytes.Buffer
	logger, err := pkglog.LoggerFromWriterWithMinLevelAndFullFormat(&logs, pkglog.ErrorLvl)
	require.NoError(t, err)
	pkglog.SetupLogger(logger, pkglog.ErrorStr)
	t.Cleanup(func() {
		pkglog.SetupLogger(pkglog.Default(), pkglog.DebugStr)
		logger.Close()
	})
	sender := mocksender.NewMockSender(t, "")
	sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()

	entities := []*model.SBOMEntity{
		{Type: model.SBOMSourceType_HOST_FILE_SYSTEM, Id: "host", Status: model.SBOMStatus_SUCCESS, Sbom: &model.SBOMEntity_Cyclonedx{Cyclonedx: &cyclonedx_v1_4.Bom{Components: shellPackages()}}},
		{Type: model.SBOMSourceType_CONTAINER_IMAGE_LAYERS, Id: "image@sha256:1", Status: model.SBOMStatus_FAILED, Sbom: &model.SBOMEntity_Error{Error: "image scan failed"}},
	}
	// Protobuf refuses the batch for the invalid UTF-8 of its environment.
	env := "caf\xe9"
	_, cause := proto.Marshal(&model.SBOMPayload{Version: 1, Host: "host", Source: &sourceAgent, Entities: entities, DdEnv: &env})
	require.Error(t, cause)

	sendBatch(sender, "host", env, entities)
	sender.AssertNotCalled(t, "EventPlatformEvent", mock.Anything, mock.Anything)
	assert.Contains(t, logs.String(), "Unable to encode an SBOM payload: "+cause.Error()+", dropping the SBOMs of host_file_system host, container_image_layers image@sha256:1")
}

// TestProcessProcfsScanGoesOutInFull checks that a container scan listing the
// packages of the host SBOM sent last goes out in full, not as a heartbeat.
func TestProcessProcfsScanGoesOutInFull(t *testing.T) {
	scanned := time.Unix(1700000000, 0)
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
	}

	p.processHostScanResult(newHostScan(scanned))
	require.NotNil(t, (<-p.queue).GetCyclonedx())

	scan := newHostScan(scanned.Add(time.Minute))
	scan.RequestID = "container"
	p.processProcfsScanResult(scan)
	entity := <-p.queue
	assert.Equal(t, "container", entity.GetId())
	assert.False(t, entity.GetHeartbeat())
	assert.NotNil(t, entity.GetCyclonedx())
}

// TestProcfsScansRunningContainers checks that the check requests procfs
// scans of running containers alone.
func TestProcfsScansRunningContainers(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("procfs.IsAgentContainer reads the cgroup of the Agent, which needs Linux")
	}
	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() configcomp.Component { return configcomp.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	scanner := &fakeScanner{}
	p := &processor{
		workloadmetaStore: store,
		containerFilter:   workloadfilterfxmock.SetupMockFilter(t).GetContainerSBOMFilters(),
		sbomScanner:       scanner,
		procfsSBOM:        true,
	}

	var events []workloadmeta.Event
	for id, running := range map[string]bool{"running": true, "stopped": false} {
		ctr := &workloadmeta.Container{
			EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: id},
			State:    workloadmeta.ContainerState{Running: running},
		}
		store.Set(ctr)
		events = append(events, workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: ctr})
	}
	p.processContainerImagesEvents(workloadmeta.EventBundle{Events: events, Ch: make(chan struct{})})

	require.Len(t, scanner.requests, 1)
	assert.Equal(t, "running", scanner.requests[0].ID())
}

// fakeScanner records the scan requests it receives.
type fakeScanner struct {
	requests []sbom.ScanRequest
}

func (s *fakeScanner) Scan(request sbom.ScanRequest) error {
	s.requests = append(s.requests, request)
	return nil
}

// TestHostSBOMWaitsForUsage checks that the first host SBOM waits for the
// runtime usage of the host, so that it goes out with it, and that it goes out
// as it is once the wait ends.
func TestHostSBOMWaitsForUsage(t *testing.T) {
	usage := &cyclonedx_v1_4.Bom{Components: []*cyclonedx_v1_4.Component{{
		Name:    "bash",
		Version: "5.2.26-6.el10",
		Properties: []*cyclonedx_v1_4.Property{
			{Name: sbom.LastAccessProperty, Value: pointer.Ptr("1700000000")},
			{Name: sbom.HasSetSuidBitProperty, Value: pointer.Ptr("false")},
			{Name: sbom.RunningAsRootProperty, Value: pointer.Ptr("true")},
		},
	}}}
	scanned := time.Unix(1700000000, 0)

	newHostProcessor := func() (*processor, *fakeScanner) {
		scanner := &fakeScanner{}
		return &processor{
			queue:                 make(chan *model.SBOMEntity, 4),
			sbomScanner:           scanner,
			hostSBOM:              true,
			hostname:              "host",
			hostHeartbeatValidity: time.Hour,
			usageEnrichment:       true,
			usageStream:           &sbom.UsageStream{},
		}, scanner
	}

	t.Run("a report sends the scan with its usage", func(t *testing.T) {
		p, scanner := newHostProcessor()

		p.processHostScanResult(newHostScan(scanned))
		p.releaseExpiredHolds(time.Now())
		assert.Empty(t, p.queue, "the first scan waits for the usage of the host")

		p.processHostUsage(usage)
		entity := <-p.queue
		require.NotNil(t, entity.GetCyclonedx())
		assert.Equal(t, "1700000000", lastSeenRunning(entity.GetCyclonedx(), "bash"))
		assert.Equal(t, "sha256:packages", entity.GetHash())

		p.processHostScanResult(newHostScan(scanned.Add(time.Minute)))
		entity = <-p.queue
		assert.True(t, entity.GetHeartbeat(), "an unchanged scan after that is a heartbeat")
		assert.Empty(t, scanner.requests)
	})

	t.Run("the wait ends without usage", func(t *testing.T) {
		p, scanner := newHostProcessor()

		p.processHostScanResult(newHostScan(scanned))
		p.releaseExpiredHolds(time.Now().Add(usageGracePeriod))
		entity := <-p.queue
		require.NotNil(t, entity.GetCyclonedx(), "the scan goes out once the wait ends")
		assert.Empty(t, lastSeenRunning(entity.GetCyclonedx(), "bash"))

		p.processHostUsage(usage)
		assert.Empty(t, p.queue)
		assert.Len(t, scanner.requests, 1, "the first report triggers a scan to carry it")

		p.processHostUsage(usage)
		assert.Len(t, scanner.requests, 1, "a later report waits for the next scan")
	})

	t.Run("the newest scan waits in place of the older one", func(t *testing.T) {
		p, _ := newHostProcessor()

		p.processHostScanResult(newHostScan(scanned))
		p.processHostScanResult(newHostScan(scanned.Add(time.Minute)))
		assert.Empty(t, p.queue)

		p.processHostUsage(usage)
		entity := <-p.queue
		assert.Equal(t, scanned.Add(time.Minute).Unix(), entity.GetGeneratedAt().AsTime().Unix())
		assert.Empty(t, p.queue)
	})

	t.Run("a failed scan goes out at once", func(t *testing.T) {
		p, _ := newHostProcessor()

		p.processHostScanResult(sbom.ScanResult{Error: errors.New("scan failed"), CreatedAt: scanned})
		entity := <-p.queue
		assert.Equal(t, model.SBOMStatus_FAILED, entity.GetStatus())

		p.processHostScanResult(newHostScan(scanned.Add(time.Minute)))
		assert.Empty(t, p.queue, "the first successful scan still waits")
	})

	t.Run("the scan goes out at once while usage cannot come", func(t *testing.T) {
		p, _ := newHostProcessor()
		p.usageStream.Unserved()

		p.processHostScanResult(newHostScan(scanned))
		require.Len(t, p.queue, 1)
		assert.NotNil(t, (<-p.queue).GetCyclonedx())
	})

	t.Run("the held scan goes out once usage cannot come", func(t *testing.T) {
		p, _ := newHostProcessor()

		p.processHostScanResult(newHostScan(scanned))
		now := time.Now()
		p.releaseExpiredHolds(now)
		assert.Empty(t, p.queue)

		// system-probe has stayed out of reach for the whole wait.
		p.usageStream.Lost(now.Add(-usageReachWait))
		p.releaseExpiredHolds(now)
		require.Len(t, p.queue, 1, "the scan goes out before its deadline")
		assert.NotNil(t, (<-p.queue).GetCyclonedx())
	})

	t.Run("the held scan keeps waiting while system-probe starts", func(t *testing.T) {
		p, _ := newHostProcessor()

		p.processHostScanResult(newHostScan(scanned))
		now := time.Now()
		// system-probe has stayed out of reach for a grace period, as while it
		// loads its eBPF programs and scans the host.
		p.usageStream.Lost(now.Add(-usageGracePeriod))
		p.releaseExpiredHolds(now)
		assert.Empty(t, p.queue, "the scan waits for system-probe to start")
	})

	t.Run("a newer scan takes the place of the held one once usage cannot come", func(t *testing.T) {
		p, _ := newHostProcessor()

		p.processHostScanResult(newHostScan(scanned))
		p.usageStream.Unserved()
		p.processHostScanResult(newHostScan(scanned.Add(time.Minute)))
		require.Len(t, p.queue, 1)
		assert.Equal(t, scanned.Add(time.Minute).Unix(), (<-p.queue).GetGeneratedAt().AsTime().Unix())

		p.releaseExpiredHolds(time.Now())
		assert.Empty(t, p.queue, "the older scan stays behind")
	})
}

// TestHostSBOMCCRID checks that every host SBOM, heartbeats and failures
// included, carries the CCRID of the host.
func TestHostSBOMCCRID(t *testing.T) {
	const ccrid = "arn:aws:ec2:us-east-1:123456789012:instance/i-0123456789abcdef"
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		hostSBOM:              true,
		hostname:              "host",
		hostCCRID:             func() string { return ccrid },
		hostHeartbeatValidity: time.Hour,
	}
	scanned := time.Unix(1700000000, 0)

	p.processHostScanResult(newHostScan(scanned))
	p.processHostScanResult(newHostScan(scanned.Add(time.Minute)))
	p.processHostScanResult(sbom.ScanResult{Error: errors.New("scan failed"), CreatedAt: scanned})

	for _, wantHeartbeat := range []bool{false, true, false} {
		entity := <-p.queue
		assert.Equal(t, wantHeartbeat, entity.GetHeartbeat())
		assert.Equal(t, ccrid, entity.GetCcrid())
	}
}

// TestScanErrorValidUTF8 checks that the error of a failed host or procfs scan,
// which can quote a path holding any bytes, goes out as valid UTF-8, as proto3
// requires.
func TestScanErrorValidUTF8(t *testing.T) {
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 2),
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
	}
	scanErr := errors.New("unknown error with usr/lib/caf\xe9: permission denied")
	p.processHostScanResult(sbom.ScanResult{Error: scanErr, CreatedAt: time.Unix(1700000000, 0)})
	p.processProcfsScanResult(sbom.ScanResult{Error: scanErr, RequestID: "container", CreatedAt: time.Unix(1700000000, 0)})

	for range 2 {
		entity := <-p.queue
		assert.Equal(t, "unknown error with usr/lib/caf\uFFFD: permission denied", entity.GetError())
		_, err := proto.Marshal(entity)
		assert.NoError(t, err)
	}
}

const graceImageID = "sha256:9634b84c45c6ad220c3d0d2305aaa5523e47d6d43649c9bbeda46ff010b4aacd"

// graceImage returns the image graceImageID with an SBOM of the given status
// listing components.
func graceImage(t *testing.T, status workloadmeta.SBOMStatus, components ...*cyclonedx_v1_4.Component) *workloadmeta.ContainerImageMetadata {
	return &workloadmeta.ContainerImageMetadata{
		EntityID:    workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: graceImageID},
		RepoTags:    []string{"datadog/agent:7"},
		RepoDigests: []string{"datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409"},
		SBOM: mustCompressSBOM(t, &workloadmeta.SBOM{
			CycloneDXBOM:   &cyclonedx_v1_4.Bom{Components: components},
			GenerationTime: time.Unix(1700000000, 0),
			Status:         status,
		}),
	}
}

// debPackage returns the deb package bash, with the given runtime properties.
func debPackage(properties ...*cyclonedx_v1_4.Property) *cyclonedx_v1_4.Component {
	return &cyclonedx_v1_4.Component{
		Name:       "bash",
		Version:    "5.2.15-2",
		Purl:       pointer.Ptr("pkg:deb/debian/bash@5.2.15-2?arch=amd64"),
		Properties: properties,
	}
}

// newImageGraceProcessor returns a processor whose first image SBOMs wait for
// their runtime usage, the store it reads, and the entities it sends.
func newImageGraceProcessor(t *testing.T) (*processor, workloadmetamock.Mock, <-chan *model.SBOMEntity) {
	cfg := configcomp.NewMockWithOverrides(t, map[string]interface{}{
		"sbom.cache_directory":         t.TempDir(),
		"sbom.container_image.enabled": true,
	})
	if sbomscanner.GetGlobalScanner() == nil {
		wmeta := fxutil.Test[option.Option[workloadmeta.Component]](t, fx.Options(
			core.MockBundle(),
			workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		))
		_, err := sbomscanner.CreateGlobalScanner(cfg, wmeta)
		require.NoError(t, err)
	}

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() configcomp.Component { return configcomp.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	sent := make(chan *model.SBOMEntity, 16)
	sender := mocksender.NewMockSender(t, "")
	sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return().Run(func(args mock.Arguments) {
		var payload model.SBOMPayload
		if assert.NoError(t, proto.Unmarshal(args.Get(0).([]byte), &payload)) {
			for _, entity := range payload.Entities {
				sent <- entity
			}
		}
	})

	p, err := newProcessor(store, workloadfilterfxmock.SetupMockFilter(t), sender, taggerfxmock.SetupFakeTagger(t), cfg, 1, 50*time.Millisecond, time.Second)
	require.NoError(t, err)
	p.usageEnrichment = true
	p.usageStream = &sbom.UsageStream{}
	t.Cleanup(p.stop)

	return p, store, sent
}

// runGraceImage starts a container of the image graceImageID.
func runGraceImage(store workloadmetamock.Mock) *workloadmeta.Container {
	container := &workloadmeta.Container{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "container"},
		EntityMeta: workloadmeta.EntityMeta{Name: "container"},
		Image:      workloadmeta.ContainerImage{ID: graceImageID},
		State:      workloadmeta.ContainerState{Running: true},
	}
	store.Set(container)
	return container
}

// notify hands p the events of a bundle, once the store reflects them.
func notify(p *processor, store workloadmetamock.Mock, events ...workloadmeta.Event) {
	for _, event := range events {
		switch event.Type {
		case workloadmeta.EventTypeSet:
			store.Set(event.Entity)
		case workloadmeta.EventTypeUnset:
			store.Unset(event.Entity)
		}
	}
	p.processContainerImagesEvents(workloadmeta.EventBundle{Events: events, Ch: make(chan struct{})})
}

// receiveSBOM and assertNoSBOM must be called from a synctest bubble.
func receiveSBOM(t *testing.T, sent <-chan *model.SBOMEntity) *model.SBOMEntity {
	t.Helper()
	synctest.Wait()
	require.NotEmpty(t, sent, "no SBOM went out")
	return <-sent
}

func assertNoSBOM(t *testing.T, sent <-chan *model.SBOMEntity) {
	t.Helper()
	// Wait for the retention time of the queue to elapse, on the bubble's fake
	// clock: the test fails as soon as an SBOM goes out.
	select {
	case entity := <-sent:
		t.Fatalf("SBOM %s went out", entity.GetId())
	case <-time.After(200 * time.Millisecond):
	}
}

// TestImageSBOMWaitsForUsage checks that the first SBOM of an image in use waits
// for the runtime usage of the image, so that it goes out with it, and that it
// goes out as it is once the wait ends.
func TestImageSBOMWaitsForUsage(t *testing.T) {
	used := debPackage(
		&cyclonedx_v1_4.Property{Name: sbom.LastAccessProperty, Value: pointer.Ptr("1700000000")},
		&cyclonedx_v1_4.Property{Name: sbom.HasSetSuidBitProperty, Value: pointer.Ptr("false")},
		&cyclonedx_v1_4.Property{Name: sbom.RunningAsRootProperty, Value: pointer.Ptr("true")},
	)
	set := func(entity workloadmeta.Entity) workloadmeta.Event {
		return workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: entity}
	}

	t.Run("the merged usage sends the SBOM", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, store, sent := newImageGraceProcessor(t)
			runGraceImage(store)

			notify(p, store, set(graceImage(t, workloadmeta.Success, debPackage())))
			assertNoSBOM(t, sent)

			notify(p, store, set(graceImage(t, workloadmeta.Success, used)))
			entity := receiveSBOM(t, sent)
			assert.True(t, entity.GetInUse())
			assert.True(t, sbom.IsEnriched(entity.GetCyclonedx()), "the SBOM goes out with its usage")
			assertNoSBOM(t, sent)
		})
	})

	t.Run("an SBOM of the OS packages alone goes out at once", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, store, sent := newImageGraceProcessor(t)
			runGraceImage(store)

			fallback := graceImage(t, workloadmeta.Success, debPackage())
			fallback.SBOM.OSFallback = true
			notify(p, store, set(fallback))
			assert.False(t, sbom.IsEnriched(receiveSBOM(t, sent).GetCyclonedx()))

			// The full SBOM that replaces it waits for its usage.
			notify(p, store, set(graceImage(t, workloadmeta.Success, debPackage())))
			assertNoSBOM(t, sent)

			notify(p, store, set(graceImage(t, workloadmeta.Success, used)))
			assert.True(t, sbom.IsEnriched(receiveSBOM(t, sent).GetCyclonedx()), "the full SBOM goes out with its usage")
		})
	})

	t.Run("the wait ends without usage", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, store, sent := newImageGraceProcessor(t)
			runGraceImage(store)

			notify(p, store, set(graceImage(t, workloadmeta.Success, debPackage())))
			p.releaseExpiredHolds(time.Now())
			assertNoSBOM(t, sent)

			p.releaseExpiredHolds(time.Now().Add(usageGracePeriod))
			entity := receiveSBOM(t, sent)
			assert.True(t, entity.GetInUse())
			assert.False(t, sbom.IsEnriched(entity.GetCyclonedx()))

			notify(p, store, set(graceImage(t, workloadmeta.Success, debPackage())))
			receiveSBOM(t, sent)
		})
	})

	t.Run("a refresh leaves the waiting SBOM alone", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, store, sent := newImageGraceProcessor(t)
			runGraceImage(store)

			img := graceImage(t, workloadmeta.Success, debPackage())
			notify(p, store, set(img))
			p.processImageSBOM(img, runningImages(store))
			assertNoSBOM(t, sent)
		})
	})

	t.Run("an unset image stops waiting", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, store, sent := newImageGraceProcessor(t)
			runGraceImage(store)

			img := graceImage(t, workloadmeta.Success, debPackage())
			notify(p, store, set(img))
			notify(p, store, workloadmeta.Event{Type: workloadmeta.EventTypeUnset, Entity: img})
			p.releaseExpiredHolds(time.Now().Add(usageGracePeriod))
			assertNoSBOM(t, sent)
		})
	})

	t.Run("an image sent unused waits once a container runs it", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, store, sent := newImageGraceProcessor(t)

			notify(p, store, set(graceImage(t, workloadmeta.Success, debPackage())))
			assert.False(t, receiveSBOM(t, sent).GetInUse())

			notify(p, store, set(runGraceImage(store)))
			assertNoSBOM(t, sent)

			notify(p, store, set(graceImage(t, workloadmeta.Success, used)))
			entity := receiveSBOM(t, sent)
			assert.True(t, entity.GetInUse())
			assert.True(t, sbom.IsEnriched(entity.GetCyclonedx()), "the first SBOM in use goes out with its usage")
		})
	})

	t.Run("an image left unused during the wait waits again", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, store, sent := newImageGraceProcessor(t)
			container := runGraceImage(store)

			notify(p, store, set(graceImage(t, workloadmeta.Success, debPackage())))
			assertNoSBOM(t, sent)

			store.Unset(container)
			p.releaseExpiredHolds(time.Now().Add(usageGracePeriod))
			assert.False(t, receiveSBOM(t, sent).GetInUse(), "the wait ends with the image unused")

			notify(p, store, set(runGraceImage(store)))
			assertNoSBOM(t, sent)

			notify(p, store, set(graceImage(t, workloadmeta.Success, used)))
			entity := receiveSBOM(t, sent)
			assert.True(t, entity.GetInUse())
			assert.True(t, sbom.IsEnriched(entity.GetCyclonedx()), "the SBOM in use goes out with its usage")
		})
	})

	t.Run("an image sent in use goes out at once", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, store, sent := newImageGraceProcessor(t)
			runGraceImage(store)

			notify(p, store, set(graceImage(t, workloadmeta.Success, used)))
			receiveSBOM(t, sent)

			notify(p, store, set(graceImage(t, workloadmeta.Success, debPackage())))
			assert.False(t, sbom.IsEnriched(receiveSBOM(t, sent).GetCyclonedx()), "a rescan after the first SBOM in use goes out at once")
		})
	})

	t.Run("an SBOM goes out at once while usage cannot come", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, store, sent := newImageGraceProcessor(t)
			p.usageStream.Unserved()
			runGraceImage(store)

			notify(p, store, set(graceImage(t, workloadmeta.Success, debPackage())))
			entity := receiveSBOM(t, sent)
			assert.True(t, entity.GetInUse())
			assert.False(t, sbom.IsEnriched(entity.GetCyclonedx()))
		})
	})

	t.Run("a waiting SBOM goes out once usage cannot come", func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, func(t *testing.T) {
			p, store, sent := newImageGraceProcessor(t)
			runGraceImage(store)

			notify(p, store, set(graceImage(t, workloadmeta.Success, debPackage())))
			assertNoSBOM(t, sent)

			// system-probe has stayed out of reach for the whole wait.
			now := time.Now()
			p.usageStream.Lost(now.Add(-usageReachWait))
			p.releaseExpiredHolds(now)
			entity := receiveSBOM(t, sent)
			assert.True(t, entity.GetInUse())
			assert.False(t, sbom.IsEnriched(entity.GetCyclonedx()))
		})
	})

	for _, tt := range []struct {
		name  string
		inUse bool
		img   *workloadmeta.ContainerImageMetadata
	}{
		{name: "not in use", img: graceImage(t, workloadmeta.Success, debPackage())},
		{name: "pending", inUse: true, img: graceImage(t, workloadmeta.Pending)},
		{name: "failed", inUse: true, img: graceImage(t, workloadmeta.Failed)},
		{name: "no OS package", inUse: true, img: graceImage(t, workloadmeta.Success, &cyclonedx_v1_4.Component{
			Name:    "lodash",
			Version: "4.17.21",
			Purl:    pointer.Ptr("pkg:npm/lodash@4.17.21"),
		})},
		{name: "already enriched", inUse: true, img: graceImage(t, workloadmeta.Success, used)},
	} {
		t.Run(tt.name+" goes out at once", func(t *testing.T) {
			ensureBubbleGlobals(t)
			synctest.Test(t, func(t *testing.T) {
				p, store, sent := newImageGraceProcessor(t)
				if tt.inUse {
					runGraceImage(store)
				}

				notify(p, store, set(tt.img))
				receiveSBOM(t, sent)
			})
		})
	}
}

// TestUsagePropertyNames checks that the merge and the producers of the runtime
// usage agree on its property names.
func TestUsagePropertyNames(t *testing.T) {
	assert.Equal(t, sbom.LastAccessProperty, sbomutil.LastAccessProperty)
	assert.Equal(t, sbom.HasSetSuidBitProperty, sbomutil.HasSetSuidBitProperty)
	assert.Equal(t, sbom.RunningAsRootProperty, sbomutil.RunningAsRootProperty)
	assert.Equal(t, sbom.UsageObservedSinceProperty, sbomutil.UsageObservedSinceProperty)
}

// usageReport returns a runtime usage report, recorded since since, of bash
// seen running and zsh unseen.
func usageReport(since time.Time) *cyclonedx_v1_4.Bom {
	used := func(name, lastSeen string) *cyclonedx_v1_4.Component {
		return &cyclonedx_v1_4.Component{
			Name:    name,
			Version: "5.2",
			Properties: []*cyclonedx_v1_4.Property{
				{Name: sbom.LastAccessProperty, Value: pointer.Ptr(lastSeen)},
				{Name: sbom.HasSetSuidBitProperty, Value: pointer.Ptr("false")},
				{Name: sbom.RunningAsRootProperty, Value: pointer.Ptr("false")},
			},
		}
	}

	bom := &cyclonedx_v1_4.Bom{Components: []*cyclonedx_v1_4.Component{used("bash", "1700000000"), used("zsh", "0")}}
	if !since.IsZero() {
		bom.Metadata = &cyclonedx_v1_4.Metadata{Properties: []*cyclonedx_v1_4.Property{
			{Name: sbom.UsageObservedSinceProperty, Value: pointer.Ptr(strconv.FormatInt(since.Unix(), 10))},
		}}
	}
	return bom
}

// shellPackages returns the rpm packages bash and zsh.
func shellPackages() []*cyclonedx_v1_4.Component {
	return []*cyclonedx_v1_4.Component{
		{Name: "bash", Version: "5.2", Purl: pointer.Ptr("pkg:rpm/redhat/bash@5.2")},
		{Name: "zsh", Version: "5.2", Purl: pointer.Ptr("pkg:rpm/redhat/zsh@5.2")},
	}
}

// TestHostSBOMHidesUnobservedDuringWindow checks that while the usage of the
// host was recorded for less than its window, an unseen package loses its
// runtime properties, and that the first scan after the window closes goes
// out in full. A package the report lacks loses them past the window too.
func TestHostSBOMHidesUnobservedDuringWindow(t *testing.T) {
	scan := func(createdAt time.Time) sbom.ScanResult {
		return sbom.ScanResult{
			Report:    hostReport{id: "sha256:packages", bom: &cyclonedx_v1_4.Bom{Components: shellPackages()}},
			CreatedAt: createdAt,
			Duration:  time.Second,
		}
	}
	newHostProcessor := func(window time.Duration) *processor {
		return &processor{
			queue:                 make(chan *model.SBOMEntity, 4),
			hostname:              "host",
			hostHeartbeatValidity: time.Hour,
			hostUsageWindow:       window,
		}
	}
	scanned := time.Unix(1700000000, 0)

	t.Run("the window closes", func(t *testing.T) {
		now := scanned
		p := newHostProcessor(time.Hour)
		p.clock = func() time.Time { return now }
		p.processHostUsage(usageReport(scanned))

		p.processHostScanResult(scan(scanned))
		entity := <-p.queue
		require.NotNil(t, entity.GetCyclonedx())
		assert.Equal(t, "1700000000", lastSeenRunning(entity.GetCyclonedx(), "bash"))
		assert.Empty(t, lastSeenRunning(entity.GetCyclonedx(), "zsh"), "zsh, not seen running yet, is unknown")

		now = scanned.Add(time.Hour - time.Second)
		p.processHostScanResult(scan(scanned.Add(time.Minute)))
		assert.True(t, (<-p.queue).GetHeartbeat(), "an unchanged scan in the window is a heartbeat")

		now = scanned.Add(time.Hour)
		p.processHostScanResult(scan(scanned.Add(2 * time.Minute)))
		entity = <-p.queue
		require.NotNil(t, entity.GetCyclonedx(), "the first scan after the window closes goes out in full")
		assert.Equal(t, "0", lastSeenRunning(entity.GetCyclonedx(), "zsh"))
	})

	t.Run("a package the report lacks reads unknown", func(t *testing.T) {
		p := newHostProcessor(time.Hour)
		p.clock = func() time.Time { return scanned.Add(2 * time.Hour) }
		p.processHostUsage(usageReport(scanned))

		packages := append(shellPackages(), &cyclonedx_v1_4.Component{Name: "fish", Version: "3.7", Purl: pointer.Ptr("pkg:rpm/redhat/fish@3.7")})
		p.processHostScanResult(sbom.ScanResult{
			Report:    hostReport{id: "sha256:packages", bom: &cyclonedx_v1_4.Bom{Components: packages}},
			CreatedAt: scanned.Add(2 * time.Hour),
			Duration:  time.Second,
		})
		entity := <-p.queue
		require.NotNil(t, entity.GetCyclonedx())
		assert.Equal(t, "0", lastSeenRunning(entity.GetCyclonedx(), "zsh"), "zsh, reported unseen, is unused past the window")
		assert.Empty(t, lastSeenRunning(entity.GetCyclonedx(), "fish"), "fish, which the report lacks, is unknown")
	})

	t.Run("a report without a start hides nothing", func(t *testing.T) {
		p := newHostProcessor(time.Hour)
		p.processHostUsage(usageReport(time.Time{}))

		p.processHostScanResult(scan(scanned))
		entity := <-p.queue
		require.NotNil(t, entity.GetCyclonedx())
		assert.Equal(t, "0", lastSeenRunning(entity.GetCyclonedx(), "zsh"))
	})
}

// TestImageSBOMHidesUnobservedDuringWindow checks that while the usage of an
// image was recorded for less than its window, an unseen package loses its
// runtime properties in the SBOM that goes out, and keeps them in the stored
// one.
func TestImageSBOMHidesUnobservedDuringWindow(t *testing.T) {
	merged := func(since time.Time) *workloadmeta.ContainerImageMetadata {
		bom := sbomutil.MergeRuntimeProperties(&cyclonedx_v1_4.Bom{Components: shellPackages()}, usageReport(since))
		img := graceImage(t, workloadmeta.Success)
		img.SBOM = mustCompressSBOM(t, &workloadmeta.SBOM{CycloneDXBOM: bom, GenerationTime: time.Unix(1700000000, 0), Status: workloadmeta.Success})
		return img
	}

	tests := []struct {
		name    string
		age     time.Duration // how long ago the usage started to be recorded
		wantZsh string
	}{
		{name: "window open", age: 0, wantZsh: ""},
		{name: "window closed", age: 2 * time.Hour, wantZsh: "0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ensureBubbleGlobals(t)
			synctest.Test(t, func(t *testing.T) {
				p, store, sent := newImageGraceProcessor(t)
				p.imageUsageWindow = time.Hour

				img := merged(time.Now().Add(-tt.age))
				notify(p, store, workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: img})
				entity := receiveSBOM(t, sent)
				assert.Equal(t, "1700000000", lastSeenRunning(entity.GetCyclonedx(), "bash"))
				assert.Equal(t, tt.wantZsh, lastSeenRunning(entity.GetCyclonedx(), "zsh"))

				stored, err := store.GetImage(img.ID)
				require.NoError(t, err)
				bom, err := sbomutil.UncompressSBOM(stored.SBOM)
				require.NoError(t, err)
				assert.Equal(t, "0", lastSeenRunning(bom.CycloneDXBOM, "zsh"), "the stored SBOM keeps what the report says")
			})
		})
	}
}

// ensureBubbleGlobals initializes, outside of any synctest bubble, the global
// state whose background goroutines never stop (the hostname drift checker and
// the workqueue of the global SBOM scanner). Created inside a bubble, they
// would prevent synctest.Test from returning.
func ensureBubbleGlobals(t *testing.T) {
	t.Helper()

	// Resolve the hostname from the configuration so that no provider is probed.
	pkgconfigmock.New(t).SetInTest("hostname", "test-hostname")
	_, _ = hostname.Get(t.Context())

	if sbomscanner.GetGlobalScanner() != nil {
		return
	}
	cfg := configcomp.NewMockWithOverrides(t, map[string]interface{}{
		"sbom.cache_directory":         t.TempDir(),
		"sbom.container_image.enabled": true,
	})
	wmeta := fxutil.Test[option.Option[workloadmeta.Component]](t, fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	_, err := sbomscanner.CreateGlobalScanner(cfg, wmeta)
	require.NoError(t, err)
}
