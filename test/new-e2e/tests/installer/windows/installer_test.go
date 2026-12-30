// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package installer

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigExperimentOperationsJSON(t *testing.T) {
	config := ConfigExperiment{
		ID: "config-1",
		Files: []ConfigExperimentFile{
			{Path: "/datadog.yaml", Contents: json.RawMessage(`{"log_level": "ENC[hi]", "tags": ["a b", "$c<d>&'e"]}`)},
			{Path: "/application_monitoring.yaml", FileOperation: "delete"},
			{Path: "/conf.d/e2e_failed.d/conf.yaml", FileOperation: "patch", Contents: json.RawMessage(`[{"op": "remove", "path": "/missing"}]`)},
		},
	}
	payload, err := json.Marshal(config.operations())
	require.NoError(t, err)
	assert.Equal(t, `{"deployment_id":"config-1","file_operations":[`+
		`{"file_op":"merge-patch","file_path":"/datadog.yaml","patch":{"log_level":"ENC[hi]","tags":["a b","$c\u003cd\u003e\u0026'e"]}},`+
		`{"file_op":"delete","file_path":"/application_monitoring.yaml"},`+
		`{"file_op":"patch","file_path":"/conf.d/e2e_failed.d/conf.yaml","patch":[{"op":"remove","path":"/missing"}]}]}`, string(payload))

	payload, err = json.Marshal(ConfigExperiment{ID: "empty"}.operations())
	require.NoError(t, err)
	assert.Equal(t, `{"deployment_id":"empty","file_operations":[]}`, string(payload))
}
