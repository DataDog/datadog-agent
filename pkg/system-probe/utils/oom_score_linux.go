// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package utils

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
)

const oomScoreAdjPath = "/proc/self/oom_score_adj"

// GetOOMScoreAdj returns the OOM score adjustment of the current process.
func GetOOMScoreAdj() (int, error) {
	data, err := os.ReadFile(oomScoreAdjPath)
	if err != nil {
		return 0, fmt.Errorf("failed to read %s: %w", oomScoreAdjPath, err)
	}

	score, err := strconv.Atoi(string(bytes.TrimSpace(data)))
	if err != nil {
		return 0, fmt.Errorf("%s does not hold a number: %w", oomScoreAdjPath, err)
	}
	return score, nil
}

// SetOOMScoreAdj sets the OOM score adjustment of the current process.
// Lowering it needs CAP_SYS_RESOURCE.
func SetOOMScoreAdj(score int) error {
	if score < -1000 || score > 1000 {
		return fmt.Errorf("oom_score_adj must be between -1000 and 1000, got %d", score)
	}

	if err := os.WriteFile(oomScoreAdjPath, []byte(strconv.Itoa(score)), 0); err != nil {
		return fmt.Errorf("failed to write %s: %w", oomScoreAdjPath, err)
	}
	return nil
}
