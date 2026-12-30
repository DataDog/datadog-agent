// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

// Package demultiplexerendpointimpl component provides the /dogstatsd-contexts-dump and /dogstatsd-contexts-top API endpoints that can register via Fx value groups.
package demultiplexerendpointimpl

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"golang.org/x/sync/singleflight"

	demultiplexerComp "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/def"
	api "github.com/DataDog/datadog-agent/comp/api/api/def"
	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	dogstatsdconfig "github.com/DataDog/datadog-agent/comp/dogstatsd/config"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
	"github.com/DataDog/datadog-agent/pkg/zstd"
)

var errDogstatsdOnDataPlane = errors.New("DogStatsD traffic is being served by the Agent Data Plane; run DogStatsD diagnostic commands against the agent-data-plane process instead")

type contextDumper interface {
	DumpDogstatsdContexts(io.Writer) error
}

// Requires defines the dependencies for the demultiplexerendpoint component
type Requires struct {
	Log           log.Component
	Config        config.Component
	Demultiplexer demultiplexerComp.Component
}

type demultiplexerEndpoint struct {
	demux                contextDumper
	runPath              string
	dogstatsdOnDataPlane bool
	log                  log.Component
	dumpGroup            singleflight.Group
	topGroup             singleflight.Group
}

// Provides defines the output of the demultiplexerendpoint component
type Provides struct {
	Endpoint    api.AgentEndpointProvider
	TopEndpoint api.AgentEndpointProvider
}

// NewComponent creates a new demultiplexerendpoint component
func NewComponent(reqs Requires) Provides {
	endpoint := demultiplexerEndpoint{
		demux:                reqs.Demultiplexer,
		runPath:              reqs.Config.GetString("run_path"),
		dogstatsdOnDataPlane: dogstatsdconfig.NewConfig(reqs.Config).EnabledDataPlane(),
		log:                  reqs.Log,
	}

	return Provides{
		Endpoint:    api.NewAgentEndpointProvider(endpoint.dumpDogstatsdContexts, "/dogstatsd-contexts-dump", "POST"),
		TopEndpoint: api.NewAgentEndpointProvider(endpoint.topDogstatsdContexts, "/dogstatsd-contexts-top", "POST"),
	}
}

func (demuxendpoint *demultiplexerEndpoint) dumpDogstatsdContexts(w http.ResponseWriter, _ *http.Request) {
	if demuxendpoint.dogstatsdOnDataPlane {
		httputils.SetJSONError(w, errDogstatsdOnDataPlane, http.StatusNotFound)
		return
	}

	path, err := demuxendpoint.writeDogstatsdContexts()
	if err != nil {
		httputils.SetJSONError(w, demuxendpoint.log.Errorf("Failed to create dogstatsd contexts dump: %v", err), 500)
		return
	}

	resp, err := json.Marshal(path)
	if err != nil {
		httputils.SetJSONError(w, demuxendpoint.log.Errorf("Failed to serialize response: %v", err), 500)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(resp)
}

func (demuxendpoint *demultiplexerEndpoint) writeDogstatsdContexts() (string, error) {
	finalPath := filepath.Join(demuxendpoint.runPath, "dogstatsd_contexts.json.zstd")

	result, err, _ := demuxendpoint.dumpGroup.Do(finalPath, func() (any, error) {
		return demuxendpoint.writeDogstatsdContextsFile(finalPath)
	})
	if err != nil {
		return "", err
	}

	return result.(string), nil
}

func (demuxendpoint *demultiplexerEndpoint) writeDogstatsdContextsFile(finalPath string) (string, error) {
	tempPath, err := demuxendpoint.writeDogstatsdContextsTemp()
	if err != nil {
		return "", err
	}
	defer os.Remove(tempPath)

	if err := os.Rename(tempPath, finalPath); err != nil {
		return "", err
	}

	return finalPath, nil
}

// writeDogstatsdContextsTemp writes a zstd-compressed context dump to a new temp file in the run path.
func (demuxendpoint *demultiplexerEndpoint) writeDogstatsdContextsTemp() (string, error) {
	f, err := os.CreateTemp(demuxendpoint.runPath, "dogstatsd_contexts-*.tmp")
	if err != nil {
		return "", err
	}
	tempPath := f.Name()

	c, err := zstd.NewWriter(f)
	if err != nil {
		_ = f.Close()
		os.Remove(tempPath)
		return "", err
	}
	w := bufio.NewWriter(c)

	for _, err := range []error{demuxendpoint.demux.DumpDogstatsdContexts(w), w.Flush(), c.Close(), f.Close()} {
		if err != nil {
			os.Remove(tempPath)
			return "", err
		}
	}

	return tempPath, nil
}
