// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package host

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/config"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/scanner"
)

// FlareProvider adds a host SBOM to the flare.
type FlareProvider struct {
	Config config.Component
}

// lastScan holds the outcome of the last scan that the scanner's queue ran on
// the host, for flares: its SBOM, as gzipped CycloneDX JSON, or its error.
var lastScan struct {
	sync.Mutex
	sbom []byte
	err  error
}

// recordScan keeps the outcome of result, a host scan, for flares.
func recordScan(result sbom.ScanResult) error {
	if result.Error != nil {
		lastScan.Lock()
		lastScan.sbom, lastScan.err = nil, result.Error
		lastScan.Unlock()
		return nil
	}
	data, err := json.MarshalIndent(result.Report.ToCycloneDX(), "", "  ")
	if err != nil {
		return err
	}
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	if _, err := zw.Write(data); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	lastScan.Lock()
	lastScan.sbom, lastScan.err = b.Bytes(), nil
	lastScan.Unlock()
	return nil
}

// lastSBOM returns the SBOM that recordScan kept last, as CycloneDX JSON, or
// the error of the last scan. Both are nil before the first scan ends.
func lastSBOM() ([]byte, error) {
	lastScan.Lock()
	z, scanErr := lastScan.sbom, lastScan.err
	lastScan.Unlock()
	if scanErr != nil {
		return nil, fmt.Errorf("the last host scan failed: %w", scanErr)
	}
	if z == nil {
		return nil, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(z))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(zr)
}

// ProvideFlare adds the host SBOM of the last scan that the scanner's queue
// ran, at startup or on the hourly refresh, or returns the error of that
// scan. Before the first one ends, it scans the host, for up to 10 seconds.
func (p *FlareProvider) ProvideFlare(ctx context.Context, fb flaretypes.FlareBuilder) error {
	if !p.Config.GetBool("sbom.host.enabled") {
		return nil
	}

	data, err := lastSBOM()
	if err != nil {
		return err
	}
	if data != nil {
		return fb.AddFileWithoutScrubbing("host-sbom.json", data)
	}

	globalScanner := scanner.GetGlobalScanner()
	if globalScanner == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, time.Second*10)
	defer cancel()

	scanRequest := NewHostScanRequest()
	collector := globalScanner.GetCollector(scanRequest.Collector())
	if collector == nil {
		return nil
	}
	scanResult := globalScanner.PerformScan(ctx, scanRequest, collector)
	if scanResult.Error != nil {
		return scanResult.Error
	}

	cycloneDX := scanResult.Report.ToCycloneDX()
	jsonContent, err := json.MarshalIndent(cycloneDX, "", "  ")
	if err != nil {
		return err
	}

	return fb.AddFileWithoutScrubbing("host-sbom.json", jsonContent)
}
