// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package telemetry

import "math"

type perfSession struct{}

func startPerfSession(int) *perfSession {
	return nil
}

func (s *perfSession) Stop() (instructions, cycles, taskClockNS uint64) {
	return 0, 0, 0
}

func scalePerfCount(raw, enabled, running uint64) uint64 {
	if running == 0 {
		return 0
	}
	if running >= enabled {
		return raw
	}
	return uint64(math.Round(float64(raw) * float64(enabled) / float64(running)))
}
