// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// This file holds the command implementations: the commands are
// registry-driven — there is no switch on environment type anywhere; each
// command looks up the driver and calls it.
package main

import (
	"flag"
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/connectcmd"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/driver"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/envstore"
)

func cmdStart(args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	configPath := fs.String("config", "", "environment config file (required)")
	name := fs.String("name", "", "environment name (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *configPath == "" || *name == "" {
		return fmt.Errorf("both --config and --name are required")
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	d, err := driver.Get(cfg.Environment.Base)
	if err != nil {
		return err
	}
	prepared, err := d.Prepare(cfg)
	if err != nil {
		return err
	}
	store, err := envstore.New()
	if err != nil {
		return err
	}
	entry, err := store.Create(*name, prepared.Config, envstore.Meta{})
	if err != nil {
		return err
	}

	if err := prepared.Start(entry, store); err != nil {
		// A failed start must never leave the entry looking stuck in
		// "provisioning": re-read it (the driver may have persisted partial
		// metadata) and mark it failed, so list shows the truth and stop can
		// recover it.
		if e, getErr := store.Get(*name); getErr == nil {
			e.Meta.Status = envstore.StatusError
			if updateErr := store.UpdateMeta(e); updateErr != nil {
				fmt.Fprintf(os.Stderr, "warning: could not mark %q as failed: %v\n", *name, updateErr)
			}
		}
		fmt.Fprintf(os.Stderr, "environment %q failed to start (marked error; recover with `e2ectl stop --env %s`)\n", *name, *name)
		return err
	}

	// The generic post-start report: everything below comes from common meta
	// or well-known snapshot keys, so no driver is consulted.
	e, err := store.Get(*name)
	if err != nil {
		return err
	}
	fmt.Printf("environment %q is %s\n", *name, e.Meta.Status)
	if e.Meta.FakeIntakeURL != "" {
		fmt.Printf("fakeintake: %s\n", e.Meta.FakeIntakeURL)
	}
	connectcmd.Hint(e)
	return nil
}

func cmdList(args []string) error {
	store, err := envstore.New()
	if err != nil {
		return err
	}
	entries, err := store.List()
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		fmt.Println("no environments (e2ectl start --config <env>.yml --name <name>)")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 2, 8, 2, ' ', 0)
	fmt.Fprintf(tw, "NAME\tBASE\tSTATUS\tAGE\n")
	for _, e := range entries {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.Name, e.Meta.Base, e.Meta.Status, age(e.Meta.CreatedAt))
	}
	return tw.Flush()
}

func cmdStop(args []string) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	name := fs.String("env", "", "environment name (required)")
	force := fs.Bool("force", false, "remove the entry even if teardown fails (cloud resources may be left behind)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" {
		return fmt.Errorf("--env is required")
	}
	store, err := envstore.New()
	if err != nil {
		return err
	}
	entry, err := store.Get(*name)
	if err != nil {
		return err
	}
	d, err := driver.Get(entry.Meta.Base)
	if err != nil {
		return err
	}
	if err := d.Stop(entry, store); err != nil {
		if !*force {
			return fmt.Errorf("stopping %q failed: %w (retry, or use --force to forget the entry — the resources it tracks may be left behind)", *name, err)
		}
		fmt.Fprintf(os.Stderr, "warning: teardown failed (%v); removing the entry anyway with --force — the resources it tracks may be left behind\n", err)
		return store.Delete(*name)
	}
	fmt.Printf("environment %q stopped\n", *name)
	return nil
}

// cmdEnvironments lists the registered environment types. It deliberately
// never opens the environment store or contacts an executor, Docker or AWS.
func cmdEnvironments(args []string) error {
	fs := flag.NewFlagSet("environments", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("environments takes no positional arguments")
	}
	drivers := driver.All()
	tw := tabwriter.NewWriter(os.Stdout, 2, 8, 2, ' ', 0)
	fmt.Fprintf(tw, "BASE\tDESCRIPTION\n")
	for _, d := range drivers {
		fmt.Fprintf(tw, "%s\t%s\n", d.ID(), d.Description())
	}
	return tw.Flush()
}

// age renders an environment's age the way a human reads it.
func age(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
}
