// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	kubecomp "github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"
)

// A profile is a flavor of environment, modeled on a kind of node staging runs: the kind nodes `up`
// creates, and the DatadogAgent `deploy` applies with the Datadog Operator. `up --profile` sets it, the
// state file keeps it, and the later commands follow it.
type profile struct {
	name, summary string
	// workerNode tells whether the profile runs its workloads on a kind worker node of their own.
	workerNode bool
}

const (
	profileNone         = "none"
	profileDenseNodeOOM = "dense-node-oom"
	// profileLabel marks the worker node of a profile, which runs the workloads.
	profileLabel = "staging-lite/profile"
)

var profiles = map[string]profile{
	profileDenseNodeOOM: {
		name: profileDenseNodeOOM,
		summary: "a dense shared compute node: a kind worker node for the workloads, which the kubelet lets them " +
			"fill up to the VM's memory, as on staging's shared compute clusters, and the Agent of those clusters " +
			"(system-probe with NPM, CWS, compliance, OOM kill and TCP queue length, the Agent Data Plane, and " +
			"their small memory requests under large limits)",
		workerNode: true,
	},
}

//go:embed profiles
var profilesFS embed.FS

func profileNames() []string {
	names := make([]string, 0, len(profiles))
	for n := range profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// lookupProfile returns the named profile, nil for none.
func lookupProfile(name string) (*profile, error) {
	if name == "" || name == profileNone {
		return nil, nil
	}
	p, ok := profiles[name]
	if !ok {
		return nil, fmt.Errorf("unknown profile %q, expected one of: %s, %s", name, profileNone, strings.Join(profileNames(), ", "))
	}
	return &p, nil
}

// kindWorkerNode is the kind worker node of the profile, which runs the workloads: in a cluster of several
// nodes, kind keeps the control plane's NoSchedule taint.
//
// Its kubelet reserves no memory, as on staging's large nodes, where the system's share is small: its pods
// can request all of the VM's memory, though the VM also runs fakeintake and the control plane, so they can
// run it out. The kernel's OOM killer then only picks among the pods' processes, whose oom_score_adj the
// kubelet sets near 1000 for Burstable pods, and scores them as on such a node: by how far each process uses
// more memory than its container requests. A reservation would cap the pods' cgroup below the node's
// capacity, from which the kubelet still computes oom_score_adj, and would shrink the weight of the requests
// in that choice.
func (p *profile) kindWorkerNode() *kubecomp.KindWorkerNode {
	if p == nil || !p.workerNode {
		return nil
	}
	return &kubecomp.KindWorkerNode{Labels: []kubecomp.Label{{Key: profileLabel, Value: p.name}}}
}

// datadogAgent returns the DatadogAgent overlay of the profile, which `deploy` merges over its defaults.
func (p *profile) datadogAgent() (map[string]any, error) {
	if p == nil {
		return nil, nil
	}
	b, err := profilesFS.ReadFile("profiles/" + p.name + ".datadogagent.yaml")
	if err != nil {
		return nil, err
	}
	var dda map[string]any
	if err := yaml.Unmarshal(b, &dda); err != nil {
		return nil, fmt.Errorf("profile %s: %w", p.name, err)
	}
	return dda, nil
}

// savedProfile returns the profile of the environment's state, "" without one.
func savedProfile(c commonFlags) (string, error) {
	state, err := c.stateMetadata()
	if err != nil {
		return "", err
	}
	var profile string
	if raw, ok := state["_profile"]; ok {
		if err := json.Unmarshal(raw, &profile); err != nil {
			return "", fmt.Errorf("invalid saved environment profile: %w", err)
		}
	}
	return profile, nil
}

func profileOrEmpty(p *profile) string {
	if p == nil {
		return ""
	}
	return p.name
}

// applyProfile makes deploy follow the environment's profile: the Operator, with the profile's
// DatadogAgent under the --datadog-agent overlay. installerSet tells whether --installer was given.
func (d *deployFlags) applyProfile(installerSet bool) error {
	name, err := savedProfile(d.commonFlags)
	if err != nil {
		return err
	}
	prof, err := lookupProfile(name)
	if err != nil || prof == nil {
		return err
	}
	if installerSet && d.installer != installerOperator {
		return fmt.Errorf("the environment's profile, %s, installs the Agent with the Datadog Operator, as on the nodes it's modeled on: drop --installer %s", prof.name, d.installer)
	}
	d.installer = installerOperator
	d.profileDatadogAgent, err = prof.datadogAgent()
	return err
}

// flagSet tells whether the flag was given on the command line.
func flagSet(fs interface{ Visit(func(*flag.Flag)) }, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

// deepCopyValues copies a values or DatadogAgent tree of maps, lists and scalars.
func deepCopyValues(v map[string]any) (map[string]any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, json.Unmarshal(b, &out)
}
