// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParsePerfCSV(t *testing.T) {
	csv := `1234567,,instructions:u,1000000,100.00,,
2345678,,cycles:u,1000000,100.00,,
12.345,msec,task-clock:u,1000000,100.00,,
`
	inst, cyc, tc := ParsePerfCSV(csv)
	require.Equal(t, uint64(1234567), inst)
	require.Equal(t, uint64(2345678), cyc)
	require.Equal(t, uint64(12345000), tc)

	// Graceful handling of <not counted>
	csvNotCounted := `<not counted>,,instructions:u,0,100.00,,
<not counted>,,cycles:u,0,100.00,,
<not counted>,msec,task-clock:u,0,100.00,,
`
	inst, cyc, tc = ParsePerfCSV(csvNotCounted)
	require.Equal(t, uint64(0), inst)
	require.Equal(t, uint64(0), cyc)
	require.Equal(t, uint64(0), tc)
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
