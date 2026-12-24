// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package ioscmd

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/cli"
	"github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/types"
)

// questionRE matches a question IOS asks before running a command, such as
// `Destination filename [startup-config]?`.
var questionRE = regexp.MustCompile(`(\?|\[confirm\]) ?$`)

// Run sends lines to an IOS shell one at a time and returns a result for each
// line that ran. It stops at the first line that IOS rejects or that fails to
// complete, leaving config mode if necessary, and returns the results so far
// along with an error.
//
// An empty line answers the question asked by the line before it (e.g. the
// "Destination filename?" prompt from `copy`); its output is added to that
// line's result rather than getting a result of its own.
func Run(ctx context.Context, sh cli.Shell, lines []string) ([]*types.CommandResult, error) {
	s, err := cli.Open(ctx, sh, cli.IOS)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(strings.TrimSpace(s.Prompt()), ">") {
		return nil, errors.New("device is not in privileged EXEC mode")
	}

	var results []*types.CommandResult
	for i, line := range lines {
		var stopAt []*regexp.Regexp
		if i+1 < len(lines) && lines[i+1] == "" {
			stopAt = append(stopAt, questionRE)
		}
		reply, err := s.Run(ctx, line, stopAt...)
		var result *types.CommandResult
		if line == "" && len(results) > 0 {
			result = results[len(results)-1]
			if result.Output != "" && !strings.HasSuffix(result.Output, "\n") {
				result.Output += "\n"
			}
			result.Output += reply.Output
		} else {
			result = &types.CommandResult{CommandStr: line, Output: reply.Output}
			results = append(results, result)
		}
		if err == nil {
			err = cli.IOS.CheckError(reply.Output)
			if err != nil {
				leaveConfig(ctx, s)
			}
		}
		if err != nil {
			result.Error = err.Error()
			return results, fmt.Errorf("running %q: %w", result.CommandStr, err)
		}
	}
	return results, nil
}

// leaveConfig returns to privileged EXEC mode, if needed, after a failure.
// It is best effort; errors are ignored.
func leaveConfig(ctx context.Context, s *cli.Session) {
	if strings.Contains(s.Prompt(), "(config") {
		_, _ = s.Run(ctx, "end")
	}
}
