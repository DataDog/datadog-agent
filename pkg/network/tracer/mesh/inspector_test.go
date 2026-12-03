// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package mesh

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMatchCanonicalSymbol(t *testing.T) {
	exactEnvoy := map[string]struct{}{
		"SSL_read":         {},
		"SSL_write":        {},
		"SSL_do_handshake": {},
	}
	exactZtunnel := map[string]struct{}{
		"EVP_AEAD_CTX_seal":         {},
		"EVP_AEAD_CTX_seal_scatter": {},
		"EVP_AEAD_CTX_open":         {},
	}

	tests := []struct {
		name        string
		sym         string
		exact       map[string]struct{}
		aead        map[string]struct{}
		wantCanon   string
		wantMatched bool
	}{
		{
			name:        "envoy exact SSL_read",
			sym:         "SSL_read",
			exact:       exactEnvoy,
			wantCanon:   "SSL_read",
			wantMatched: true,
		},
		{
			name:        "envoy unrelated symbol",
			sym:         "SSL_read_ex",
			exact:       exactEnvoy,
			wantMatched: false,
		},
		{
			name:        "ztunnel aws-lc 0.46.0 seal",
			sym:         "aws_lc_0_46_0_EVP_AEAD_CTX_seal",
			exact:       exactZtunnel,
			aead:        exactZtunnel,
			wantCanon:   "EVP_AEAD_CTX_seal",
			wantMatched: true,
		},
		{
			name:        "ztunnel aws-lc future version seal_scatter",
			sym:         "aws_lc_1_12_3_EVP_AEAD_CTX_seal_scatter",
			exact:       exactZtunnel,
			aead:        exactZtunnel,
			wantCanon:   "EVP_AEAD_CTX_seal_scatter",
			wantMatched: true,
		},
		{
			name:        "ztunnel aws-lc open",
			sym:         "aws_lc_0_46_0_EVP_AEAD_CTX_open",
			exact:       exactZtunnel,
			aead:        exactZtunnel,
			wantCanon:   "EVP_AEAD_CTX_open",
			wantMatched: true,
		},
		{
			name:        "ztunnel open_gather explicitly excluded",
			sym:         "aws_lc_0_46_0_EVP_AEAD_CTX_open_gather",
			exact:       exactZtunnel,
			aead:        exactZtunnel,
			wantMatched: false,
		},
		{
			name:        "ztunnel tls-boring unprefixed seal",
			sym:         "EVP_AEAD_CTX_seal",
			exact:       exactZtunnel,
			aead:        exactZtunnel,
			wantCanon:   "EVP_AEAD_CTX_seal",
			wantMatched: true,
		},
		{
			name:        "ztunnel non-matching prefix rejected",
			sym:         "custom_EVP_AEAD_CTX_seal",
			exact:       exactZtunnel,
			aead:        exactZtunnel,
			wantMatched: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			canon, ok := matchCanonicalSymbol(tc.sym, tc.exact, tc.aead)
			assert.Equal(t, tc.wantMatched, ok)
			assert.Equal(t, tc.wantCanon, canon)
		})
	}
}
