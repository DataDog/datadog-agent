// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package home

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/common/util/securestore"
	"github.com/pulumi/pulumi/sdk/v3/go/common/workspace"
	"github.com/rogpeppe/go-internal/lockedfile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureBackend(t *testing.T) {
	tests := []struct {
		name     string
		backend  string                          // PULUMI_BACKEND_URL
		creds    func(t *testing.T, home string) // writes credentials.json in the Pulumi home
		want     func(userHome string) string
		existing bool // ~/.pulumi exists, maybe in the legacy layout without meta.yaml
		meta     bool // ~/.pulumi/meta.yaml is created
	}{
		{
			name: "user home without login",
			want: func(userHome string) string { return "file://" + filepath.ToSlash(userHome) },
			meta: true,
		},
		{
			name:     "existing user home backend kept as is",
			want:     func(userHome string) string { return "file://" + filepath.ToSlash(userHome) },
			existing: true,
		},
		{
			name: "login kept",
			creds: func(t *testing.T, _ string) {
				require.NoError(t, workspace.StoreAccount("gs://bucket", workspace.Account{}, true))
			},
			want: func(string) string { return "" },
		},
		{
			name: "user home after logout",
			creds: func(t *testing.T, _ string) { // another account keeps the file
				require.NoError(t, workspace.StoreAccount("gs://kept", workspace.Account{}, true))
				require.NoError(t, workspace.StoreAccount("gs://bucket", workspace.Account{}, true))
				require.NoError(t, workspace.DeleteAccount("gs://bucket"))
			},
			want: func(userHome string) string { return "file://" + filepath.ToSlash(userHome) },
			meta: true,
		},
		{
			name: "encrypted login kept",
			creds: func(t *testing.T, home string) {
				data := []byte(`{"$pulumiSecureStore":1}`)
				require.True(t, securestore.IsEnvelope(data))
				require.NoError(t, os.WriteFile(filepath.Join(home, "credentials.json"), data, 0o600))
			},
			want: func(string) string { return "" },
		},
		{
			name: "malformed credentials left to Pulumi",
			creds: func(t *testing.T, home string) {
				require.NoError(t, os.WriteFile(filepath.Join(home, "credentials.json"), []byte("{"), 0o600))
			},
			want: func(string) string { return "" },
		},
		{
			name:    "PULUMI_BACKEND_URL kept",
			backend: "s3://bucket",
			want:    func(string) string { return "s3://bucket" },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			userHome := t.TempDir()
			t.Setenv("HOME", userHome)
			t.Setenv("USERPROFILE", userHome)
			home := t.TempDir()
			t.Setenv("PULUMI_HOME", home)
			t.Setenv("PULUMI_BACKEND_URL", tt.backend)
			if tt.existing {
				require.NoError(t, os.MkdirAll(filepath.Join(userHome, ".pulumi", "stacks"), 0o700))
			}
			if tt.creds != nil {
				tt.creds(t, home)
			}
			creds, err := lockedfile.OpenFile(filepath.Join(home, "credentials.json"), os.O_RDWR|os.O_CREATE, 0o600)
			require.NoError(t, err)
			defer creds.Close()

			require.NoError(t, ensureBackend(creds))

			assert.Equal(t, tt.want(userHome), os.Getenv("PULUMI_BACKEND_URL"))
			meta, err := os.ReadFile(filepath.Join(userHome, ".pulumi", "meta.yaml"))
			if tt.meta {
				require.NoError(t, err)
				assert.Equal(t, "version: 1\n", string(meta))
			} else {
				assert.ErrorIs(t, err, fs.ErrNotExist)
			}
		})
	}
}
