// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package checks

import (
	"math/rand"
	"os/user"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/process/procutil"
)

func GetTestGroupID(groupID int32) func() int32 {
	return func() int32 {
		return groupID
	}
}

// GetChunkingOption returns chunking and no chunking RunOptions
func GetChunkingOption(noChunking bool) *RunOptions {
	return &RunOptions{RunStandard: true, NoChunking: noChunking}
}

func MakeProcessWithCreateTime(pid int32, cmdline string, createTime int64) *procutil.Process {
	p := MakeProcess(pid, cmdline)
	p.Stats.CreateTime = createTime
	return p
}

func MakeProcess(pid int32, cmdline string) *procutil.Process {
	return &procutil.Process{
		Pid:     pid,
		Cmdline: strings.Split(cmdline, " "),
		Stats:   MakeProcessStats(),
	}
}

func MakeProcessStats() *procutil.Stats {
	return &procutil.Stats{
		CPUPercent: &procutil.CPUPercentStat{
			UserPct:   float64(rand.Uint64()),
			SystemPct: float64(rand.Uint64()),
		},
		MemInfo: &procutil.MemoryInfoStat{
			RSS: rand.Uint64(),
			VMS: rand.Uint64(),
		},
		MemInfoEx:   &procutil.MemoryInfoExStat{},
		IOStat:      &procutil.IOCountersStat{},
		CtxSwitches: &procutil.NumCtxSwitchesStat{},
	}
}

func (p *LookupIDProbe) SetLookupFunc(fn func(uid string) (*user.User, error)) {
	p.lookupID = fn
}
