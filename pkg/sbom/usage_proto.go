// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sbom

import (
	"fmt"
	"math"

	sbompb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
)

// UsageToProto returns r as system-probe sends it.
func UsageToProto(r *usage.Report) *sbompb.SBOMUsage {
	m := &sbompb.SBOMUsage{
		Version:       usage.Version,
		Keys:          r.Keys,
		LastSeen:      r.LastSeen,
		Flags:         r.Flags,
		ObservedSince: r.ObservedSince,
		Truncated:     r.Truncated,
		KeyKind:       uint32(r.KeyKind),
		ImageID:       r.ImageID,
		ContainerIDs:  r.ContainerIDs,
	}
	for _, rep := range r.Replaced {
		m.Replaced = append(m.Replaced, &sbompb.SBOMReplacedBuild{
			Key:          rep.Key,
			ReplacedAt:   rep.ReplacedAt,
			LastSeen:     rep.LastSeen,
			Flags:        uint32(rep.Flags),
			StillRunning: rep.StillRunning,
		})
	}
	return m
}

// UsageFromProto returns the report m holds, and an error for a report of
// another version or one that fails validation.
func UsageFromProto(m *sbompb.SBOMUsage) (*usage.Report, error) {
	if m.GetVersion() != usage.Version {
		return nil, fmt.Errorf("usage report of version %d, want %d", m.GetVersion(), usage.Version)
	}
	if m.GetKeyKind() > math.MaxUint8 {
		return nil, fmt.Errorf("usage report: key kind %d", m.GetKeyKind())
	}
	r := &usage.Report{
		Keys:          m.GetKeys(),
		LastSeen:      m.GetLastSeen(),
		Flags:         m.GetFlags(),
		ObservedSince: m.GetObservedSince(),
		Truncated:     m.GetTruncated(),
		KeyKind:       usage.KeyKind(m.GetKeyKind()),
		ImageID:       m.GetImageID(),
		ContainerIDs:  m.GetContainerIDs(),
	}
	for _, rep := range m.GetReplaced() {
		if rep.GetFlags() > math.MaxUint8 {
			return nil, fmt.Errorf("usage report: replaced build with flags %#x", rep.GetFlags())
		}
		r.Replaced = append(r.Replaced, usage.Replaced{
			Key:          rep.GetKey(),
			ReplacedAt:   rep.GetReplacedAt(),
			LastSeen:     rep.GetLastSeen(),
			Flags:        uint8(rep.GetFlags()),
			StillRunning: rep.GetStillRunning(),
		})
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return r, nil
}
