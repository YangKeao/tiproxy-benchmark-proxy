// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package telemetry

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config configures host and per-PID telemetry collection during RECORDING windows.
type Config struct {
	BenchCPUs  []int
	ExtCPUs    []int
	EnablePerf bool
}

// Metrics holds the synchronized telemetry captured for one sub-epoch RECORDING window.
type Metrics struct {
	PerfInstructionsU uint64
	PerfCyclesU       uint64
	PerfTaskClockNS   uint64
	SchedRunDelayNS   uint64
	ExtCPUBusyRatio   float64
	CPUFreqMHzMean    float64
}

type cpuStat struct {
	total uint64
	idle  uint64
}

// Window represents an active telemetry sampling window.
type Window struct {
	collector *Collector
	pid       int

	startSchedOK   bool
	startRunDelay  uint64
	startExtStat   map[int]cpuStat
	perf           *perfSession
	freqStop       chan struct{}
	freqWG         sync.WaitGroup
	freqMu         sync.Mutex
	freqSamplesMHz []float64
}

// Collector samples perf, /proc/<pid>/schedstat, /proc/stat, and cpufreq.
type Collector struct {
	cfg Config
}

func NewCollector(cfg Config) *Collector {
	return &Collector{cfg: cfg}
}

// StartWindow begins telemetry collection for targetPID.
func (c *Collector) StartWindow(targetPID int) *Window {
	w := &Window{
		collector: c,
		pid:       targetPID,
		freqStop:  make(chan struct{}),
	}

	if targetPID > 0 {
		if rd, err := ReadSchedRunDelayNS(targetPID); err == nil {
			w.startSchedOK = true
			w.startRunDelay = rd
		}
	}

	if len(c.cfg.ExtCPUs) > 0 {
		if stats, err := readProcStatCPUs(); err == nil {
			w.startExtStat = stats
		}
	}

	if len(c.cfg.BenchCPUs) > 0 {
		w.sampleFreqOnce()
		w.freqWG.Add(1)
		go func() {
			defer w.freqWG.Done()
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-w.freqStop:
					return
				case <-ticker.C:
					w.sampleFreqOnce()
				}
			}
		}()
	}

	if c.cfg.EnablePerf && targetPID > 0 {
		w.perf = startPerfSession(targetPID)
	}

	return w
}

// StopWindow stops collection and computes window telemetry deltas.
func (c *Collector) StopWindow(w *Window) Metrics {
	var m Metrics
	if w == nil {
		return m
	}

	if len(c.cfg.BenchCPUs) > 0 {
		close(w.freqStop)
		w.freqWG.Wait()
		w.sampleFreqOnce()
		w.freqMu.Lock()
		if len(w.freqSamplesMHz) > 0 {
			var sum float64
			for _, f := range w.freqSamplesMHz {
				sum += f
			}
			m.CPUFreqMHzMean = sum / float64(len(w.freqSamplesMHz))
		}
		w.freqMu.Unlock()
	}

	if w.startSchedOK && w.pid > 0 {
		if endRD, err := ReadSchedRunDelayNS(w.pid); err == nil && endRD >= w.startRunDelay {
			m.SchedRunDelayNS = endRD - w.startRunDelay
		}
	}

	if len(w.startExtStat) > 0 && len(c.cfg.ExtCPUs) > 0 {
		if endStat, err := readProcStatCPUs(); err == nil {
			var totalDelta, idleDelta uint64
			for _, cpu := range c.cfg.ExtCPUs {
				s, ok1 := w.startExtStat[cpu]
				e, ok2 := endStat[cpu]
				if ok1 && ok2 && e.total >= s.total && e.idle >= s.idle {
					totalDelta += e.total - s.total
					idleDelta += e.idle - s.idle
				}
			}
			if totalDelta > 0 {
				m.ExtCPUBusyRatio = float64(totalDelta-idleDelta) / float64(totalDelta)
			}
		}
	}

	if w.perf != nil {
		m.PerfInstructionsU, m.PerfCyclesU, m.PerfTaskClockNS = w.perf.Stop()
	}

	return m
}

func (w *Window) sampleFreqOnce() {
	var sum float64
	var cnt int
	for _, cpu := range w.collector.cfg.BenchCPUs {
		path := fmt.Sprintf("/sys/devices/system/cpu/cpu%d/cpufreq/scaling_cur_freq", cpu)
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		khz, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
		if err != nil || khz <= 0 {
			continue
		}
		sum += khz / 1000.0
		cnt++
	}
	if cnt > 0 {
		w.freqMu.Lock()
		w.freqSamplesMHz = append(w.freqSamplesMHz, sum/float64(cnt))
		w.freqMu.Unlock()
	}
}

// ReadSchedRunDelayNS reads field 1 (run_delay in ns) from /proc/<pid>/schedstat.
func ReadSchedRunDelayNS(pid int) (uint64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/schedstat", pid))
	if err != nil {
		return 0, err
	}
	return ParseSchedstat(string(data))
}

// ParseSchedstat extracts run_delay_ns (field index 1) from /proc/<pid>/schedstat content.
func ParseSchedstat(content string) (uint64, error) {
	fields := strings.Fields(content)
	if len(fields) < 2 {
		return 0, fmt.Errorf("unexpected schedstat format: %q", content)
	}
	return strconv.ParseUint(fields[1], 10, 64)
}

func readProcStatCPUs() (map[int]cpuStat, error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return nil, err
	}
	return ParseProcStat(string(data)), nil
}

// ParseProcStat parses per-CPU total and idle jiffies from /proc/stat content.
func ParseProcStat(content string) map[int]cpuStat {
	out := make(map[int]cpuStat)
	for _, line := range strings.Split(content, "\n") {
		if !strings.HasPrefix(line, "cpu") || strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		cpuID, err := strconv.Atoi(strings.TrimPrefix(fields[0], "cpu"))
		if err != nil {
			continue
		}
		var total, idle uint64
		for i, f := range fields[1:] {
			v, err := strconv.ParseUint(f, 10, 64)
			if err != nil {
				continue
			}
			total += v
			// fields[4] = idle, fields[5] = iowait (index 3 and 4 in fields[1:])
			if i == 3 || i == 4 {
				idle += v
			}
		}
		out[cpuID] = cpuStat{total: total, idle: idle}
	}
	return out
}

// ParseCPUList parses CPU list specs like "0-5,12-17" or "6,7" into deduplicated sorted IDs.
func ParseCPUList(spec string) ([]int, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	seen := make(map[int]bool)
	var cpus []int
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if dash := strings.IndexByte(part, '-'); dash >= 0 {
			lo, err1 := strconv.Atoi(strings.TrimSpace(part[:dash]))
			hi, err2 := strconv.Atoi(strings.TrimSpace(part[dash+1:]))
			if err1 != nil || err2 != nil || lo < 0 || hi < lo {
				return nil, fmt.Errorf("invalid CPU range %q", part)
			}
			for c := lo; c <= hi; c++ {
				if !seen[c] {
					seen[c] = true
					cpus = append(cpus, c)
				}
			}
		} else {
			c, err := strconv.Atoi(part)
			if err != nil || c < 0 {
				return nil, fmt.Errorf("invalid CPU id %q", part)
			}
			if !seen[c] {
				seen[c] = true
				cpus = append(cpus, c)
			}
		}
	}
	return cpus, nil
}
