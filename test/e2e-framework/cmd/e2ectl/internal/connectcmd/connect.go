// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package connectcmd implements `e2ectl connect <env>`: one-time setup so the
// shell can reach an existing environment — a managed ssh-config entry for
// host bases (`ssh <env>`), a merged kubeconfig context for cluster bases
// (`kubectl --context <env>`). A --print flag shows the plan without writing
// anything. Hint prints the same connection facts without configuring, and is
// what `e2ectl start` shows when provisioning succeeds.
package connectcmd

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/envstore"
)

// knownBases is the honest list in unknown-base errors.
//
// Base-specific access is deliberately owned HERE, not by the drivers: a
// driver provisions infrastructure, while how a shell reaches it (ssh vs
// kubeconfig vs docker) is a property of the access mechanism the base
// exposes — several bases share one (every cluster base is a kubeconfig
// context). A new base that reuses an existing mechanism adds one case
// below; a new mechanism adds a file next to kube.go/ssh.go.
const knownBases = "kind, ec2-host"

// Run implements the connect command: it prints a connection card (fakeintake
// URL, env dir) for every base and configures base-specific access.
func Run(args []string, store *envstore.Store) error {
	fs := flag.NewFlagSet("connect", flag.ContinueOnError)
	printOnly := fs.Bool("print", false, "print what would be configured, without writing anything")
	flagArgs, names := splitArgs(args)
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if len(names) != 1 {
		if len(names) > 1 {
			return fmt.Errorf("usage: e2ectl connect <env> [--print] (one environment at a time)")
		}
		entries, err := store.List()
		if err != nil {
			return err
		}
		fmt.Println("available environments:")
		if len(entries) == 0 {
			fmt.Println("  (none — e2ectl start --config <env>.yml --name <name>)")
		}
		for _, e := range entries {
			fmt.Printf("  %s (base %s, %s)\n", e.Name, e.Meta.Base, e.Meta.Status)
		}
		return fmt.Errorf("usage: e2ectl connect <env> [--print]")
	}
	entry, err := store.Get(names[0])
	if err != nil {
		return err
	}
	printCard(entry)
	switch entry.Meta.Base {
	case "ec2-host":
		return connectHost(entry, *printOnly)
	case "kind":
		return connectCluster(entry, *printOnly)
	default:
		return fmt.Errorf("unknown base %q (known bases: %s)", entry.Meta.Base, knownBases)
	}
}

// Hint prints how to reach the environment without configuring anything: the
// quick, copy-pasteable commands. `e2ectl start` calls it on success.
func Hint(entry envstore.Entry) {
	switch entry.Meta.Base {
	case "ec2-host":
		host, keyPath, err := readHost(entry)
		if err != nil {
			fmt.Printf("run `e2ectl connect %s` for connection info\n", entry.Name)
			return
		}
		fmt.Printf("connect with:\n")
		if keyPath != "" {
			fmt.Printf("  ssh -i %s -p %d %s@%s\n", keyPath, host.Port, host.Username, host.Address)
		} else {
			fmt.Printf("  ssh -p %d %s@%s   (configure a key path with e2e.setup, then re-run for the -i flag)\n", host.Port, host.Username, host.Address)
		}
		fmt.Printf("or configure ssh so `ssh %s` works: e2ectl connect %s\n", entry.Name, entry.Name)
	case "kind":
		kubeconfig := entry.KubeconfigPath()
		if _, err := os.Stat(kubeconfig); err == nil {
			fmt.Printf("connect with:\n  kubectl --kubeconfig %s get ns\n", kubeconfig)
			fmt.Printf("or merge it into your kubeconfig: e2ectl connect %s\n", entry.Name)
			return
		}
		fmt.Printf("run `e2ectl connect %s` for connection info\n", entry.Name)
	default:
		// A future base the hint does not know yet: connect still handles it
		// through its own switch, which is the source of truth.
		fmt.Printf("run `e2ectl connect %s` for connection info\n", entry.Name)
	}
}

// splitArgs lets flags appear on either side of the environment name
// (`connect dev --print` behaves like `connect --print dev`); the command has
// a single boolean flag, so a plain prefix split is enough.
func splitArgs(args []string) (flagArgs, positional []string) {
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flagArgs = append(flagArgs, a)
		} else {
			positional = append(positional, a)
		}
	}
	return flagArgs, positional
}

// printCard prints the base-independent connection facts.
func printCard(entry envstore.Entry) {
	if entry.Meta.FakeIntakeURL != "" {
		fmt.Printf("fakeintake: %s\n", entry.Meta.FakeIntakeURL)
	}
	fmt.Printf("env dir:    %s\n", entry.Dir)
}
