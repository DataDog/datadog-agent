// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package daemon

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
)

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// WithEnv sets environment variables for the daemon command of this call only.
func WithEnv(env map[string]string) Option {
	return func(o *options) {
		if o.env == nil {
			o.env = make(map[string]string, len(env))
		}
		for name, value := range env {
			o.env[name] = value
		}
	}
}

// withEnv sets env on daemonCommand. The remote host's own environment option is not used: on
// Linux it prefixes the whole command line, so sudo drops the variables, and it does not escape
// single quotes in values. Assignments go after sudo on Linux, and before the call on Windows.
func (c *Client) withEnv(daemonCommand string, env map[string]string) (string, error) {
	if len(env) == 0 {
		return daemonCommand, nil
	}
	names := make([]string, 0, len(env))
	for name := range env {
		if !envNamePattern.MatchString(name) {
			return "", fmt.Errorf("invalid environment variable name %q", name)
		}
		names = append(names, name)
	}
	slices.Sort(names)
	var assignments strings.Builder
	switch c.osFamily {
	case e2eos.LinuxFamily:
		for _, name := range names {
			fmt.Fprintf(&assignments, "%s=%s ", name, quotePOSIX(env[name]))
		}
		return "sudo " + assignments.String() + strings.TrimPrefix(daemonCommand, "sudo "), nil
	case e2eos.WindowsFamily:
		for _, name := range names {
			fmt.Fprintf(&assignments, "$env:%s=%s; ", name, quotePowerShellLiteral(env[name]))
		}
		return assignments.String() + daemonCommand, nil
	default:
		return "", fmt.Errorf("unsupported OS family: %v", c.osFamily)
	}
}
