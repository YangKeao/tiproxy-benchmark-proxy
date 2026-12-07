// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package epoch

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
)

// EpochSummary matches docs/architecture-route-a.md section 4.1.
type EpochSummary struct {
	BlockID           int     `json:"block_id"`
	PairOrder         string  `json:"pair_order"`
	Backend           string  `json:"backend"`
	TiDBPID           int     `json:"tidb_pid"`
	StartTSNS         int64   `json:"start_ts_ns"`
	EndTSNS           int64   `json:"end_ts_ns"`
	WarmupMS          float64 `json:"warmup_ms"`
	DrainMS           float64 `json:"drain_ms"`
	SampleCount       int     `json:"sample_count"`
	PerfInstructionsU uint64  `json:"perf_instructions_u"`
	PerfCyclesU       uint64  `json:"perf_cycles_u"`
	PerfTaskClockNS   uint64  `json:"perf_task_clock_ns"`
	SchedRunDelayNS   uint64  `json:"sched_run_delay_ns"`
	ExtCPUBusyRatio   float64 `json:"ext_cpu_busy_ratio"`
	CPUFreqMHzMean    float64 `json:"cpu_freq_mhz_mean"`
}

// SampleEntry matches docs/architecture-route-a.md section 4.2.
type SampleEntry struct {
	BlockID      int    `json:"block_id"`
	Backend      string `json:"backend"`
	ConnID       uint64 `json:"conn_id"`
	Fingerprint  string `json:"fingerprint"`
	TxnSeq       uint64 `json:"txn_seq"`
	IsRollback   bool   `json:"is_rollback"`
	BackendRTTNS int64  `json:"backend_rtt_ns"`
}

type writeItem struct {
	sample  SampleEntry
	barrier chan struct{}
}

// jsonlWriter asynchronously serializes samples.jsonl with barrier flushes,
// and synchronously writes epoch_summary.jsonl.
type jsonlWriter struct {
	outDir        string
	samplesFile   *os.File
	samplesBuf    *bufio.Writer
	summaryFile   *os.File
	summaryMu     sync.Mutex
	ch            chan writeItem
	done          chan struct{}
	closeOnce     sync.Once
	samplesTotal  atomic.Int64
	droppedTotal  atomic.Int64
}

func newJSONLWriter(outDir string) (*jsonlWriter, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}
	sf, err := os.Create(filepath.Join(outDir, "samples.jsonl"))
	if err != nil {
		return nil, err
	}
	ef, err := os.Create(filepath.Join(outDir, "epoch_summary.jsonl"))
	if err != nil {
		_ = sf.Close()
		return nil, err
	}
	w := &jsonlWriter{
		outDir:      outDir,
		samplesFile: sf,
		samplesBuf:  bufio.NewWriterSize(sf, 256*1024),
		summaryFile: ef,
		ch:          make(chan writeItem, 131072),
		done:        make(chan struct{}),
	}
	go w.loop()
	return w, nil
}

func (w *jsonlWriter) loop() {
	defer close(w.done)
	enc := json.NewEncoder(w.samplesBuf)
	enc.SetEscapeHTML(false)
	for item := range w.ch {
		if item.barrier != nil {
			_ = w.samplesBuf.Flush()
			close(item.barrier)
			continue
		}
		if err := enc.Encode(item.sample); err == nil {
			w.samplesTotal.Add(1)
		}
	}
	_ = w.samplesBuf.Flush()
}

func (w *jsonlWriter) EnqueueSample(s SampleEntry) bool {
	select {
	case w.ch <- writeItem{sample: s}:
		return true
	default:
		w.droppedTotal.Add(1)
		return false
	}
}

func (w *jsonlWriter) FlushBarrier() {
	b := make(chan struct{})
	w.ch <- writeItem{barrier: b}
	<-b
}

func (w *jsonlWriter) WriteSummary(s EpochSummary) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	w.summaryMu.Lock()
	defer w.summaryMu.Unlock()
	_, err = w.summaryFile.Write(append(data, '\n'))
	return err
}

func (w *jsonlWriter) WriteJSONFile(name string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(w.outDir, name), append(data, '\n'), 0o644)
}

func (w *jsonlWriter) Close() error {
	var err1, err2 error
	w.closeOnce.Do(func() {
		close(w.ch)
		<-w.done
		err1 = w.samplesFile.Close()
		w.summaryMu.Lock()
		err2 = w.summaryFile.Close()
		w.summaryMu.Unlock()
	})
	if err1 != nil {
		return err1
	}
	return err2
}
