// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package platformtest

import (
	"fmt"
	"path"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// Mutator derives a variant of a platform, such as one where a link went down,
// so time-varying and degraded cases apply to every platform instead of each
// becoming a fixture of its own.
type Mutator func(*Platform) error

// Apply returns a copy of p with the mutators applied in order. p is not
// changed.
func Apply(p *Platform, mutators ...Mutator) (*Platform, error) {
	out := p.Clone()
	for _, mutate := range mutators {
		if err := mutate(out); err != nil {
			return nil, fmt.Errorf("platform %s: %w", p.Name, err)
		}
	}
	return out, nil
}

// WithLinkDown takes one NVLink port of a GPU down: its state reads DISABLED
// and its remote end is no longer reported, as for a port that never trained.
// Only the local port changes; the far end of a GPU-to-GPU link is the other
// GPU's port, taken down with a second WithLinkDown.
func WithLinkDown(gpu, port int) Mutator {
	return func(p *Platform) error {
		if gpu < 0 || gpu >= len(p.GPUs) {
			return fmt.Errorf("WithLinkDown: no GPU %d", gpu)
		}
		links := p.GPUs[gpu].Links
		if port < 0 || port >= len(links) {
			return fmt.Errorf("WithLinkDown: GPU %d has no port %d", gpu, port)
		}
		links[port].State = OK(nvml.FEATURE_DISABLED)
		links[port].RemoteType = Fail[nvml.IntNvLinkDeviceType](nvml.ERROR_NOT_SUPPORTED)
		links[port].RemotePCI = Fail[nvml.PciInfo](nvml.ERROR_NOT_SUPPORTED)
		return nil
	}
}

// WithDeviceRemoved takes a GPU off the bus: NVML no longer enumerates it, the
// GPUs after it move down one index, and its sysfs and /proc entries are gone.
// The other GPUs still report their NVLinks to it, which no longer resolve to
// a GPU of the host; that is the case this mutator exists to exercise.
func WithDeviceRemoved(gpu int) Mutator {
	return func(p *Platform) error {
		if gpu < 0 || gpu >= len(p.GPUs) {
			return fmt.Errorf("WithDeviceRemoved: no GPU %d", gpu)
		}
		if removed := p.GPUs[gpu].PCI; removed.Ret == nvml.SUCCESS {
			busID := BusID(removed.Value)
			if link, ok := p.Sys.Get(path.Join("bus/pci/devices", busID)); ok {
				p.Sys.Remove(path.Clean(path.Join("bus/pci/devices", link.Link)))
			}
			p.Sys.Remove(path.Join("bus/pci/devices", busID))
			p.Proc.Remove(path.Join("driver/nvidia/gpus", busID))
		}
		p.GPUs = append(p.GPUs[:gpu], p.GPUs[gpu+1:]...)

		renumber := func(i int) int {
			if i > gpu {
				return i - 1
			}
			return i
		}
		pairs := make(map[PairKey]Pair, len(p.Pairs))
		for key, pair := range p.Pairs {
			if key.From == gpu || key.To == gpu {
				continue
			}
			pairs[PairKey{From: renumber(key.From), To: renumber(key.To)}] = pair
		}
		p.Pairs = pairs
		return nil
	}
}
