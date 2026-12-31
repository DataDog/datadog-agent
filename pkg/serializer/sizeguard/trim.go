// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sizeguard

import (
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
)

type ladderResult struct {
	// body is the trimmed payload with its "_trimmed" marker, or nil when the ladder can't make
	// the payload fit.
	body       []byte
	records    []TrimRecord
	mismatches int
}

// runLadder applies the steps of ladder to p, in order, until the payload with its "_trimmed"
// marker fits budget. body is the current marshalled payload.
//
// Compact JSON size is additive, so the size after each step is predicted from the saving the step
// reports, without marshalling. The payload is marshalled when the prediction fits, which checks
// it. When the marshalled size differs, the mismatch is counted and the ladder goes on from the
// real size. Trimming is one-way: a step that was applied is never undone.
func runLadder(p marshaler.TypedJSONMarshaler, ladder []TrimStep, body []byte, budget int) (ladderResult, error) {
	var res ladderResult
	size := len(body)
	for _, step := range ladder {
		if step.Apply == nil {
			return res, fmt.Errorf("trim step %q has no Apply function", step.Name)
		}
		saved, items, err := step.Apply()
		if err != nil {
			return res, fmt.Errorf("trim step %q: %w", step.Name, err)
		}
		if saved == 0 && items == 0 {
			// The step removed nothing, for example a cap already met: recording it would only
			// make the marker larger. The size is unchanged, so the payload still doesn't fit.
			continue
		}
		size -= saved
		res.records = append(res.records, TrimRecord{
			Step:   step.Name,
			Action: step.Action,
			Bytes:  saved,
			Items:  items,
			Reason: trimReasonSize,
		})
		markerSize, err := trimmedMarkerSize(res.records, size <= len("{}"))
		if err != nil {
			return res, err
		}
		if size+markerSize > budget {
			continue
		}
		out, err := p.MarshalJSON()
		if err != nil {
			return res, fmt.Errorf("marshal trimmed payload: %w", err)
		}
		if len(out) != size {
			res.mismatches++
			size = len(out)
			if markerSize, err = trimmedMarkerSize(res.records, isEmptyObject(out)); err != nil {
				return res, err
			}
		}
		if size+markerSize <= budget {
			res.body, err = appendMemberOwned(out, trimmedKey, res.records)
			return res, err
		}
	}
	if len(res.records) == 0 {
		return res, nil
	}
	// The predictions never fit. A step may have overestimated its saving: check the real size once.
	out, err := p.MarshalJSON()
	if err != nil {
		return res, fmt.Errorf("marshal trimmed payload: %w", err)
	}
	if len(out) != size {
		res.mismatches++
	}
	markerSize, err := trimmedMarkerSize(res.records, isEmptyObject(out))
	if err != nil {
		return res, err
	}
	if len(out)+markerSize <= budget {
		res.body, err = appendMemberOwned(out, trimmedKey, res.records)
	}
	return res, err
}
