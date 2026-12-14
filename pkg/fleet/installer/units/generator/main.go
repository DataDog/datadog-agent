// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package main renders the units of every registry into their gen directories.
//
// The template and embedded path of each unit are derived here rather than stored in the
// registries: the units package only reads the rendered files, and its tests check it finds every
// file this generator writes.
package main

import (
	"bytes"
	"embed"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"

	template "github.com/DataDog/datadog-agent/pkg/template/text"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units/darwinunits"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units/linuxunits"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units/windowsunits"
)

//go:embed tmpl
var templates embed.FS

func main() {
	if len(os.Args) != 2 {
		fmt.Printf("Usage: %s <units-dir>\n", os.Args[0])
		os.Exit(1)
	}
	if err := generate(os.Args[1]); err != nil {
		log.Fatalf("Failed to generate units: %v", err)
	}
}

type templateData struct {
	InstallDir       string
	EtcDir           string
	FleetPoliciesDir string
	PIDDir           string
	DDOTDir          string
	Stable           bool

	AmbiantCapabilitiesSupported bool
	Procmgr                      bool
}

// rendering is one rendered unit file, at its path relative to the units directory.
type rendering struct {
	unit     units.Unit
	template string
	path     string
	data     templateData
}

var registries = []string{"linuxunits", "darwinunits", "windowsunits"}

func generate(unitsDir string) error {
	for _, registry := range registries {
		if err := os.RemoveAll(filepath.Join(unitsDir, registry, "gen")); err != nil {
			return err
		}
	}
	for _, r := range renderings() {
		content, err := renderTemplate(r.template, r.data)
		if err != nil {
			return fmt.Errorf("%s: %w", r.unit.ServiceName(false), err)
		}
		dest := filepath.Join(unitsDir, filepath.FromSlash(r.path))
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(dest, content, 0644); err != nil {
			return err
		}
	}
	return nil
}

func renderings() []rendering {
	var all []rendering
	for _, u := range units.Fields(linuxunits.Systemd) {
		for _, oci := range []bool{true, false} {
			for _, ambientCaps := range []bool{true, false} {
				for _, exp := range []bool{false, true} {
					all = append(all, rendering{
						unit:     u,
						template: path.Join("tmpl/linux", linuxTemplateUnit(u).ServiceName(false)+".tmpl"),
						path:     path.Join("linuxunits/gen/sd", systemdFlavor(oci, ambientCaps), systemdVariant(u), u.ServiceName(exp)),
						data:     linuxData(u, oci, ambientCaps, exp),
					})
				}
			}
		}
	}
	for _, u := range units.Fields(linuxunits.Procmgr) {
		all = append(all, processRendering(u, "linux", "linuxunits", templateData{}))
	}
	for _, u := range units.Fields(darwinunits.Launchd) {
		for _, exp := range []bool{false, true} {
			if exp && !hasLaunchdExperiment(u) {
				continue
			}
			data := darwinData
			if exp {
				data.EtcDir, data.Stable = "/opt/datadog-agent/etc-exp", false
			}
			all = append(all, rendering{
				unit:     u,
				template: path.Join("tmpl/darwin", u.ServiceName(false)+".plist.tmpl"),
				path:     path.Join("darwinunits/gen/launchd", u.ServiceName(exp)+".plist"),
				data:     data,
			})
		}
	}
	for _, u := range units.Fields(darwinunits.Procmgr) {
		all = append(all, processRendering(u, "darwin", "darwinunits", darwinData))
	}
	for _, u := range units.Fields(windowsunits.Procmgr) {
		data := windowsData
		if u == windowsunits.Procmgr.DDOT {
			data.InstallDir = units.PackageRootPlaceholder
		}
		all = append(all, processRendering(u, "windows", "windowsunits", data))
	}
	return all
}

func processRendering(u units.Unit, os, registry string, data templateData) rendering {
	return rendering{
		unit:     u,
		template: path.Join("tmpl", os, u.ServiceName(false)+".tmpl"),
		path:     path.Join(registry, "gen/pm/processes.d", u.ServiceName(false)),
		data:     data,
	}
}

func systemdFlavor(oci, ambientCaps bool) string {
	flavor := "deb"
	if oci {
		flavor = "oci"
	}
	if !ambientCaps {
		flavor += "nc"
	}
	return flavor
}

// hasLaunchdExperiment reports whether a configuration experiment runs its own copy of the job:
// it leaves the process manager and the supervisor swapping the jobs on their stable job.
func hasLaunchdExperiment(u units.Unit) bool {
	return u != darwinunits.Launchd.Procmgr && u != darwinunits.Launchd.Supervisor
}

// systemdVariant is the directory of the units installed under the name of another unit.
func systemdVariant(u units.Unit) string {
	switch u {
	case linuxunits.Systemd.AgentProcmgr, linuxunits.Systemd.InstallerProcmgr:
		return "procmgr"
	case linuxunits.Systemd.DDOTStandalone:
		return "ddot"
	}
	return ""
}

// linuxTemplateUnit is the unit whose template renders u.
func linuxTemplateUnit(u units.Unit) units.Unit {
	switch u {
	case linuxunits.Systemd.AgentProcmgr:
		return linuxunits.Systemd.Agent
	case linuxunits.Systemd.InstallerProcmgr:
		return linuxunits.Systemd.Installer
	case linuxunits.Systemd.DDOTStandalone:
		return linuxunits.Systemd.DDOT
	}
	return u
}

func linuxData(u units.Unit, oci, ambientCaps, exp bool) templateData {
	pkg := "datadog-agent"
	if u == linuxunits.Systemd.DDOTStandalone {
		pkg = "datadog-agent-ddot"
	}
	installDir := "/opt/datadog-agent"
	if oci {
		installDir = "/opt/datadog-packages/" + pkg + "/stable"
		if exp {
			installDir = "/opt/datadog-packages/" + pkg + "/experiment"
		}
	}
	ddotDir := installDir + "/ext/ddot"
	if u == linuxunits.Systemd.DDOTStandalone {
		ddotDir = installDir
	}
	etcDir := "/etc/datadog-agent"
	if exp {
		etcDir = "/etc/datadog-agent-exp"
	}
	return templateData{
		InstallDir:                   installDir,
		EtcDir:                       etcDir,
		FleetPoliciesDir:             etcDir + "/managed/datadog-agent/stable",
		PIDDir:                       installDir,
		DDOTDir:                      ddotDir,
		Stable:                       !exp,
		AmbiantCapabilitiesSupported: ambientCaps,
		Procmgr:                      systemdVariant(u) == "procmgr" || u == linuxunits.Systemd.Procmgr,
	}
}

// macOS has a single install root holding the binaries alongside etc, etc-exp, run and logs.
var darwinData = templateData{
	InstallDir: "/opt/datadog-agent",
	EtcDir:     "/opt/datadog-agent/etc",
	Stable:     true,
}

// Windows roots are only known at install time, which replaces the placeholders.
var windowsData = templateData{
	InstallDir: units.InstallRootPlaceholder,
	EtcDir:     units.EtcRootPlaceholder,
	Stable:     true,
}

func renderTemplate(name string, data templateData) ([]byte, error) {
	tmpl, err := template.ParseFS(templates, name)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
