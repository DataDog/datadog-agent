// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package util

import (
	"errors"
	"fmt"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
)

func TestLoadFallingBackWithoutTLSServerKeyExchange(t *testing.T) {
	rejected := &ebpf.VerifierError{Cause: errors.New("socket__classifier_tls_server_flight: too many instructions")}
	unrelated := errors.New("map creation failed")

	// load records the walk setting of each attempt and fails while fail says so.
	type attempts struct{ walk []bool }
	loader := func(c *config.Config, a *attempts, fail func(walk bool) error) func() (int, func(), error) {
		return func() (int, func(), error) {
			a.walk = append(a.walk, c.EnableTLSServerKeyExchange)
			if err := fail(c.EnableTLSServerKeyExchange); err != nil {
				return 0, nil, err
			}
			return 1, func() {}, nil
		}
	}

	t.Run("Loads-With-The-Walk", func(t *testing.T) {
		c := &config.Config{EnableTLSServerKeyExchange: true}
		var a attempts
		m, closeFn, err := LoadFallingBackWithoutTLSServerKeyExchange(c, "test", loader(c, &a, func(bool) error { return nil }))
		require.NoError(t, err)
		assert.Equal(t, 1, m)
		assert.NotNil(t, closeFn)
		assert.Equal(t, []bool{true}, a.walk)
		assert.True(t, c.EnableTLSServerKeyExchange)
	})

	t.Run("Rejected-Walk-Retries-Without-It", func(t *testing.T) {
		c := &config.Config{EnableTLSServerKeyExchange: true}
		var a attempts
		m, _, err := LoadFallingBackWithoutTLSServerKeyExchange(c, "test", loader(c, &a, func(walk bool) error {
			if walk {
				return rejected
			}
			return nil
		}))
		require.NoError(t, err)
		assert.Equal(t, 1, m)
		assert.Equal(t, []bool{true, false}, a.walk)
		assert.False(t, c.EnableTLSServerKeyExchange, "the walk stays off once it failed")
	})

	t.Run("Failing-Without-The-Walk-Too", func(t *testing.T) {
		c := &config.Config{EnableTLSServerKeyExchange: true}
		var a attempts
		other := errors.New("perf buffer creation failed")
		_, closeFn, err := LoadFallingBackWithoutTLSServerKeyExchange(c, "test", loader(c, &a, func(walk bool) error {
			if walk {
				return rejected
			}
			return other
		}))
		require.ErrorIs(t, err, other)
		var ve *ebpf.VerifierError
		assert.False(t, errors.As(err, &ve), "the first attempt's verifier error must not be wrapped")
		assert.Nil(t, closeFn)
		assert.Equal(t, []bool{true, false}, a.walk)
		assert.True(t, c.EnableTLSServerKeyExchange, "turned back on for the next tracer type")
	})

	t.Run("Error-Naming-The-Walk-Program-Retries", func(t *testing.T) {
		c := &config.Config{EnableTLSServerKeyExchange: true}
		var a attempts
		named := fmt.Errorf("loading program %s: %w", probes.ProtocolClassifierTLSServerFlightSocketFilter, unix.E2BIG)
		_, _, err := LoadFallingBackWithoutTLSServerKeyExchange(c, "test", loader(c, &a, func(walk bool) error {
			if walk {
				return named
			}
			return nil
		}))
		require.NoError(t, err)
		assert.Equal(t, []bool{true, false}, a.walk)
		assert.False(t, c.EnableTLSServerKeyExchange)
	})

	t.Run("Unrelated-Error-Is-Not-Retried", func(t *testing.T) {
		c := &config.Config{EnableTLSServerKeyExchange: true}
		var a attempts
		_, _, err := LoadFallingBackWithoutTLSServerKeyExchange(c, "test", loader(c, &a, func(bool) error { return unrelated }))
		require.ErrorIs(t, err, unrelated)
		assert.Equal(t, []bool{true}, a.walk)
		assert.True(t, c.EnableTLSServerKeyExchange)
	})

	t.Run("Walk-Off-Is-Not-Retried", func(t *testing.T) {
		c := &config.Config{EnableTLSServerKeyExchange: false}
		var a attempts
		_, _, err := LoadFallingBackWithoutTLSServerKeyExchange(c, "test", loader(c, &a, func(bool) error { return rejected }))
		require.ErrorIs(t, err, rejected)
		assert.Equal(t, []bool{false}, a.walk)
	})
}
