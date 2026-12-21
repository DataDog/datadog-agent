// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package benchmark

import (
	"errors"
	"fmt"
	"slices"

	"github.com/samber/lo"
)

// Spread describes how a metric varies over the instances of a check, e.g. over the node
// Agents running it: an instance slower than the others weighs little in the mean of all of
// them, which the significance test compares.
type Spread struct {
	// Instances is the largest number of instances in a phase.
	Instances int `json:"instances"`
	// Min, Median and Max are the averages over the phases of the smallest, median and largest
	// of the means of the instances within each phase.
	Min    float64 `json:"min"`
	Median float64 `json:"median"`
	Max    float64 `json:"max"`
}

// InstanceSpread returns the Spread of a version, from the timeseries of each of its instances
// in each phase, phases[i] holding those of the installation running the version within
// windows[i]. Every phase must hold points of at least one instance.
func InstanceSpread(phases [][][]Point, windows []Window) (Spread, error) {
	if len(phases) == 0 || len(phases) != len(windows) {
		return Spread{}, fmt.Errorf("%d phase(s) of timeseries for %d window(s)", len(phases), len(windows))
	}
	var spread Spread
	var errs []error
	for i, series := range phases {
		means := lo.FilterMap(series, func(points []Point, _ int) (float64, bool) {
			return meanWithin(points, windows[i])
		})
		if len(means) == 0 {
			errs = append(errs, fmt.Errorf("phase %d: no data", i+1))
			continue
		}
		slices.Sort(means)
		spread.Instances = max(spread.Instances, len(means))
		spread.Min += means[0]
		spread.Median += median(means)
		spread.Max += means[len(means)-1]
	}
	if len(errs) > 0 {
		return Spread{}, errors.Join(errs...)
	}
	phaseCount := float64(len(phases))
	spread.Min /= phaseCount
	spread.Median /= phaseCount
	spread.Max /= phaseCount
	return spread, nil
}

// meanWithin returns the mean of the points within window, if any.
func meanWithin(points []Point, window Window) (float64, bool) {
	within := lo.Filter(points, func(p Point, _ int) bool {
		return !p.Timestamp.Before(window.From) && p.Timestamp.Before(window.To)
	})
	if len(within) == 0 {
		return 0, false
	}
	return lo.MeanBy(within, func(p Point) float64 { return p.Value }), true
}

// median returns the median of sorted, which isn't empty.
func median(sorted []float64) float64 {
	middle := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[middle]
	}
	return (sorted[middle-1] + sorted[middle]) / 2
}
