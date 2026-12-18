// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2017-present Datadog, Inc.

// schemaVersionInfo is adapted from
// sigs.k8s.io/custom-metrics-apiserver/pkg/generated/openapi/core/zz_generated.openapi.go:
//
// Copyright 2018 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build kubeapiserver

package custommetrics

import (
	"k8s.io/apimachinery/pkg/version"
	openapinamer "k8s.io/apiserver/pkg/endpoints/openapi"
	genericapiserver "k8s.io/apiserver/pkg/server"
	openapicommon "k8s.io/kube-openapi/pkg/common"
	"k8s.io/kube-openapi/pkg/validation/spec"

	"sigs.k8s.io/custom-metrics-apiserver/pkg/apiserver"
	generatedexternalmetrics "sigs.k8s.io/custom-metrics-apiserver/pkg/generated/openapi/externalmetrics"
)

// externalMetricsOpenAPIDefinitions returns only the OpenAPI definitions served
// by the Cluster Agent's external.metrics.k8s.io/v1beta1 API server and /version
// endpoint. Avoiding basecmd.AdapterBase.Config() lets the linker dead-code-
// eliminate generated/openapi/{custommetrics,core} (~2.36 MiB stripped).
func externalMetricsOpenAPIDefinitions(ref openapicommon.ReferenceCallback) map[string]openapicommon.OpenAPIDefinition {
	defs := generatedexternalmetrics.GetOpenAPIDefinitions(ref)
	defs[version.Info{}.OpenAPIModelName()] = schemaVersionInfo()
	return defs
}

func defaultExternalMetricsOpenAPIConfig(name string) *openapicommon.Config {
	cfg := genericapiserver.DefaultOpenAPIConfig(externalMetricsOpenAPIDefinitions, openapinamer.NewDefinitionNamer(apiserver.Scheme))
	cfg.Info.Title = name
	cfg.Info.Version = adapterVersion
	return cfg
}

func defaultExternalMetricsOpenAPIV3Config(name string) *openapicommon.OpenAPIV3Config {
	cfg := genericapiserver.DefaultOpenAPIV3Config(externalMetricsOpenAPIDefinitions, openapinamer.NewDefinitionNamer(apiserver.Scheme))
	cfg.Info.Title = name
	cfg.Info.Version = adapterVersion
	return cfg
}

func stringProperty(description string, required bool) spec.Schema {
	props := spec.SchemaProps{
		Description: description,
		Type:        []string{"string"},
		Format:      "",
	}
	if required {
		props.Default = ""
	}
	return spec.Schema{SchemaProps: props}
}

func schemaVersionInfo() openapicommon.OpenAPIDefinition {
	return openapicommon.OpenAPIDefinition{
		Schema: spec.Schema{
			SchemaProps: spec.SchemaProps{
				Description: "Info contains versioning information. how we'll want to distribute that information.",
				Type:        []string{"object"},
				Properties: map[string]spec.Schema{
					"major":                 stringProperty("Major is the major version of the binary version", true),
					"minor":                 stringProperty("Minor is the minor version of the binary version", true),
					"emulationMajor":        stringProperty("EmulationMajor is the major version of the emulation version", false),
					"emulationMinor":        stringProperty("EmulationMinor is the minor version of the emulation version", false),
					"minCompatibilityMajor": stringProperty("MinCompatibilityMajor is the major version of the minimum compatibility version", false),
					"minCompatibilityMinor": stringProperty("MinCompatibilityMinor is the minor version of the minimum compatibility version", false),
					"gitVersion":            stringProperty("", true),
					"gitCommit":             stringProperty("", true),
					"gitTreeState":          stringProperty("", true),
					"buildDate":             stringProperty("", true),
					"goVersion":             stringProperty("", true),
					"compiler":              stringProperty("", true),
					"platform":              stringProperty("", true),
				},
				Required: []string{"major", "minor", "gitVersion", "gitCommit", "gitTreeState", "buildDate", "goVersion", "compiler", "platform"},
			},
		},
	}
}
