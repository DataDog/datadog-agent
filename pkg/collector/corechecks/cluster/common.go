// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package cluster

import (
	"errors"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/leaderelection"
)

// RunLeaderElection runs the leader election engine and identifies the leader.
// It returns leader name and a nil error if leader.
// It returns leader name and a ErrNotLeader error if not leader.
func RunLeaderElection() (string, error) {
	leaderEngine, err := leaderelection.GetLeaderEngine()
	if err != nil {
		return "", err
	}

	err = leaderEngine.EnsureLeaderElectionRuns()
	if err != nil {
		return "", err
	}

	if !leaderEngine.IsLeader() {
		return leaderEngine.GetLeader(), apiserver.ErrNotLeader
	}

	return leaderEngine.GetLeader(), nil
}

// IsLeader tells whether this replica of the Cluster Agent is the leader, for
// the checks that only report from the leader (job_scheduler_events,
// job_scheduler_goodput, gpu_topology). When leader_election is off, no replica
// is the leader: it returns false and no error, and the caller warns about it
// once. A replica that is not the leader returns false and no error. Any other
// error means the leader is unknown: the caller must behave as a follower and
// report the error.
func IsLeader(cfg model.Reader) (bool, error) {
	if !cfg.GetBool("leader_election") {
		return false, nil
	}
	_, err := RunLeaderElection()
	if errors.Is(err, apiserver.ErrNotLeader) {
		return false, nil
	}
	return err == nil, err
}
