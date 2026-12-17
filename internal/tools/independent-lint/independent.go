// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2022-present Datadog, Inc.

// Package independent-lint checks a go.mod file at a given path specified by the -path argument
// to ensure that it does not import the list of modules specified by the -deny argument. If
// the module is found or go.mod cannot be read/parsed, it exits with status code 1 and logs an error.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

var (
	path = flag.String("path", ".", "Path to go.mod file to check")
	deny = flag.String("deny", "github.com/DataDog/datadog-agent", "Comma-separated list of imports to deny")
)

func parseDenyList(raw string) map[string]struct{} {
	denylist := map[string]struct{}{}
	for _, p := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			denylist[trimmed] = struct{}{}
		}
	}
	return denylist
}

func checkGoMod(dir string, denylist map[string]struct{}) error {
	modPath := filepath.Join(dir, "go.mod")
	b, err := os.ReadFile(modPath)
	if err != nil {
		return fmt.Errorf("error opening %q: %w", modPath, err)
	}
	f, err := modfile.Parse("go.mod", b, func(_, v string) (string, error) {
		return module.CanonicalVersion(v), nil
	})
	if err != nil {
		return fmt.Errorf("error parsing %q: %w", modPath, err)
	}
	if f.Module == nil {
		return fmt.Errorf("missing module directive in %q", modPath)
	}
	for _, req := range f.Require {
		if _, ok := denylist[req.Mod.Path]; ok {
			return fmt.Errorf("%q is not an allowed import for %q", req.Mod.Path, dir)
		}
	}
	return nil
}

func main() {
	flag.Parse()
	if *path == "" || *deny == "" {
		flag.PrintDefaults()
		os.Exit(1)
	}
	if err := checkGoMod(*path, parseDenyList(*deny)); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
