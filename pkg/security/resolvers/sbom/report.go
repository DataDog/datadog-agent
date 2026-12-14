// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package sbom holds sbom related files
package sbom

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	cyclonedx_v1_4 "github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	sbompkg "github.com/DataDog/datadog-agent/pkg/sbom"
	sbomtypes "github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom/types"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

// Runtime property names, aliased from pkg/sbom so that the consumers of the
// enriched SBOM agree on them.
const (
	LastAccessProperty    = sbompkg.LastAccessProperty
	HasSetSuidBitProperty = sbompkg.HasSetSuidBitProperty
	RunningAsRootProperty = sbompkg.RunningAsRootProperty

	UsageObservedSinceProperty = sbompkg.UsageObservedSinceProperty
)

// PackagesReport wraps package data and implements the sbom.Report interface
type PackagesReport struct {
	packages      []sbomtypes.Package
	containerID   containerutils.ContainerID
	observedSince time.Time // when the usage of packages started being recorded
}

// NewPackagesReport creates a new PackagesReport from a slice of packages
func NewPackagesReport(packages []sbomtypes.Package, containerID containerutils.ContainerID) *PackagesReport {
	return &PackagesReport{
		packages:    packages,
		containerID: containerID,
	}
}

// ToCycloneDX converts the packages to a CycloneDX BOM with LastAccess properties
func (r *PackagesReport) ToCycloneDX() *cyclonedx_v1_4.Bom {
	components := make([]*cyclonedx_v1_4.Component, 0, len(r.packages))

	for _, pkg := range r.packages {
		// Construct version string with epoch, matching Debian/RPM format: [epoch:]version[-release]
		version := ""
		if pkg.Epoch > 0 {
			version = strconv.Itoa(pkg.Epoch) + ":"
		}
		version += pkg.Version
		if pkg.Release != "" {
			version += "-" + pkg.Release
		}

		// proto3 refuses invalid UTF-8, which a package database can hold.
		name := strings.ToValidUTF8(pkg.Name, "\uFFFD")
		version = strings.ToValidUTF8(version, "\uFFFD")
		purl := "pkg:" + name + "@" + version
		if pkg.Arch != "" {
			purl += "?arch=" + strings.ToValidUTF8(pkg.Arch, "\uFFFD")
		}

		component := &cyclonedx_v1_4.Component{
			Type:    cyclonedx_v1_4.Classification_CLASSIFICATION_LIBRARY,
			Name:    name,
			Version: version,
			Purl:    pointer.Ptr(purl),
		}

		// Always emit LastSeenRunning, "0" for a package unseen since
		// observedSince, when its usage started being recorded. The core-agent
		// merge overwrites only the runtime properties present in the forwarded
		// report, so omitting a zero value would leave a stale timestamp in
		// place when a package-database refresh resets a package's usage.
		lastAccess := "0"
		if !pkg.LastAccess.IsZero() {
			lastAccess = strconv.FormatInt(pkg.LastAccess.Unix(), 10)
		}
		component.Properties = append(component.Properties, &cyclonedx_v1_4.Property{
			Name:  LastAccessProperty,
			Value: pointer.Ptr(lastAccess),
		})

		suidBit := strconv.FormatBool(pkg.SuidBit)
		component.Properties = append(component.Properties, &cyclonedx_v1_4.Property{
			Name:  HasSetSuidBitProperty,
			Value: pointer.Ptr(suidBit),
		})

		runningAsRoot := strconv.FormatBool(pkg.AccessedByRoot)
		component.Properties = append(component.Properties, &cyclonedx_v1_4.Property{
			Name:  RunningAsRootProperty,
			Value: pointer.Ptr(runningAsRoot),
		})

		components = append(components, component)
	}

	bom := &cyclonedx_v1_4.Bom{
		Components: components,
	}

	if !r.observedSince.IsZero() {
		bom.Metadata = &cyclonedx_v1_4.Metadata{
			Properties: []*cyclonedx_v1_4.Property{{
				Name:  UsageObservedSinceProperty,
				Value: pointer.Ptr(strconv.FormatInt(r.observedSince.Unix(), 10)),
			}},
		}
	}

	return bom
}

// ID returns a unique identifier for this report
func (r *PackagesReport) ID() string {
	// Generate ID from container ID
	hash := sha256.Sum256([]byte(r.containerID))
	return hex.EncodeToString(hash[:])
}
