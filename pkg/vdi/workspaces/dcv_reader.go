// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

const maxDCVRequestBody = 256

// DCVReadRequest describes a bounded read from the fixed server.log.
type DCVReadRequest struct {
	Offset   int64 `json:"offset"`
	Limit    int64 `json:"limit"`
	SkipLine bool  `json:"skip_line"`
}

// Valid reports whether the offset and limit are safe to request.
func (req DCVReadRequest) Valid() bool {
	return req.Offset >= 0 && req.Limit >= 0 && req.Limit <= maxDCVRead
}

// ScanDCVLog frames a bounded read and retains only allowlisted records and gap markers.
func ScanDCVLog(data []byte, skipLine bool) (consumed int64, pending int, lines []DCVLine) {
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			return consumed, len(data), lines
		}
		line := data[:i+1]
		data = data[i+1:]
		consumed += int64(len(line))
		if skipLine {
			skipLine = false
			continue
		}
		record, err := ParseDCVServerLogLine(line)
		switch {
		case err == nil:
			lines = append(lines, DCVLine{Record: &record})
		case errors.Is(err, ErrIgnoredDCVRecord):
		default:
			if len(lines) == 0 || lines[len(lines)-1].Skipped == 0 {
				lines = append(lines, DCVLine{})
			}
			marker := &lines[len(lines)-1]
			marker.Skipped++
			if build := dcvBuild(line); build != "" {
				marker.Build = build
			}
		}
	}
}

// ReadDCVChunk reads only the requested range within the supplied file size.
func ReadDCVChunk(r io.ReaderAt, file string, size int64, req DCVReadRequest) (DCVLogChunk, error) {
	if !req.Valid() || size < 0 || file == "" || len(file) > maxDCVFileID {
		return DCVLogChunk{}, ErrDCVRead
	}
	chunk := DCVLogChunk{File: file, Size: size}
	if req.Limit == 0 || req.Offset >= size {
		return chunk, nil
	}
	data := make([]byte, min(req.Limit, size-req.Offset))
	n, err := r.ReadAt(data, req.Offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return DCVLogChunk{}, ErrDCVRead
	}
	chunk.Consumed, chunk.Pending, chunk.Lines = ScanDCVLog(data[:n], req.SkipLine)
	return chunk, nil
}

// ServeDCVRead handles one request without including source values in error responses.
func ServeDCVRead(read func(DCVReadRequest) (DCVLogChunk, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxDCVRequestBody))
		dec.DisallowUnknownFields()
		var req *DCVReadRequest
		if err := dec.Decode(&req); err != nil || req == nil || !req.Valid() || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "invalid DCV read request", http.StatusBadRequest)
			return
		}
		chunk, err := read(*req)
		if err != nil {
			http.Error(w, "DCV log unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(chunk)
	}
}
