// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !trivy && windows

package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"

	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
	"github.com/DataDog/datadog-agent/pkg/util/winutil"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/yusufpapurcu/wmi"
)

// Win32_QuickFixEngineering WMI class represents a small system-wide update, commonly referred to as a quick-fix engineering
//
//nolint:revive
type Win32_QuickFixEngineering struct {
	Name        string
	Status      string
	HotFixID    string
	Description string
}

// Report describes a SBOM report along with its marshaler
type Report struct {
	KBS      []Win32_QuickFixEngineering
	version  string
	platform string
	family   string
	build    string
	arch     string
}

// ToCycloneDX returns the report as a CycloneDX SBOM
func (r *Report) ToCycloneDX() *cyclonedx_v1_4.Bom {
	var components []*cyclonedx_v1_4.Component

	osProperties := []*cyclonedx_v1_4.Property{
		{
			Name:  "Platform",
			Value: pointer.Ptr(r.platform),
		},
		{
			Name:  "Family",
			Value: pointer.Ptr(r.family),
		}, {
			Name:  "Build",
			Value: pointer.Ptr(r.build),
		},
		{
			Name:  "Architecture",
			Value: pointer.Ptr(r.arch),
		},
	}

	windowsComponent := &cyclonedx_v1_4.Component{
		Type:       cyclonedx_v1_4.Classification_CLASSIFICATION_OPERATING_SYSTEM,
		Name:       "windows",
		Version:    r.version,
		Properties: osProperties,
	}

	components = append(components, windowsComponent)

	for _, kb := range r.KBS {
		components = append(components, &cyclonedx_v1_4.Component{
			Name: kb.HotFixID,
			Type: cyclonedx_v1_4.Classification_CLASSIFICATION_FILE,
		})
	}

	return &cyclonedx_v1_4.Bom{
		Components: components,
	}
}

// ID returns the report identifier, a hash of the operating system and of the
// hotfixes that the SBOM lists. It sorts the hotfixes, whose order varies
// between WMI queries.
func (r *Report) ID() string {
	hotfixes := make([]string, 0, len(r.KBS))
	for _, kb := range r.KBS {
		hotfixes = append(hotfixes, kb.HotFixID)
	}
	slices.Sort(hotfixes)

	hash := sha256.New()
	for _, s := range append([]string{r.version, r.platform, r.family, r.build, r.arch}, hotfixes...) {
		hash.Write([]byte(s))
		hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// Collector defines a host collector
type Collector struct {
	version  string
	platform string
	family   string
	build    string

	resChan chan sbom.ScanResult
	opts    sbom.ScanOptions

	closed bool
	arch   string

	// running holds a token while a WMI query of the hotfixes runs, which can
	// outlive the scan that started it.
	running chan struct{}
}

// Init initialize the host collector
func (c *Collector) Init(cfg config.Component, _ option.Option[workloadmeta.Component]) (err error) {
	c.opts = sbom.ScanOptionsFromConfigForHosts(cfg)
	// The WMI report lists the OS and its hotfixes alone.
	c.opts.Analyzers = []string{"os"}
	c.running = make(chan struct{}, 1)
	if c.version, err = winutil.GetWindowsBuildString(); err != nil {
		return err
	}

	c.platform, c.family, _, err = host.PlatformInformation()
	if err != nil {
		return err
	}

	c.build, err = host.KernelVersion()
	if err != nil {
		return err
	}

	c.arch, err = host.KernelArch()
	if err != nil {
		return err
	}
	return err
}

// wmiQuery runs a WMI query. Tests replace it.
var wmiQuery = wmi.Query

// Scan performs a scan
func (c *Collector) Scan(ctx context.Context, _ sbom.ScanRequest, _ sbom.ScanOptions) sbom.ScanResult {
	kbs, err := c.queryHotfixes(ctx, wmiQuery)
	if err != nil {
		return sbom.ScanResult{
			GenerationMethod: "wmi",
			Error:            err,
		}
	}

	return sbom.ScanResult{
		Report:           &Report{KBS: kbs, version: c.version, platform: c.platform, family: c.family, build: c.build, arch: c.arch},
		GenerationMethod: "wmi",
	}
}

// queryHotfixes returns the hotfixes that query reads from WMI and the error of
// query, or, if ctx ends first, an error that matches the error of ctx, as a
// WMI provider can hang.
func (c *Collector) queryHotfixes(ctx context.Context, query func(string, interface{}, ...interface{}) error) ([]Win32_QuickFixEngineering, error) {
	// select picks at random among ready cases, so this check keeps a scan
	// whose context has ended from starting a query.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	running := c.running
	select {
	case running <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("the WMI query of an earlier scan is still running: %w", ctx.Err())
	}
	var kbs []Win32_QuickFixEngineering
	done := make(chan error, 1)
	go func() {
		defer func() { <-running }()
		done <- query(wmi.CreateQuery(&kbs, ""), &kbs)
	}()
	select {
	case err := <-done:
		return kbs, err
	case <-ctx.Done():
		return nil, fmt.Errorf("the WMI query of the hotfixes is still running: %w", ctx.Err())
	}
}
