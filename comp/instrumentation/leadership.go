// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package instrumentation

import (
	"sync/atomic"

	"github.com/DataDog/datadog-agent/comp/instrumentation/common"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/leaderelection"
)

// globalLeaderChecker resolves the Cluster Agent's global leader engine lazily.
// The engine is created by the start command after Fx has started components, so
// it may not exist when components are constructed.
type globalLeaderChecker struct {
	engine atomic.Pointer[leaderelection.LeaderEngine]
}

func newLeaderChecker() common.LeaderChecker {
	return &globalLeaderChecker{}
}

// IsLeader returns false until the global leader engine has been created and initialized.
func (c *globalLeaderChecker) IsLeader() bool {
	le := c.engine.Load()
	if le == nil {
		var err error
		if le, err = leaderelection.GetLeaderEngine(); err != nil {
			return false
		}
		c.engine.Store(le)
	}
	return le.IsLeader()
}
