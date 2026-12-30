// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package network

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
)

func TestFromCertValidity(t *testing.T) {
	var validity netebpf.CertValidity
	// the parser stores four-digit years, from a UTCTime (1960 here) or a GeneralizedTime (2051)
	copy(validity.Before[:], "19600101000000")
	copy(validity.After[:], "20510101123456")
	var cv CertValidity
	cv.FromCertValidity(&validity)
	assert.Equal(t, time.Date(1960, time.January, 1, 0, 0, 0, 0, time.UTC), cv.NotBefore)
	assert.Equal(t, time.Date(2051, time.January, 1, 12, 34, 56, 0, time.UTC), cv.NotAfter)

	// a date the parser couldn't read is empty and stays the zero time
	cv = CertValidity{}
	cv.FromCertValidity(&netebpf.CertValidity{})
	assert.True(t, cv.NotBefore.IsZero())
	assert.True(t, cv.NotAfter.IsZero())
}
