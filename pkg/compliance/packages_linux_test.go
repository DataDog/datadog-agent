// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build cgo

package compliance

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3" // the driver that writes the database of the test
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPackagesRpmSQLite checks lookups by name in a database of two packages in
// SQLite, the rpm database format of RHEL 9.
func TestPackagesRpmSQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rpmdb.sqlite")
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec("CREATE TABLE Packages (hnum INTEGER PRIMARY KEY, blob BLOB)")
	require.NoError(t, err)
	for _, header := range [][]byte{rpmHeader(t, "bash", "5.1.8", "x86_64"), rpmHeader(t, "openssh-server", "8.7p1", "aarch64")} {
		_, err = db.Exec("INSERT INTO Packages (blob) VALUES (?)", header)
		require.NoError(t, err)
	}

	want := &packageInfo{Name: "openssh-server", Version: "8.7p1", Arch: "aarch64"}
	assert.Equal(t, want, findRpmPackage(path, []string{"openssh-server"}))
	assert.Nil(t, findRpmPackage(path, []string{"foo"}))
}
