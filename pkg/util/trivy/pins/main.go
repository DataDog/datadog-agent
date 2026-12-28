// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Command pins writes the versions of ddtrivy, Trivy, trivy-db and go-rpmdb that
// go.mod builds to trivy_pins.txt. The SBOM e2e tests run on changes under
// pkg/util/trivy, so a change of those versions alone runs them too.
//
// Usage:
//
//	pins go.mod trivy_pins.txt
package main

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
)

// modules are the modules whose versions trivy_pins.txt records.
var modules = []string{
	"github.com/DataDog/ddtrivy",
	"github.com/aquasecurity/trivy",
	"github.com/aquasecurity/trivy-db",
	"github.com/knqyf263/go-rpmdb",
}

const header = `# Generated from go.mod by bazel run //pkg/util/trivy/pins:write_trivy_pins. Do not edit.
# A change here runs the SBOM e2e tests, which run on changes under pkg/util/trivy.
`

// pins returns trivy_pins.txt for the go.mod in data: the version of each of
// modules that builds, which is the target of the replace directive that
// applies to it when there is one.
func pins(data []byte) (string, error) {
	f, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(header)
	for _, path := range modules {
		line, err := pin(f, path)
		if err != nil {
			return "", err
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String(), nil
}

// pin returns the line of trivy_pins.txt for the module path in f. A replace
// directive for the required version applies before one for every version.
func pin(f *modfile.File, path string) (string, error) {
	i := slices.IndexFunc(f.Require, func(r *modfile.Require) bool { return r.Mod.Path == path })
	if i < 0 {
		return "", fmt.Errorf("go.mod requires no %s", path)
	}
	version := f.Require[i].Mod.Version
	for _, old := range []string{version, ""} {
		for _, r := range f.Replace {
			if r.Old.Path == path && r.Old.Version == old {
				return fmt.Sprintf("%s => %s %s", path, r.New.Path, r.New.Version), nil
			}
		}
	}
	return path + " " + version, nil
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: pins go.mod trivy_pins.txt")
		os.Exit(2)
	}
	data, err := os.ReadFile(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "pins:", err)
		os.Exit(1)
	}
	out, err := pins(data)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pins:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(os.Args[2], []byte(out), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "pins:", err)
		os.Exit(1)
	}
}
