// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
)

// command is a subcommand of staging-lite.
type command struct {
	name, summary string
	run           func(args []string) error
	// hidden commands are internal, e.g. the child process of another command, and left out of the help.
	hidden bool
}

// commands lists the subcommands, in the order of the help. It is built in main, as the commands use
// summaries for their own usage.
func commands() []command {
	return []command{
		{name: "up", summary: summaries["up"], run: cmdUp},
		{name: "deploy", summary: summaries["deploy"], run: cmdDeploy},
		{name: "churn", summary: summaries["churn"], run: cmdChurn},
		{name: "iterate", summary: summaries["iterate"], run: cmdIterate},
		{name: "repro", summary: summaries["repro"], run: cmdRepro},
		{name: "workload", summary: summaries["workload"], run: cmdWorkload},
		{name: "oom-experiment", summary: summaries["oom-experiment"], run: cmdOOMExperiment},
		{name: "recover", summary: summaries["recover"], run: cmdRecover},
		{name: "down", summary: summaries["down"], run: cmdDown},
		{name: "dddev-setup", summary: summaries["dddev-setup"], run: cmdDDDevSetup, hidden: true},
	}
}

var summaries = map[string]string{
	"up": "Provision the environment once: an EC2 VM of agent-sandbox, a kind cluster on it and fakeintake next " +
		"to it, without any Agent. Run it again to update it; it repairs a stack whose VM test-infra-cleaner deleted.",
	"deploy": "Install or upgrade the Agent under test, with Helm or the Datadog Operator: the latest nightly of main " +
		"by default, a registry image, a CI image of the agent-qa ECR, a local image, or local files overlaid on a base image.",
	"churn":   "Create short-lived pods, and check that each one's log line reaches fakeintake.",
	"iterate": "deploy, then churn: one iteration on a change.",
	"repro": "Reproduce past regressions: deploy the affected version, then the fixed one, and check the first fails " +
		"and the second passes.",
	"workload": "Run workloads of the catalog, modeled on staging (traces, DogStatsD, logs, integrations), and check " +
		"their data reaches fakeintake: `workload list`, then `workload up|check|down [flags] <names|all>`.",
	"oom-experiment": "In an environment with the dense-node-oom profile, compare two Agent configurations, e.g. " +
		"today's and one protecting the node Agent from the OOM killer: for each, the same mix of Guaranteed and " +
		"Burstable pods runs the node out of memory for the same window, and the report counts the OOM kills by " +
		"QoS class and of the node Agent, side by side. No verdict: it shows where the kills go.",
	"recover":     "Repair the environment's stack after test-infra-cleaner deleted its VM (up and down do it too).",
	"down":        "Destroy the environment.",
	"dddev-setup": "Internal: set up the dddev dashboard and log index, under dd-auth.",
}

// helpOutput is where usages go: stdout for `staging-lite help`, stderr otherwise, as stdout carries the
// JSON reports.
var helpOutput io.Writer = os.Stderr

// newFlagSet returns the flag set of a command, whose usage gives its summary and every flag.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fs.SetOutput(helpOutput)
		fmt.Fprintf(helpOutput, "staging-lite %s [flags]\n  %s\n\nFlags:\n", name, summaries[name])
		fs.PrintDefaults()
	}
	return fs
}

// printHelp prints the overview and the usage of every command, with all its flags.
func printHelp(cmds []command) {
	helpOutput = os.Stdout
	fmt.Fprint(helpOutput, `staging-lite keeps a kind cluster warm on an EC2 VM of agent-sandbox, with fakeintake next to it, to
deploy an Agent build and check it in a couple of minutes. Each command prints a JSON report on stdout.

Usage:
  bazel run //test/e2e-framework/cmd/staging-lite -- <command> [flags]
  bazel run //test/e2e-framework/cmd/staging-lite -- <command> -h    (one command's flags)

Guide: doc/how-to/test/e2e/staging-lite.md

Commands:
`)
	for _, c := range cmds {
		if !c.hidden {
			fmt.Fprintf(helpOutput, "  %-8s %s\n", c.name, c.summary)
		}
	}
	for _, c := range cmds {
		if c.hidden {
			continue
		}
		fmt.Fprintln(helpOutput)
		// Every command parses its flags before doing anything, so -h only prints its usage.
		if err := c.run([]string{"-h"}); err != nil && !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "error:", err)
		}
	}
}

// validName matches the environment names Pulumi keeps as they are: it lowercases a stack name and
// replaces its underscores, so that `my_sbx` and `My-Sbx` would share the stack of `my-sbx`, and destroy it.
var validName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

func checkName(name string) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("invalid environment name %q: lowercase letters, digits and dashes, at most 40", name)
	}
	return nil
}
