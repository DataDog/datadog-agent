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

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"google.golang.org/protobuf/proto"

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
// the host, for flares: its SBOM, as gzipped CycloneDX protobuf that lastSBOM
// turns into JSON, or the error to report in its place.
var lastScan struct {
	sync.Mutex
	sbom []byte
	err  error
}

// recordScan keeps the outcome of result, a host scan, for flares. When it
// can't encode the SBOM, it keeps an error in its place and returns the cause.
func recordScan(result sbom.ScanResult) error {
	var data []byte
	var err, kept error
	if result.Error != nil {
		kept = fmt.Errorf("the last host scan failed: %w", result.Error)
	} else if data, err = gzipSBOM(result.Report.ToCycloneDX()); err != nil {
		kept = fmt.Errorf("unable to keep the SBOM of the last host scan: %w", err)
	}
	lastScan.Lock()
	lastScan.sbom, lastScan.err = data, kept
	lastScan.Unlock()
	return err
}

// gzipSBOM returns bom as gzipped protobuf.
func gzipSBOM(bom *cyclonedx_v1_4.Bom) ([]byte, error) {
	data, err := proto.Marshal(bom)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return bytes.Clone(b.Bytes()), nil
}

// lastSBOM returns the SBOM that recordScan kept last, as CycloneDX JSON, or
// the error it kept in its place. Both are nil before the first scan ends.
func lastSBOM() ([]byte, error) {
	lastScan.Lock()
	z, keptErr := lastScan.sbom, lastScan.err
	lastScan.Unlock()
	if keptErr != nil {
		return nil, keptErr
	}
	if z == nil {
		return nil, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(z))
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(zr)
	if err != nil {
		return nil, err
	}
	var bom cyclonedx_v1_4.Bom
	if err := proto.Unmarshal(data, &bom); err != nil {
		return nil, err
	}
	return json.MarshalIndent(&bom, "", "  ")
}

// ProvideFlare adds the host SBOM of the last scan that the scanner's queue
// ran, at startup or on the hourly refresh, or returns the error of that scan
// or of the encoding of its SBOM. Before the first one ends, it scans the
// host, for up to 10 seconds, where the build has a host collector.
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
