// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2017-present Datadog, Inc.

// Portions of this file are adapted from
// sigs.k8s.io/custom-metrics-apiserver/pkg/cmd/builder.go and
// sigs.k8s.io/custom-metrics-apiserver/pkg/generated/openapi/core/zz_generated.openapi.go,
// modified to serve only external.metrics.k8s.io/v1beta1 OpenAPI definitions:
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
	"fmt"
	"sync"
	"time"

	"github.com/spf13/pflag"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/version"
	openapinamer "k8s.io/apiserver/pkg/endpoints/openapi"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	openapicommon "k8s.io/kube-openapi/pkg/common"
	"k8s.io/kube-openapi/pkg/validation/spec"

	"sigs.k8s.io/custom-metrics-apiserver/pkg/apiserver"
	"sigs.k8s.io/custom-metrics-apiserver/pkg/cmd/options"
	"sigs.k8s.io/custom-metrics-apiserver/pkg/dynamicmapper"
	generatedexternalmetrics "sigs.k8s.io/custom-metrics-apiserver/pkg/generated/openapi/externalmetrics"
)

// externalMetricsAdapterBase mirrors the subset of
// sigs.k8s.io/custom-metrics-apiserver/pkg/cmd.AdapterBase used by the Cluster
// Agent without importing pkg/generated/openapi/{custommetrics,core}. The
// Cluster Agent only serves external.metrics.k8s.io/v1beta1 (never custom
// metrics), and generated/openapi/externalmetrics already includes every
// apimachinery meta/v1 and resource schema it references; only version.Info is
// added for genericapiserver's /version endpoint.
type externalMetricsAdapterBase struct {
	*options.CustomMetricsAdapterServerOptions

	// Name is the name of the API server. It defaults to custom-metrics-adapter.
	Name string

	// RemoteKubeConfigFile specifies the kubeconfig to use to construct
	// the dynamic client and RESTMapper. It is set from a flag.
	RemoteKubeConfigFile string
	// DiscoveryInterval specifies the interval at which to recheck discovery
	// information for the discovery RESTMapper. It is set from a flag.
	DiscoveryInterval time.Duration
	// ClientQPS specifies the maximum QPS for the client-side throttle. It is set from a flag.
	ClientQPS float32
	// ClientBurst specifies the maximum QPS burst for client-side throttle. It is set from a flag.
	ClientBurst int

	// FlagSet is the flagset to add flags to.
	FlagSet *pflag.FlagSet

	// OpenAPIConfig overrides the default OpenAPI v2 configuration when non-nil.
	OpenAPIConfig *openapicommon.Config

	// OpenAPIV3Config overrides the default OpenAPI v3 configuration when non-nil.
	OpenAPIV3Config *openapicommon.OpenAPIV3Config

	flagOnce sync.Once

	clientConfig    *rest.Config
	discoveryClient discovery.DiscoveryInterface
	restMapper      apimeta.RESTMapper
	dynamicClient   dynamic.Interface
	informers       informers.SharedInformerFactory

	config *apiserver.Config
}

func (b *externalMetricsAdapterBase) initFlagSet() {
	if b.FlagSet == nil {
		b.FlagSet = pflag.CommandLine
	}
}

// InstallFlags installs the minimum required set of flags into the flagset.
func (b *externalMetricsAdapterBase) InstallFlags() {
	b.initFlagSet()
	b.flagOnce.Do(func() {
		if b.CustomMetricsAdapterServerOptions == nil {
			b.CustomMetricsAdapterServerOptions = options.NewCustomMetricsAdapterServerOptions()
		}

		b.CustomMetricsAdapterServerOptions.AddFlags(b.FlagSet)

		b.FlagSet.StringVar(&b.RemoteKubeConfigFile, "lister-kubeconfig", b.RemoteKubeConfigFile,
			"kubeconfig file pointing at the 'core' kubernetes server with enough rights to list "+
				"any described objects")
		b.FlagSet.DurationVar(&b.DiscoveryInterval, "discovery-interval", b.DiscoveryInterval,
			"Interval at which to refresh API discovery information")
		b.FlagSet.Float32Var(&b.ClientQPS, "client-qps", rest.DefaultQPS, "Maximum QPS for client-side throttle")
		b.FlagSet.IntVar(&b.ClientBurst, "client-burst", rest.DefaultBurst, "Maximum QPS burst for client-side throttle")
	})
}

// Flags returns the flagset used by this adapter, installing flags if needed.
func (b *externalMetricsAdapterBase) Flags() *pflag.FlagSet {
	b.initFlagSet()
	b.InstallFlags()
	return b.FlagSet
}

// ClientConfig returns the REST client configuration used to construct clients
// and the RESTMapper.
func (b *externalMetricsAdapterBase) ClientConfig() (*rest.Config, error) {
	if b.clientConfig == nil {
		var clientConfig *rest.Config
		var err error
		if len(b.RemoteKubeConfigFile) > 0 {
			loadingRules := &clientcmd.ClientConfigLoadingRules{ExplicitPath: b.RemoteKubeConfigFile}
			loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{})
			clientConfig, err = loader.ClientConfig()
		} else {
			clientConfig, err = rest.InClusterConfig()
		}
		if err != nil {
			return nil, fmt.Errorf("unable to construct lister client config to initialize provider: %v", err)
		}
		b.clientConfig = clientConfig
	}

	if b.ClientQPS > 0 {
		b.clientConfig.QPS = b.ClientQPS
	}
	if b.ClientBurst > 0 {
		b.clientConfig.Burst = b.ClientBurst
	}
	return b.clientConfig, nil
}

