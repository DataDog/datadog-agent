// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package daemon runs installer daemon commands for the fleet and installer e2e tests, and holds
// the payloads they exchange with the daemon.
package daemon

import "encoding/json"

// PackageEntry is a package entry in the catalog passed to `datadog-installer daemon set-catalog`.
type PackageEntry struct {
	Package string `json:"package"`
	Version string `json:"version"`
	URL     string `json:"url"`
}

// Catalog is the catalog passed to `datadog-installer daemon set-catalog`.
type Catalog struct {
	Packages []PackageEntry `json:"packages"`
}

// StableExperimentStatus is the stable and experiment value of a package version or config.
type StableExperimentStatus struct {
	Stable     string `json:"Stable"`
	Experiment string `json:"Experiment"`
}

// PackageStatus holds the version and config states of every package, as reported by
// `datadog-installer status --json` and `installer get-states`.
type PackageStatus struct {
	States       map[string]StableExperimentStatus `json:"states"`
	ConfigStates map[string]StableExperimentStatus `json:"config_states"`
}

// InstallerStatus is the output of `datadog-installer status --json`.
type InstallerStatus struct {
	Version  string        `json:"version"`
	Packages PackageStatus `json:"packages"`
}

// RemoteConfigState is the state of the remote config.
type RemoteConfigState struct {
	Packages      []RemoteConfigStatePackage `json:"remote_config_state"`
	SecretsPubKey string                     `json:"secrets_pub_key,omitempty"`
}

// RemoteConfigStatePackage is the state of a package in the remote config.
type RemoteConfigStatePackage struct {
	Package                 string `json:"package"`
	StableVersion           string `json:"stable_version"`
	ExperimentVersion       string `json:"experiment_version"`
	StableConfigVersion     string `json:"stable_config_version"`
	ExperimentConfigVersion string `json:"experiment_config_version"`
	// RunningConfigVersion is the config_id the installer daemon read when it started.
	RunningConfigVersion string            `json:"running_config_version"`
	ProcessStates        map[string]string `json:"process_states"`
	// Task is the last remote task the daemon executed for the package.
	Task *RemoteConfigStateTask `json:"task,omitempty"`
}

// RemoteConfigStateTask is the state of the last remote task the daemon executed for a package.
type RemoteConfigStateTask struct {
	ID string `json:"id"`
	// State is the numeric value of pbgo.TaskState: the daemon encodes its protobuf state with
	// encoding/json, which writes enums as numbers.
	State int                         `json:"state"`
	Error *RemoteConfigStateTaskError `json:"error,omitempty"`
}

// RemoteConfigStateTaskError is the error a failed remote task reported.
type RemoteConfigStateTaskError struct {
	Code    uint64 `json:"code"`
	Message string `json:"message"`
}

// Task states, mirroring pbgo.TaskState.
const (
	TaskStateDone  = 2
	TaskStateError = 4
)

// FileOperationType is the type of operation to perform on the config.
type FileOperationType string

const (
	// FileOperationMergePatch merges the config at the given path with the given JSON merge patch (RFC 7396).
	FileOperationMergePatch FileOperationType = "merge-patch"
	// FileOperationJQ transforms the config at the given path by running a jq transform over it.
	FileOperationJQ FileOperationType = "jq"
)

// ConfigOperations is the list of operations to perform on the config.
type ConfigOperations struct {
	DeploymentID   string          `json:"deployment_id"`
	FileOperations []FileOperation `json:"file_operations"`
}

// FileOperation is the operation to perform on a config.
type FileOperation struct {
	FileOperationType FileOperationType `json:"file_op"`
	FilePath          string            `json:"file_path"`
	Patch             json.RawMessage   `json:"patch,omitempty"`
	Transform         string            `json:"transform,omitempty"`
	Arguments         json.RawMessage   `json:"arguments,omitempty"`
}
