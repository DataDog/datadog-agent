// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"go.uber.org/fx"
	"go.yaml.in/yaml/v3"

	configstreamconsumer "github.com/DataDog/datadog-agent/comp/core/configstreamconsumer/def"
	delegatedauth "github.com/DataDog/datadog-agent/comp/core/delegatedauth/def"
	delegatedauthnooptypes "github.com/DataDog/datadog-agent/comp/core/delegatedauth/noop-impl/types"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	schema "github.com/DataDog/datadog-agent/comp/core/schema/def"
	schemanoopimpl "github.com/DataDog/datadog-agent/comp/core/schema/noop-impl"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	secretnooptypes "github.com/DataDog/datadog-agent/comp/core/secrets/noop-impl/types"
	"github.com/DataDog/datadog-agent/comp/core/status"
	pkgconfigenv "github.com/DataDog/datadog-agent/pkg/config/env"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
)

// Reader is a subset of Config that only allows reading of configuration
type Reader = pkgconfigmodel.Reader //nolint:revive

// cfg implements the Component.
type cfg struct {
	// this component is currently implementing a thin wrapper around pkg/config,
	// and uses globals in that package.
	pkgconfigmodel.Config

	// loadError saves the error silenced at loading time when 'WithIgnoreErrors' is used. This option is and should
	// only be used for flares
	loadError string
}

type dependencies struct {
	fx.In

	Params        Params
	Secret        secrets.Component
	DelegatedAuth delegatedauth.Component
	// Schema validates the configuration against its schema once loaded
	Schema schema.Component
	// When active, the snapshot has populated the global builder and we skip loading datadog.yaml.
	Cfgstream configstreamconsumer.Component `optional:"true"`
}

type provides struct {
	fx.Out

	Comp           Component
	FlareProvider  flaretypes.Provider
	StatusProvider status.InformationProvider
}

// NewServerlessConfig initializes a config component from the given config file
// TODO: serverless must be eventually migrated to fx, this workaround will then become obsolete - ts should not be created directly in this fashion.
func NewServerlessConfig(path string) (Component, error) {
	options := []func(*Params){WithConfigName("serverless")}

	_, err := os.Stat(path)
	if !os.IsNotExist(err) {
		options = append(options, WithConfFilePath(path))
	}

	d := dependencies{
		Params:        NewParams(path, options...),
		Secret:        &secretnooptypes.SecretNoop{},
		DelegatedAuth: &delegatedauthnooptypes.DelegatedAuthNoop{},
		Schema:        &schemanoopimpl.SchemaNoop{},
	}
	return newConfig(d)
}

func newComponent(deps dependencies) (provides, error) {
	c, err := newConfig(deps)
	return provides{
		Comp:           c,
		FlareProvider:  flaretypes.NewProvider(c.fillFlare),
		StatusProvider: status.NewInformationProvider(statusProvider{config: c}),
	}, err
}

func newConfig(deps dependencies) (*cfg, error) {
	config := pkgconfigsetup.GlobalConfigBuilder()
	loadError := ""

	if deps.Cfgstream != nil && deps.Cfgstream.IsActive() {
		// Snapshot already in the global builder; skip disk load to avoid
		// clobbering streamed values via same-source last-write-wins.

		// Feature detection still needs to run here since LoadDatadog (which
		// normally triggers it) is skipped on this path.
		pkgconfigenv.DetectFeatures(config)

		if deps.Params.configLoadSecurityAgent {
			if err := pkgconfigsetup.Merge(deps.Params.securityAgentConfigFilePaths, config); err != nil {
				return &cfg{Config: config}, err
			}
			// The core Agent only applies the fleet policy for datadog.yaml, which it streams.
			fleetPoliciesDir := deps.Params.FleetPoliciesDirPath
			if fleetPoliciesDir == "" {
				fleetPoliciesDir = config.GetString("fleet_policies_dir")
			}
			if fleetPoliciesDir != "" {
				if err := config.MergeFleetPolicy(filepath.Join(fleetPoliciesDir, "security-agent.yaml")); err != nil {
					return &cfg{Config: config}, err
				}
			}
			// The delegated-auth endpoint scan never ran on this path (LoadDatadog is
			// skipped), so cover values from the merge.
			pkgconfigsetup.ConfigureDelegatedAuthEndpoints(context.Background(), config, deps.DelegatedAuth)
		}

		return &cfg{Config: config}, nil
	}

	err := setupConfig(config, deps.Secret, deps.DelegatedAuth, deps.Schema, deps.Params)
	returnErrFct := func(e error) (*cfg, error) {
		if e != nil && deps.Params.ignoreErrors {
			loadError = e.Error()
			e = nil
		}
		return &cfg{Config: config, loadError: loadError}, e
	}

	if err != nil {
		return returnErrFct(err)
	}

	if deps.Params.configLoadSecurityAgent {
		if err := pkgconfigsetup.Merge(deps.Params.securityAgentConfigFilePaths, config); err != nil {
			return returnErrFct(err)
		}
		// Directives in security-agent.yaml were invisible to the delegated-auth endpoint
		// scan that ran inside LoadDatadog; re-run it over the merged values.
		pkgconfigsetup.ConfigureDelegatedAuthEndpoints(context.Background(), config, deps.DelegatedAuth)
	}

	return &cfg{Config: config}, nil
}

func (c *cfg) StartTime() time.Time {
	return c.Config.StartTime()
}

// fillFlare add the Configuration files to flares.
func (c *cfg) fillFlare(_ context.Context, fb flaretypes.FlareBuilder) error {
	if mainConfpath := c.ConfigFileUsed(); mainConfpath != "" {
		confDir := filepath.Dir(mainConfpath)

		// zip up the config file that was actually used, if one exists
		fb.CopyFileTo(mainConfpath, filepath.Join("etc", "datadog.yaml")) //nolint:errcheck

		// figure out system-probe file path based on main config path, and use best effort to include
		// system-probe.yaml to the flare
		fb.CopyFileTo(filepath.Join(confDir, "system-probe.yaml"), filepath.Join("etc", "system-probe.yaml")) //nolint:errcheck

		// use best effort to include security-agent.yaml to the flare
		fb.CopyFileTo(filepath.Join(confDir, "security-agent.yaml"), filepath.Join("etc", "security-agent.yaml")) //nolint:errcheck

		// use best effort to include application_monitoring.yaml to the flare
		// application_monitoring.yaml is a file that lets customers configure Datadog SDKs at the level of the host
		fb.CopyFileTo(filepath.Join(confDir, "application_monitoring.yaml"), filepath.Join("etc", "application_monitoring.yaml")) //nolint:errcheck
	}

	if c.loadError != "" {
		fb.Logf("Error loading the configuration: %s", c.loadError) // nolint:errcheck
	}

	for _, path := range c.ExtraConfigFilesUsed() {
		fb.CopyFileTo(path, filepath.Join("etc/extra_conf/", path)) //nolint:errcheck
	}

	yamlData, err := yaml.Marshal(c.AllSettingsWithoutSecrets())
	if err != nil {
		return err
	}
	return fb.AddFile("runtime_config_dump.yaml", yamlData)
}
