// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scoring

import "math"

// HalfGaussianOverlap computes the overlap between two right-sided half-Gaussians:
// one centered at predTS (the prediction) and one at gtTS (ground truth).
func HalfGaussianOverlap(predTS, gtTS int64, sigma float64) float64 {
	d := float64(predTS - gtTS)
	return NumericalOverlapHalfHalf(d, sigma)
}

// NumericalOverlapHalfHalf computes the overlap integral between two right-sided
// half-Gaussians numerically using the trapezoidal rule.
func NumericalOverlapHalfHalf(d, sigma float64) float64 {
	// Integration range: cover from the leftmost center to 5*sigma past the rightmost.
	lower := math.Min(0, d)
	upper := math.Max(0, d) + 5*sigma

	nSteps := 1000
	dt := (upper - lower) / float64(nSteps)

	var overlap float64
	for i := 0; i <= nSteps; i++ {
		t := lower + float64(i)*dt

		var predDensity float64
		if t >= d {
			predDensity = 2.0 * scoreGaussianPDF(t-d, sigma)
		}

		var gtDensity float64
		if t >= 0 {
			gtDensity = 2.0 * scoreGaussianPDF(t, sigma)
		}

		minDensity := math.Min(predDensity, gtDensity)
		if i == 0 || i == nSteps {
			overlap += minDensity * dt / 2
		} else {
			overlap += minDensity * dt
		}
	}

	if overlap < 0 {
		overlap = 0
	}
	if overlap > 1 {
		overlap = 1
	}
	return overlap
}

func scoreGaussianPDF(x, sigma float64) float64 {
	return math.Exp(-x*x/(2*sigma*sigma)) / (sigma * math.Sqrt(2*math.Pi))
}
