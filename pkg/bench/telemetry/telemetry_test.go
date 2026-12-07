// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"os"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScalePerfCount(t *testing.T) {
	require.Equal(t, uint64(0), scalePerfCount(1234, 1000, 0))
	require.Equal(t, uint64(1234), scalePerfCount(1234, 1000, 1000))
	require.Equal(t, uint64(1234), scalePerfCount(1234, 1000, 1200))
	require.Equal(t, uint64(2468), scalePerfCount(1234, 2000, 1000))
	require.Equal(t, uint64(3000), scalePerfCount(1000, 3000, 1000))
}

func TestParseCPUList(t *testing.T) {
	cpus, err := ParseCPUList("0-3,6,7,2-4")
	require.NoError(t, err)
	require.Equal(t, []int{0, 1, 2, 3, 6, 7, 4}, cpus)

	_, err = ParseCPUList("5-2")
	require.Error(t, err)
}

func TestParseSchedstatAndProcStat(t *testing.T) {
	rd, err := ParseSchedstat("123456 789012 42\n")
	require.NoError(t, err)
	require.Equal(t, uint64(789012), rd)

	procStat := `cpu  100 0 50 1000 10 0 0 0 0 0
cpu0 50 0 25 500 5 0 0 0 0 0
cpu1 50 0 25 500 5 0 0 0 0 0
`
	parsed := ParseProcStat(procStat)
	require.Len(t, parsed, 2)
	require.Equal(t, uint64(580), parsed[0].total)
	require.Equal(t, uint64(505), parsed[0].idle)
}

func TestCollectorSelfWindow(t *testing.T) {
	c := NewCollector(Config{
		BenchCPUs:  []int{0},
		ExtCPUs:    []int{0},
		EnablePerf: false,
	})
	w := c.StartWindow(os.Getpid())
	var x uint64
	for i := 0; i < 100000; i++ {
		x += uint64(i)
	}
	_ = x
	m := c.StopWindow(w)
	require.GreaterOrEqual(t, m.ExtCPUBusyRatio, 0.0)
	require.LessOrEqual(t, m.ExtCPUBusyRatio, 1.0)
}

func TestCollectorSelfWindowWithPerf(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("perf_event_open is Linux-only")
	}

	c := NewCollector(Config{
		BenchCPUs:  []int{0},
		ExtCPUs:    []int{0},
		EnablePerf: true,
	})
	w := c.StartWindow(os.Getpid())

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		var y uint64
		for i := 0; i < 5_000_000; i++ {
			y += uint64(i) * 3
		}
		_ = y
	}()

	var x uint64
	for i := 0; i < 5_000_000; i++ {
		x += uint64(i) * 7
	}
	_ = x
	wg.Wait()

	m := c.StopWindow(w)
	t.Logf("perf counters: inst=%d cycles=%d task_clock_ns=%d", m.PerfInstructionsU, m.PerfCyclesU, m.PerfTaskClockNS)
	require.Greater(t, m.PerfInstructionsU, uint64(0))
	require.Greater(t, m.PerfCyclesU, uint64(0))
	require.Greater(t, m.PerfTaskClockNS, uint64(0))
}