// DiscoveryClient returns a DiscoveryInterface for discovering cluster resources.
func (b *externalMetricsAdapterBase) DiscoveryClient() (discovery.DiscoveryInterface, error) {
	if b.discoveryClient == nil {
		clientConfig, err := b.ClientConfig()
		if err != nil {
			return nil, err
		}
		discoveryClient, err := discovery.NewDiscoveryClientForConfig(clientConfig)
		if err != nil {
			return nil, fmt.Errorf("unable to construct discovery client for dynamic client: %v", err)
		}
		b.discoveryClient = discoveryClient
	}
	return b.discoveryClient, nil
}

// RESTMapper returns a dynamic discovery RESTMapper.
func (b *externalMetricsAdapterBase) RESTMapper() (apimeta.RESTMapper, error) {
	if b.restMapper == nil {
		discoveryClient, err := b.DiscoveryClient()
		if err != nil {
			return nil, err
		}
		dynamicMapper, err := dynamicmapper.NewRESTMapper(discoveryClient, b.DiscoveryInterval)
		if err != nil {
			return nil, fmt.Errorf("unable to construct dynamic discovery mapper: %v", err)
		}
		b.restMapper = dynamicMapper
	}
	return b.restMapper, nil
}

// DynamicClient returns a dynamic Kubernetes client.
func (b *externalMetricsAdapterBase) DynamicClient() (dynamic.Interface, error) {
	if b.dynamicClient == nil {
		clientConfig, err := b.ClientConfig()
		if err != nil {
			return nil, err
		}
		dynClient, err := dynamic.NewForConfig(clientConfig)
		if err != nil {
			return nil, fmt.Errorf("unable to construct lister client to initialize provider: %v", err)
		}
		b.dynamicClient = dynClient
	}
	return b.dynamicClient, nil
}

// Informers returns a SharedInformerFactory for the adapter.
func (b *externalMetricsAdapterBase) Informers() (informers.SharedInformerFactory, error) {
	if b.informers == nil {
		clientConfig, err := b.ClientConfig()
		if err != nil {
			return nil, err
		}
		kubeClient, err := kubernetes.NewForConfig(clientConfig)
		if err != nil {
			return nil, err
		}
		b.informers = informers.NewSharedInformerFactory(kubeClient, 0)
	}
	return b.informers, nil
}

func externalMetricsOpenAPIDefinitions(ref openapicommon.ReferenceCallback) map[string]openapicommon.OpenAPIDefinition {
	defs := generatedexternalmetrics.GetOpenAPIDefinitions(ref)
	defs[version.Info{}.OpenAPIModelName()] = schemaVersionInfo()
	return defs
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

func (b *externalMetricsAdapterBase) defaultOpenAPIConfig() *openapicommon.Config {
	openAPIConfig := genericapiserver.DefaultOpenAPIConfig(externalMetricsOpenAPIDefinitions, openapinamer.NewDefinitionNamer(apiserver.Scheme))
	openAPIConfig.Info.Title = b.Name
	openAPIConfig.Info.Version = adapterVersion
	return openAPIConfig
}

func (b *externalMetricsAdapterBase) defaultOpenAPIV3Config() *openapicommon.OpenAPIV3Config {
	openAPIConfig := genericapiserver.DefaultOpenAPIV3Config(externalMetricsOpenAPIDefinitions, openapinamer.NewDefinitionNamer(apiserver.Scheme))
	openAPIConfig.Info.Title = b.Name
	openAPIConfig.Info.Version = adapterVersion
	return openAPIConfig
}

// Config builds the apiserver.Config used to create the external metrics API server.
func (b *externalMetricsAdapterBase) Config() (*apiserver.Config, error) {
	if b.config == nil {
		b.InstallFlags()

		if b.Name == "" {
			b.Name = "custom-metrics-adapter"
		}

		if b.OpenAPIConfig == nil {
			b.OpenAPIConfig = b.defaultOpenAPIConfig()
		}
		b.CustomMetricsAdapterServerOptions.OpenAPIConfig = b.OpenAPIConfig

		if b.OpenAPIV3Config == nil {
			b.OpenAPIV3Config = b.defaultOpenAPIV3Config()
		}
		b.CustomMetricsAdapterServerOptions.OpenAPIV3Config = b.OpenAPIV3Config

		if errList := b.CustomMetricsAdapterServerOptions.Validate(); len(errList) > 0 {
			return nil, utilerrors.NewAggregate(errList)
		}

		if _, err := b.Informers(); err != nil {
			return nil, err
		}

		serverConfig := genericapiserver.NewRecommendedConfig(apiserver.Codecs)
		serverConfig.ClientConfig = b.clientConfig
		serverConfig.SharedInformerFactory = b.informers
		if err := b.CustomMetricsAdapterServerOptions.ApplyTo(serverConfig); err != nil {
			return nil, err
		}
		b.config = &apiserver.Config{
			GenericConfig: &serverConfig.Config,
		}
	}

	return b.config, nil
}
