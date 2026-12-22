// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// e2ectl is the QA-environments CLI: it provisions named environments and
// explains how to connect to them. Agent installation, iteration and
// inspection land with the follow-up PRs of #55936.
//
// This binary is Pulumi-free, including local kind operations. Pulumi-backed
// infrastructure runs in the e2ectl-worker child process.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/connectcmd"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/envstore"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "environments":
		err = cmdEnvironments(os.Args[2:])
	case "start":
		err = cmdStart(os.Args[2:])
	case "list":
		err = cmdList(os.Args[2:])
	case "connect":
		store, serr := envstore.New()
		if serr != nil {
			err = serr
			break
		}
		err = connectcmd.Run(os.Args[2:], store)
	case "stop":
		err = cmdStop(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Println("e2ectl dev (schema 1)")
		return
	case "help", "-h", "--help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2ectl: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `e2ectl — QA environments for the Datadog agent

Usage:
  e2ectl environments                          list available environment types
  e2ectl start --config <file> --name <name>   provision a named environment
  e2ectl list                                  list my created environments
  e2ectl connect <name> [--print]              configure shell access (ssh alias / kubeconfig context); --print only shows the plan
  e2ectl stop --env <name> [--force]           destroy the environment (--force removes the entry even if teardown fails)

Get started:
  e2ectl environments
  # pick a base, copy its example config:
  #   test/e2e-framework/cmd/e2ectl/examples/<base>.yml
  # review/edit it, then:
  e2ectl start --config my-env.yml --name my-env
  e2ectl connect my-env

Provisioning needs no credentials for local bases (kind); cloud bases (ec2-host)
need the usual runner profile (dda inv e2e.setup) and AWS credentials.
The worker binary (e2ectl-worker) must sit next to e2ectl for cloud bases.
The store lives in $E2ECTL_HOME (default ~/.e2ectl).
`)
}
