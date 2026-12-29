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
	model "github.com/DataDog/agent-payload/v5/sbom"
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

// lastSent holds the last host SBOM sent in full, gzipped, the times of its
// scan and of the last heartbeat, and the error of a failed scan sent last.
var lastSent struct {
	sync.Mutex
	sbom      []byte
	scanned   time.Time
	heartbeat time.Time
	scanErr   error
}

// RecordSent keeps for flares what entity, a host entity the sbom check sent,
// says of the host: a full SBOM, a heartbeat, or a failed scan.
func RecordSent(entity *model.SBOMEntity) {
	scanned := entity.GetGeneratedAt().AsTime()
	failed := entity.GetStatus() == model.SBOMStatus_FAILED
	var data []byte
	if bom := entity.GetCyclonedx(); !failed && bom != nil {
		var err error
		if data, err = gzipSBOM(bom); err != nil {
			log.Errorf("Unable to keep the host SBOM sent for flares: %v", err)
		}
	}

	lastSent.Lock()
	defer lastSent.Unlock()
	switch {
	case failed:
		lastSent.scanErr = fmt.Errorf("the host scan sent last failed: %s", entity.GetError())
	case entity.GetHeartbeat():
		lastSent.heartbeat, lastSent.scanErr = scanned, nil
	case data != nil:
		lastSent.sbom, lastSent.scanned, lastSent.heartbeat, lastSent.scanErr = data, scanned, time.Time{}, nil
	default:
		lastSent.scanErr = nil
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

// ProvideFlare adds the host SBOM the sbom check sent last, where the build
// and the configuration scan the host, and logs its age, failure or absence.
func (p *FlareProvider) ProvideFlare(_ context.Context, fb flaretypes.FlareBuilder) error {
	if !p.Config.GetBool("sbom.enabled") || !p.Config.GetBool("sbom.host.enabled") || collectors.GetHostScanner() == nil {
		return nil
	}

	lastSent.Lock()
	z, scanned, heartbeat, scanErr := lastSent.sbom, lastSent.scanned, lastSent.heartbeat, lastSent.scanErr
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
	if heartbeat.IsZero() {
		_ = fb.Logf("host-sbom.json: scanned at %s", stamp(scanned))
	} else {
		_ = fb.Logf("host-sbom.json: scanned at %s, last heartbeat at %s", stamp(scanned), stamp(heartbeat))
	}
	return fb.AddFileWithoutScrubbing("host-sbom.json", data)
}

// stamp formats t in local time, as the flare log gives its creation time.
func stamp(t time.Time) string {
	return t.Local().Format(time.RFC3339)
}
