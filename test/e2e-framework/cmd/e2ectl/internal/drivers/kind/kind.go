// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package kind is the local kind driver: the kind CLI drives the whole
// cluster lifecycle in-process, no Pulumi anywhere. The snapshot is the same
// artifact every other driver produces.
package kind

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	kindconfig "github.com/DataDog/datadog-agent/test/e2e-framework/cmd/internal/envconfig/kind"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/envstore"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioner"
)

// Driver is the kind driver.
type Driver struct{}

// ID identifies the base.
func (d *Driver) ID() string { return "kind" }

// Description describes the environment without inspecting local infrastructure.
func (d *Driver) Description() string {
	return "Local kind cluster (no Pulumi)"
}

// Decode strict-decodes and validates the kind section.
func (d *Driver) Decode(section []byte, path string) (kindconfig.Config, error) {
	return kindconfig.Decode(section, path)
}

// clusterBookkeeping is the kind driver's DriverMeta: it records that e2ectl
// itself created the cluster, so teardown never deletes a cluster that merely
// shares the environment's name (e.g. one created before e2ectl, whose name
// collision made `kind create` fail in the first place).
type clusterBookkeeping struct {
	KindClusterCreated bool `json:"kindClusterCreated"`
}

// Start creates the kind cluster (named after the environment) and writes the
// snapshot: the single source of truth every later command re-attaches from.
func (d *Driver) Start(params kindconfig.Config, _ *config.File, entry envstore.Entry, store *envstore.Store) error {
	if err := createCluster(entry, params); err != nil {
		return fmt.Errorf("creating kind cluster: %w", err)
	}
	// Record ownership immediately: a failure between here and the snapshot
	// must leave teardown able to delete the cluster e2ectl created — and
	// only that one.
	bookkeeping, err := json.Marshal(clusterBookkeeping{KindClusterCreated: true})
	if err != nil {
		return err
	}
	meta := entry.Meta
	meta.DriverMeta = bookkeeping
	entry.Meta = meta
	if err := store.UpdateMeta(entry); err != nil {
		return err
	}

	kubeconfig, err := os.ReadFile(entry.KubeconfigPath())
	if err != nil {
		return fmt.Errorf("reading the kubeconfig written by kind: %w", err)
	}

	clusterKey, err := json.Marshal(map[string]string{
		"clusterName": entry.Name,
		"kubeConfig":  string(kubeconfig),
	})
	if err != nil {
		return err
	}
	resources := provisioner.RawResources{"kubernetesCluster": clusterKey}

	meta = entry.Meta
	meta.Status = envstore.StatusReady
	if err := provisioner.WriteSnapshotFile(entry.SnapshotPath(), resources, map[string]any{
		"source": "e2ectl-kind",
	}); err != nil {
		return err
	}
	entry.Meta = meta
	return store.UpdateMeta(entry)
}

// Stop tears the environment down. The cluster to delete is derived from the
// snapshot (the single source of truth); the DriverMeta covers only the
// window between the cluster's creation and the snapshot's writing.
func (d *Driver) Stop(_ *config.File, entry envstore.Entry, store *envstore.Store) error {
	var cluster struct {
		ClusterName string `json:"clusterName"`
	}
	if err := provisioner.ReadSnapshotResource(entry.SnapshotPath(), "kubernetesCluster", &cluster); err != nil {
		// No snapshot: the start failed before one was written. Delete the
		// cluster only if e2ectl itself created it (recorded right after
		// creation) — a pre-existing cluster that merely shares the
		// environment's name (and made `kind create` fail) must survive
		// `stop`. The entry is always removed: a failed start must be
		// recoverable with plain `stop`.
		var bookkeeping clusterBookkeeping
		_ = json.Unmarshal(entry.Meta.DriverMeta, &bookkeeping)
		if bookkeeping.KindClusterCreated {
			if delErr := deleteKindCluster(entry.Name); delErr != nil {
				fmt.Fprintf(os.Stderr, "warning: the kind cluster %q may remain (delete it manually): %v\n", entry.Name, delErr)
			}
		} else if nameTaken(entry.Name) {
			fmt.Fprintf(os.Stderr, "note: a kind cluster named %q exists but e2ectl did not create it; it was left alone\n", entry.Name)
		}
		return store.Delete(entry.Name)
	}
	if cluster.ClusterName != "" {
		if err := deleteKindCluster(cluster.ClusterName); err != nil {
			return fmt.Errorf("deleting kind cluster: %w", err)
		}
	}
	return store.Delete(entry.Name)
}

// nameTaken reports whether `kind get clusters` lists a cluster with this
// name — used only to make the pre-existing-cluster note honest.
func nameTaken(name string) bool {
	out, err := exec.Command("kind", "get", "clusters").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == name {
			return true
		}
	}
	return false
}

// deleteKindCluster removes a kind cluster by its deterministic name.
func deleteKindCluster(name string) error {
	cmd := exec.Command("kind", "delete", "cluster", "--name", name)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func createCluster(entry envstore.Entry, params kindconfig.Config) error {
	args := []string{"create", "cluster", "--name", entry.Name, "--kubeconfig", entry.KubeconfigPath()}
	if params.Version != "" {
		args = append(args, "--image", "kindest/node:v"+params.Version)
	}
	if params.Nodes > 0 {
		cfgPath := filepath.Join(entry.Dir, "kind-config.yaml")
		if err := writeKindConfig(cfgPath, params.Nodes); err != nil {
			return err
		}
		args = append(args, "--config", cfgPath)
	}
	cmd := exec.Command("kind", args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func writeKindConfig(path string, workers int) error {
	body := "kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nnodes:\n- role: control-plane\n"
	for i := 0; i < workers; i++ {
		body += "- role: worker\n"
	}
	return os.WriteFile(path, []byte(body), 0o644)
}
