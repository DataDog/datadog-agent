// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package demultiplexerendpointimpl

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/DataDog/datadog-agent/pkg/aggregator/dogstatsdtop"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
	"github.com/DataDog/datadog-agent/pkg/zstd"
)

const (
	defaultTopMetrics = 10
	defaultTopTags    = 5
	maxTopMetrics     = 50
	maxTopTags        = 20
)

type topResponse struct {
	CapturedAt time.Time `json:"captured_at"`
	dogstatsdtop.Summary
}

func (demuxendpoint *demultiplexerEndpoint) topDogstatsdContexts(w http.ResponseWriter, r *http.Request) {
	if demuxendpoint.dogstatsdOnDataPlane {
		httputils.SetJSONError(w, errDogstatsdOnDataPlane, http.StatusNotFound)
		return
	}

	numMetrics, err := boundedQueryInt(r, "num_metrics", defaultTopMetrics, maxTopMetrics)
	if err != nil {
		httputils.SetJSONError(w, err, http.StatusBadRequest)
		return
	}
	numTags, err := boundedQueryInt(r, "num_tags", defaultTopTags, maxTopTags)
	if err != nil {
		httputils.SetJSONError(w, err, http.StatusBadRequest)
		return
	}

	counts, err := demuxendpoint.countDogstatsdContexts()
	if err != nil {
		httputils.SetJSONError(w, demuxendpoint.log.Errorf("Failed to read dogstatsd contexts: %v", err), http.StatusInternalServerError)
		return
	}

	resp, err := json.Marshal(topResponse{
		CapturedAt: time.Now().UTC(),
		Summary:    counts.Summarize(dogstatsdtop.Options{NumMetrics: numMetrics, NumTags: numTags, Strict: true}),
	})
	if err != nil {
		httputils.SetJSONError(w, demuxendpoint.log.Errorf("Failed to serialize response: %v", err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(resp)
}

// countDogstatsdContexts dumps to a temp file first so decoding never blocks the sampler workers.
func (demuxendpoint *demultiplexerEndpoint) countDogstatsdContexts() (*dogstatsdtop.Counts, error) {
	result, err, _ := demuxendpoint.topGroup.Do("top", func() (any, error) {
		tempPath, err := demuxendpoint.writeDogstatsdContextsTemp()
		if err != nil {
			return nil, err
		}
		defer os.Remove(tempPath)

		f, err := os.Open(tempPath)
		if err != nil {
			return nil, err
		}
		defer f.Close()

		r, err := zstd.NewReader(f)
		if err != nil {
			return nil, err
		}
		defer r.Close()

		return dogstatsdtop.Read(bufio.NewReader(r))
	})
	if err != nil {
		return nil, err
	}
	return result.(*dogstatsdtop.Counts), nil
}

func boundedQueryInt(r *http.Request, name string, def, maxValue int) (int, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 1 || v > maxValue {
		return 0, fmt.Errorf("%s must be an integer between 1 and %d", name, maxValue)
	}
	return v, nil
}
