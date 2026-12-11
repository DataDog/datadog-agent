// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package ipcimpl

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	pkgapiutil "github.com/DataDog/datadog-agent/pkg/api/util"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

// TestSharedAuthDirConverges models the core agent and system-probe in separate pods sharing
// the auth hostPath: both use the read-write component, start in any order (here at the same
// time), and must end up with one token and one cert that neither rewrites.
func TestSharedAuthDirConverges(t *testing.T) {
	defer pkgapiutil.TestOnlyResetCrossNodeClientTLSConfig()

	authDir := t.TempDir()
	tokenPath := filepath.Join(authDir, "token")

	newReqs := func() Requires {
		cfg := configmock.New(t)
		// Only the token path is set, as in the operator contract: the cert lands next to it.
		cfg.SetInTest("auth_token_file_path", tokenPath)
		return Requires{Log: logmock.New(t), Conf: cfg}
	}
	reqs := []Requires{newReqs(), newReqs()}

	comps := make([]Provides, len(reqs))
	errs := make([]error, len(reqs))
	var wg sync.WaitGroup
	for i := range reqs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			comps[i], errs[i] = NewComponent(reqs[i])
		}()
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])

	assert.Equal(t, comps[0].Comp.GetAuthToken(), comps[1].Comp.GetAuthToken())
	assert.EqualValues(t, comps[0].Comp.GetTLSServerConfig().Certificates, comps[1].Comp.GetTLSServerConfig().Certificates)

	certPath := filepath.Join(authDir, "ipc_cert.pem")
	token, err := os.ReadFile(tokenPath)
	require.NoError(t, err)
	certPEM, err := os.ReadFile(certPath)
	require.NoError(t, err)

	// A restart of either side reads the existing artifacts and never regenerates them.
	restarted, err := NewComponent(newReqs())
	require.NoError(t, err)
	assert.Equal(t, string(token), restarted.Comp.GetAuthToken())
	tokenAfter, err := os.ReadFile(tokenPath)
	require.NoError(t, err)
	certAfter, err := os.ReadFile(certPath)
	require.NoError(t, err)
	assert.Equal(t, token, tokenAfter)
	assert.Equal(t, certPEM, certAfter)
}
