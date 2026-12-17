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

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/comp/core/config"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	"github.com/DataDog/datadog-agent/pkg/sbom/collectors"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// FlareProvider adds to flares the host SBOM that the sbom check sent last.
type FlareProvider struct {
	Config config.Component
}

// lastSent holds the last host SBOM sent in full, as gzipped CycloneDX
// protobuf, and the error of the last host scan sent, when it failed.
var lastSent struct {
	sync.Mutex
	sbom    []byte
	scanErr error
}

// RecordSent keeps for flares bom, a host SBOM sent in full, or scanErr, the
// error of a failed host scan, which a heartbeat (neither) or a bom clears.
func RecordSent(bom *cyclonedx_v1_4.Bom, scanErr error) {
	var data []byte
	if scanErr == nil && bom != nil {
		var err error
		if data, err = gzipSBOM(bom); err != nil {
			log.Errorf("Unable to keep the host SBOM sent for flares: %v", err)
		}
	}

	lastSent.Lock()
	defer lastSent.Unlock()
	switch {
	case scanErr != nil:
		lastSent.scanErr = fmt.Errorf("the host scan sent last failed: %w", scanErr)
	case data == nil:
		lastSent.scanErr = nil
	default:
		lastSent.sbom, lastSent.scanErr = data, nil
	}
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

// decodeSBOM returns the SBOM that gzipSBOM encoded into z, indented as
// encoding/json renders the cyclonedx_v1_4 message.
func decodeSBOM(z []byte) ([]byte, error) {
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

// ProvideFlare adds the host SBOM the sbom check sent last, where the build and
// the configuration scan the host, and logs why it is stale or missing.
func (p *FlareProvider) ProvideFlare(_ context.Context, fb flaretypes.FlareBuilder) error {
	if !p.Config.GetBool("sbom.enabled") || !p.Config.GetBool("sbom.host.enabled") || collectors.GetHostScanner() == nil {
		return nil
	}

	lastSent.Lock()
	z, scanErr := lastSent.sbom, lastSent.scanErr
	lastSent.Unlock()

	if scanErr != nil {
		_ = fb.Logf("host-sbom.json: %v", scanErr)
	}
	if z == nil {
		_ = fb.Logf("host-sbom.json: the first host SBOM has yet to go out")
		return nil
	}
	data, err := decodeSBOM(z)
	if err != nil {
		return err
	}
	return fb.AddFileWithoutScrubbing("host-sbom.json", data)
}
