// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package util

import (
	"errors"
	"fmt"
	"strings"

	"github.com/cilium/ebpf"

	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// LoadFallingBackWithoutTLSServerKeyExchange runs load, and when it fails with the TLS server flight walk on, in a
// way the walk can cause (see tlsServerFlightRejected), turns it off in c and runs it again. The walk is optional, so
// a kernel whose verifier rejects its program shouldn't cost the tracer or move it to another tracer type. Other
// failures return as they are, so they aren't loaded twice. If load fails without the walk too, it is turned back on
// for the next tracer type to try.
func LoadFallingBackWithoutTLSServerKeyExchange[M any](c *config.Config, name string, load func() (M, func(), error)) (M, func(), error) {
	m, closeFn, err := load()
	if err == nil || !c.EnableTLSServerKeyExchange || !tlsServerFlightRejected(err) {
		return m, closeFn, err
	}
	log.Warnf("%s tracer failed to load with the TLS ServerKeyExchange walk, loading without it until system-probe restarts: %s", name, err)
	c.EnableTLSServerKeyExchange = false
	m, closeFn, retryErr := load()
	if retryErr != nil {
		c.EnableTLSServerKeyExchange = true
		var zero M
		// Only the retry's error is wrapped, so a rejection of the walk program doesn't make the caller treat
		// the retry's failure as a verifier error.
		return zero, nil, fmt.Errorf("%w (with the TLS ServerKeyExchange walk: %v)", retryErr, err)
	}
	return m, closeFn, nil
}

// tlsServerFlightRejected tells whether a load failure can come from the walk program: a verifier error, whose
// message may not name the program it rejected, or an error that names the program.
func tlsServerFlightRejected(err error) bool {
	var ve *ebpf.VerifierError
	return errors.As(err, &ve) || strings.Contains(err.Error(), string(probes.ProtocolClassifierTLSServerFlightSocketFilter))
}
