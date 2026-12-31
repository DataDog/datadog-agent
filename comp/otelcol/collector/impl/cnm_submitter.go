// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build otlp

package collectorimpl

import (
	"net/http"

	corelog "github.com/DataDog/datadog-agent/comp/core/log/def"
	connectionsforwarder "github.com/DataDog/datadog-agent/comp/forwarder/connectionsforwarder/def"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	"github.com/DataDog/datadog-agent/pkg/process/util/api/headers"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// cnmSubmitter sends the Datadog exporter's CNM payloads through the connections forwarder,
// the same path system-probe's direct sender uses.
type cnmSubmitter struct {
	fwd          connectionsforwarder.Component
	log          corelog.Component
	agentVersion string
}

func newCNMSubmitter(fwd connectionsforwarder.Component, log corelog.Component) *cnmSubmitter {
	v, _ := version.Agent()
	return &cnmSubmitter{fwd: fwd, log: log, agentVersion: v.GetNumber()}
}

// SubmitConnections adds the Agent's version and flavor headers, as system-probe sends them,
// and forwards the payloads.
func (s *cnmSubmitter) SubmitConnections(payloads [][]byte, hdrs http.Header) error {
	hdrs = hdrs.Clone()
	hdrs.Set(headers.ProcessVersionHeader, s.agentVersion)
	hdrs.Set(headers.PayloadSource, flavor.GetFlavor())
	ptrs := make([]*[]byte, len(payloads))
	for i := range payloads {
		ptrs[i] = &payloads[i]
	}
	responses, err := s.fwd.SubmitConnectionChecks(transaction.NewBytesPayloadsWithoutMetaData(ptrs), hdrs)
	if err != nil || responses == nil {
		return err
	}
	// The channel is buffered for every response; drain it only to report failures.
	go func() {
		for r := range responses {
			if r.Err != nil {
				s.log.Warnf("CNM payload to %s failed: %v", r.Domain, r.Err)
			} else if r.StatusCode >= 400 {
				s.log.Warnf("CNM payload to %s rejected with status %d", r.Domain, r.StatusCode)
			}
		}
	}()
	return nil
}
