// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package missedbytes

import (
	"bytes"
	"embed"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// The golden files pin what customers read; regenerate them with -update after
// an intended text change.
//
//go:embed testdata/golden/*.json
var golden embed.FS

// updateGolden rewrites the golden files from the current BuildIssue. Under Bazel,
// run the test with `bazel run` so it can reach the source tree:
//
//	bazel run //comp/healthplatform/issues/missedbytes:missedbytes_test -- -test.run=TestBuildIssueMatchesGolden -update
var updateGolden = flag.Bool("update", false, "rewrite testdata/golden from the current BuildIssue")

// goldenDir is the source tree's golden directory: `bazel run` sets
// BUILD_WORKSPACE_DIRECTORY, `go test` runs in the package directory.
func goldenDir() string {
	if root := os.Getenv("BUILD_WORKSPACE_DIRECTORY"); root != "" {
		return filepath.Join(root, "comp/healthplatform/issues/missedbytes/testdata/golden")
	}
	return filepath.Join("testdata", "golden")
}

// writeGolden stores issue as indented JSON. protojson's own whitespace is
// deliberately unstable, so it is re-indented with encoding/json.
func writeGolden(t *testing.T, name string, issue *healthplatform.Issue) {
	t.Helper()
	raw, err := protojson.Marshal(issue)
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, json.Indent(&out, raw, "", "  "))
	out.WriteByte('\n')
	require.NoError(t, os.WriteFile(filepath.Join(goldenDir(), name+".json"), out.Bytes(), 0o644))
}

func TestBuildIssueMatchesGolden(t *testing.T) {
	for name, ctx := range goldenCases {
		t.Run(name, func(t *testing.T) {
			got, err := MissedBytesIssue{}.BuildIssue(ctx)
			require.NoError(t, err)
			if *updateGolden {
				writeGolden(t, name, got)
				return
			}
			raw, err := golden.ReadFile("testdata/golden/" + name + ".json")
			require.NoError(t, err)
			want := &healthplatform.Issue{}
			require.NoError(t, protojson.Unmarshal(raw, want))
			if !proto.Equal(want, got) {
				gotJSON, _ := protojson.MarshalOptions{Multiline: true}.Marshal(got)
				t.Fatalf("rendered issue changed:\n--- want\n%s\n--- got\n%s", raw, gotJSON)
			}
		})
	}
}
