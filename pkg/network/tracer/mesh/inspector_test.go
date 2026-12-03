// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package mesh

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/ebpf/uprobes"
	usmutils "github.com/DataDog/datadog-agent/pkg/network/usm/utils"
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

// TestBinaryInspectorOffsetMatchesNativeOnSeparateCodePIE guards against
// double-subtracting (p_vaddr - p_offset) on PIE binaries with separate code
// segments (where .text section Addr != Offset, as in Envoy and ztunnel).
func TestBinaryInspectorOffsetMatchesNativeOnSeparateCodePIE(t *testing.T) {
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("C compiler (cc) not available")
	}
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "pie.c")
	binPath := filepath.Join(dir, "pie")
	src := `
__attribute__((noinline)) int SSL_read(void *ssl, void *buf, int n) { (void)ssl; (void)buf; return n; }
__attribute__((noinline)) int aws_lc_0_46_0_EVP_AEAD_CTX_seal(void *ctx) { (void)ctx; return 1; }
int main(void) { return SSL_read(0, 0, 0) + aws_lc_0_46_0_EVP_AEAD_CTX_seal(0); }
`
	require.NoError(t, os.WriteFile(srcPath, []byte(src), 0o600))
	cmd := exec.Command("cc", "-O1", "-fPIE", "-pie", "-Wl,-z,separate-code", "-o", binPath, srcPath)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "compile PIE test binary: %s", string(out))

	fpath := usmutils.FilePath{HostPath: binPath}
	reqs := map[int][]uprobes.SymbolRequest{
		0: {{Name: "SSL_read"}},
	}

	nativeRes, err := (&uprobes.NativeBinaryInspector{}).Inspect(fpath, reqs)
	require.NoError(t, err)
	require.NoError(t, nativeRes[0].Error)

	meshRes, err := (&BinaryInspector{}).Inspect(fpath, map[int][]uprobes.SymbolRequest{
		0: {
			{Name: "SSL_read"},
			{Name: "EVP_AEAD_CTX_seal"},
		},
	})
	require.NoError(t, err)
	require.NoError(t, meshRes[0].Error)

	assert.Equal(t, nativeRes[0].SymbolMap["SSL_read"].EntryLocation, meshRes[0].SymbolMap["SSL_read"].EntryLocation,
		"BinaryInspector must match NativeBinaryInspector file offset on separate-code PIE binaries")
	assert.NotZero(t, meshRes[0].SymbolMap["EVP_AEAD_CTX_seal"].EntryLocation)
}
