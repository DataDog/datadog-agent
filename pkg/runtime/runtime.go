// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package runtime defines limits for the Go runtime
package runtime

import (
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/util/log"

	"go.uber.org/automaxprocs/maxprocs"
)

const (
	gomaxprocsKey = "GOMAXPROCS"
)

// SetMaxProcsOption customizes the behavior of SetMaxProcs.
type SetMaxProcsOption func(*setMaxProcsOptions)

type setMaxProcsOptions struct {
	// maxProcsWithoutCPULimit caps GOMAXPROCS when no CPU quota is detected and
	// the GOMAXPROCS environment variable is unset. Values <= 0 disable the cap.
	maxProcsWithoutCPULimit int
}

// WithMaxProcsWithoutCPULimit caps GOMAXPROCS at n when no CPU quota is detected
// for the process and the GOMAXPROCS environment variable is unset. In that
// situation GOMAXPROCS defaults to the number of host CPUs, which on very large
// hosts makes the Go runtime and garbage collector scale with the host rather
// than with the process' actual workload. n <= 0 disables the cap. The cap never
// raises GOMAXPROCS and never lowers it below the floor of 2, and it is ignored
// when a CPU quota exists or GOMAXPROCS is set in the environment.
//
// Applying the cap pins GOMAXPROCS for the process lifetime: any explicit
// runtime.GOMAXPROCS call, including this one, disables the Go runtime's
// automatic in-place GOMAXPROCS updates (Go 1.25+), which otherwise follow
// cgroup CPU limit changes. A CPU limit applied after startup is therefore only
// picked up after a restart.
func WithMaxProcsWithoutCPULimit(n int) SetMaxProcsOption {
	return func(o *setMaxProcsOptions) {
		o.maxProcsWithoutCPULimit = n
	}
}

// autoSetMaxProcs runs automaxprocs and reports whether a cgroup CPU quota was
// detected for the current process. automaxprocs does not expose the quota
// status through its public API, but it only invokes the RoundQuotaFunc option
// when it found a quota (behavior of automaxprocs v1.6.0), so that callback
// doubles as the detector. It is a package variable so tests can simulate quota
// detection on any OS.
var autoSetMaxProcs = func(minGOMAXPROCS int) (quotaDetected bool, err error) {
	quotaSeen := false
	_, err = maxprocs.Set(
		maxprocs.Logger(log.Debugf),
		maxprocs.Min(minGOMAXPROCS),
		maxprocs.RoundQuotaFunc(func(v float64) int {
			quotaSeen = true
			// Same rounding as automaxprocs' DefaultRoundFunc.
			return int(math.Floor(v))
		}),
	)
	return quotaSeen, err
}

// SetMaxProcs sets the GOMAXPROCS for the go runtime to a sane value
func SetMaxProcs(opts ...SetMaxProcsOption) bool {
	var options setMaxProcsOptions
	for _, opt := range opts {
		opt(&options)
	}

	defer func() {
		log.Infof("runtime: set GOMAXPROCS to: %d", runtime.GOMAXPROCS(0))
	}()

	// minGOMAXPROCS ensures at least 2 Ps regardless of cgroup CPU quota. A single P
	// serializes all goroutines onto one OS thread, which stalls event pipelines in
	// constrained environments (e.g. <=1 vCPU on ECS Fargate).
	const minGOMAXPROCS = 2

	var set bool
	// Sets GOMAXPROCS to the number of vCPUs allocated to the process in Linux cgroup
	// environments (Docker, Kubernetes, ECS). maxprocs.Min enforces the floor above.
	quotaDetected, err := autoSetMaxProcs(minGOMAXPROCS)
	if err != nil {
		log.Errorf("runtime: error auto-setting maxprocs: %v ", err)
	} else {
		set = true
		if quotaDetected {
			log.Infof("runtime: GOMAXPROCS determined from cgroup CPU quota")
		}
	}

	if max, exists := os.LookupEnv(gomaxprocsKey); exists {
		if max == "" {
			log.Errorf("runtime: GOMAXPROCS value was empty string")
			return set
		}

		_, err = strconv.Atoi(max)
		if err == nil {
			// Go runtime will already have parsed the integer and set it properly.
			log.Infof("runtime: GOMAXPROCS set from environment: %s", max)
			return set
		}

		if before, ok := strings.CutSuffix(max, "m"); ok {
			// Value represented as millicpus.
			trimmed := before
			milliCPUs, err := strconv.Atoi(trimmed)
			if err != nil {
				log.Errorf("runtime: error parsing GOMAXPROCS milliCPUs value: %v", max)
				return set
			}

			cpus := milliCPUs / 1000
			if cpus < minGOMAXPROCS {
				cpus = minGOMAXPROCS
			}
			log.Infof("runtime: GOMAXPROCS millicpu configuration: %s (resolved to %d CPUs), setting GOMAXPROCS to %d", max, milliCPUs/1000, cpus)
			runtime.GOMAXPROCS(cpus)
			set = true
			return set
		}

		log.Errorf(
			"runtime: unhandled GOMAXPROCS value: %s", max)
		return set
	}

	// No GOMAXPROCS environment variable is set. If no CPU quota was detected
	// either (the container has no CPU limit, the node enforces no CFS quota, or
	// the platform has no cgroups at all), automaxprocs left GOMAXPROCS at the
	// host's CPU count. Cap it so the runtime and GC don't scale with the host.
	// An error from automaxprocs means quota detection failed, not that no quota
	// exists, so the cap is skipped in that case too.
	if limit := options.maxProcsWithoutCPULimit; limit > 0 && err == nil && !quotaDetected {
		if current := runtime.GOMAXPROCS(0); current > limit {
			if limit < minGOMAXPROCS {
				limit = minGOMAXPROCS
			}
			log.Infof(
				"runtime: no CPU quota detected and no GOMAXPROCS environment variable set: capping GOMAXPROCS at %d (was %d)",
				limit, current)
			runtime.GOMAXPROCS(limit)
		}
	}

	return set
}

// NumVCPU returns the number of virtualizes CPUs available to the process. It should be used instead of
// runtime.NumCPU() in virtualized environments like K8s to ensure that processes don't attempt to
// over-subscribe CPUs. For example, on a 16 vCPU machine in a docker container allocated 8 vCPUs,
// runtime.NumCPU() will return 16 but NumVCPU() will return 8.
func NumVCPU() int {
	// Value < 1 returns the current value without altering it.
	return runtime.GOMAXPROCS(0)
}
