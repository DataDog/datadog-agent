// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package safenvsdm_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/safenvsdm"
)

// TestRealNVSDMWithFakeUMAD exercises the real libnvsdm.so.1 against the
// test-only libibumad.so.3 (fakeumad) in a subprocess with LD_LIBRARY_PATH set
// to the fakeumad directory. Skipped when NVSDM_LIB_PATH is not provided
// (e.g., on arm64 where NVIDIA does not publish libnvsdm, or until libnvsdm is
// mirrored in ADMS).
func TestRealNVSDMWithFakeUMAD(t *testing.T) {
	nvsdmPath := os.Getenv("NVSDM_LIB_PATH")
	if nvsdmPath == "" {
		t.Skip("NVSDM_LIB_PATH not set; skipping real libnvsdm integration test")
	}

	if os.Getenv("NVSDM_INTEGRATION_CHILD") == "1" {
		lib, err := safenvsdm.NewLib(safenvsdm.WithLibPath(nvsdmPath))
		require.NoError(t, err)
		defer func() { _ = lib.Finalize() }()

		require.NoError(t, lib.Initialize())
		err = lib.DiscoverTopology("mlx5_0", 1)
		if wantErr := os.Getenv("FAKEUMAD_EXPECT_CODE"); wantErr != "" {
			require.Error(t, err)
			switch wantErr {
			case "13":
				assert.True(t, errors.Is(err, &safenvsdm.NVSDMError{Code: safenvsdm.ErrorUMADInit}))
			case "15":
				assert.True(t, errors.Is(err, &safenvsdm.NVSDMError{Code: safenvsdm.ErrorMADLibCall}))
			}
			return
		}
		require.NoError(t, err)
		devs, err := lib.GetAllDevices()
		require.NoError(t, err)
		require.Len(t, devs, 3)

		var foundSwitch, foundEndpoint bool
		for _, d := range devs {
			typ, err := d.GetType()
			require.NoError(t, err)
			guid, err := d.GetGUID()
			require.NoError(t, err)
			if typ == safenvsdm.DevTypeSwitch && guid == 0x3c6d6603002f6800 {
				foundSwitch = true
				ports, err := d.GetPorts()
				require.NoError(t, err)
				var linkedToEndpoint bool
				for _, p := range ports {
					rem, remErr := p.GetRemote()
					if remErr != nil || rem == nil {
						continue
					}
					rdev, err := rem.GetDevice()
					require.NoError(t, err)
					rguid, err := rdev.GetGUID()
					require.NoError(t, err)
					if rguid == 0x2000000000000001 {
						linkedToEndpoint = true
					}
				}
				assert.True(t, linkedToEndpoint, "expected switch to link to endpoint 0x2000000000000001")
			}
			if guid == 0x2000000000000001 {
				foundEndpoint = true
			}
		}
		assert.True(t, foundSwitch, "expected NVSwitch 0x3c6d6603002f6800")
		assert.True(t, foundEndpoint, "expected endpoint 0x2000000000000001")
		return
	}

	fakeumadDir := os.Getenv("FAKEUMAD_DIR")
	if fakeumadDir == "" {
		fakeumadDir = filepath.Join("testutil", "fakeumad")
	}
	fabricFile := os.Getenv("FAKEUMAD_FABRIC_FILE")
	if fabricFile == "" {
		fabricFile = filepath.Join("testutil", "fakeumad", "testdata", "hgx_b200.fabric")
	}

	for _, tc := range []struct {
		name       string
		fakeErr    string
		expectCode string
	}{
		{name: "discover_hgx_b200"},
		{name: "umad_init_error_13", fakeErr: "umad_init", expectCode: "13"},
		{name: "mad_lib_error_15", fakeErr: "mad_error", expectCode: "15"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestRealNVSDMWithFakeUMAD$")
			cmd.Env = append(os.Environ(),
				"NVSDM_INTEGRATION_CHILD=1",
				"LD_LIBRARY_PATH="+fakeumadDir+":"+os.Getenv("LD_LIBRARY_PATH"),
				"FAKEUMAD_FABRIC_FILE="+fabricFile,
				"FAKEUMAD_ERROR="+tc.fakeErr,
				"FAKEUMAD_EXPECT_CODE="+tc.expectCode,
			)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "child output:\n%s", string(out))
		})
	}
}
