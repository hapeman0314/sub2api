package service

import (
	"math/rand/v2"
	"time"
)

// jitteredInterval returns base +/- up to ratio (clamped to [0, 0.5]) so
// periodic background loops do not fire in metronomic lockstep across accounts
// or replicas. Short intervals (< 5s, typically unit tests) are returned
// unchanged to keep tests deterministic.
func jitteredInterval(base time.Duration, ratio float64) time.Duration {
	if base < 5*time.Second || ratio <= 0 {
		return base
	}
	if ratio > 0.5 {
		ratio = 0.5
	}
	spread := float64(base) * ratio
	delta := (rand.Float64()*2 - 1) * spread
	next := time.Duration(float64(base) + delta)
	if next < time.Second {
		return time.Second
	}
	return next
}
