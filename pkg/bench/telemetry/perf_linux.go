// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package telemetry

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"strconv"
	"unsafe"

	"golang.org/x/sys/unix"
)

type perfMetric uint8

const (
	perfMetricInstructions perfMetric = iota
	perfMetricCycles
	perfMetricTaskClock
)

type perfCounterFD struct {
	fd     int
	metric perfMetric
}

type perfSession struct {
	fds []perfCounterFD
}

func perfCounterSpecs() []struct {
	metric perfMetric
	typ    uint32
	config uint64
} {
	return []struct {
		metric perfMetric
		typ    uint32
		config uint64
	}{
		{
			metric: perfMetricInstructions,
			typ:    unix.PERF_TYPE_HARDWARE,
			config: unix.PERF_COUNT_HW_INSTRUCTIONS,
		},
		{
			metric: perfMetricCycles,
			typ:    unix.PERF_TYPE_HARDWARE,
			config: unix.PERF_COUNT_HW_CPU_CYCLES,
		},
		{
			metric: perfMetricTaskClock,
			typ:    unix.PERF_TYPE_SOFTWARE,
			config: unix.PERF_COUNT_SW_TASK_CLOCK,
		},
	}
}

func listTaskTIDs(pid int) ([]int, error) {
	entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil {
		return nil, err
	}
	tids := make([]int, 0, len(entries))
	for _, entry := range entries {
		tid, err := strconv.Atoi(entry.Name())
		if err != nil || tid <= 0 {
			continue
		}
		tids = append(tids, tid)
	}
	return tids, nil
}

func startPerfSession(pid int) *perfSession {
	tids, err := listTaskTIDs(pid)
	if err != nil || len(tids) == 0 {
		return nil
	}

	specs := perfCounterSpecs()
	fds := make([]perfCounterFD, 0, len(tids)*len(specs))

	for _, tid := range tids {
		for _, spec := range specs {
			attr := unix.PerfEventAttr{
				Type:   spec.typ,
				Size:   uint32(unsafe.Sizeof(unix.PerfEventAttr{})),
				Config: spec.config,
				Bits: unix.PerfBitDisabled |
					unix.PerfBitInherit |
					unix.PerfBitExcludeKernel |
					unix.PerfBitExcludeHv,
				Read_format: unix.PERF_FORMAT_TOTAL_TIME_ENABLED | unix.PERF_FORMAT_TOTAL_TIME_RUNNING,
			}
			fd, err := unix.PerfEventOpen(&attr, tid, -1, -1, unix.PERF_FLAG_FD_CLOEXEC)
			if err != nil {
				// Thread may have exited during enumeration or counter unavailable.
				if err == unix.ESRCH {
					continue
				}
				continue
			}
			fds = append(fds, perfCounterFD{
				fd:     fd,
				metric: spec.metric,
			})
		}
	}

	if len(fds) == 0 {
		return nil
	}

	for _, cfd := range fds {
		_ = unix.IoctlSetInt(cfd.fd, unix.PERF_EVENT_IOC_RESET, 0)
		_ = unix.IoctlSetInt(cfd.fd, unix.PERF_EVENT_IOC_ENABLE, 0)
	}

	return &perfSession{fds: fds}
}

func (s *perfSession) Stop() (instructions, cycles, taskClockNS uint64) {
	if s == nil || len(s.fds) == 0 {
		return 0, 0, 0
	}

	for _, cfd := range s.fds {
		_ = unix.IoctlSetInt(cfd.fd, unix.PERF_EVENT_IOC_DISABLE, 0)
	}

	var buf [24]byte
	for _, cfd := range s.fds {
		n, err := unix.Read(cfd.fd, buf[:])
		_ = unix.Close(cfd.fd)
		if err != nil || n != len(buf) {
			continue
		}
		raw := binary.LittleEndian.Uint64(buf[0:8])
		enabled := binary.LittleEndian.Uint64(buf[8:16])
		running := binary.LittleEndian.Uint64(buf[16:24])
		scaled := scalePerfCount(raw, enabled, running)
		switch cfd.metric {
		case perfMetricInstructions:
			instructions += scaled
		case perfMetricCycles:
			cycles += scaled
		case perfMetricTaskClock:
			taskClockNS += scaled
		}
	}

	s.fds = nil
	return instructions, cycles, taskClockNS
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
