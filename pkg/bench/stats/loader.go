// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package stats

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/bench/epoch"
)

// LoadDataset reads epoch_summary.jsonl, samples.jsonl, and optional fingerprints.json from dir.
func LoadDataset(dir string) (*RawDataset, error) {
	ds := &RawDataset{
		Fingerprints: make(map[string]string),
	}
	if err := readJSONL(filepath.Join(dir, "epoch_summary.jsonl"), func(line []byte) error {
		var s epoch.EpochSummary
		if err := json.Unmarshal(line, &s); err != nil {
			return err
		}
		ds.Summaries = append(ds.Summaries, s)
		return nil
	}); err != nil {
		return nil, err
	}

	if err := readJSONL(filepath.Join(dir, "samples.jsonl"), func(line []byte) error {
		var s epoch.SampleEntry
		if err := json.Unmarshal(line, &s); err != nil {
			return err
		}
		ds.Samples = append(ds.Samples, s)
		return nil
	}); err != nil {
		return nil, err
	}

	if data, err := os.ReadFile(filepath.Join(dir, "fingerprints.json")); err == nil {
		_ = json.Unmarshal(data, &ds.Fingerprints)
	}
	return ds, nil
}

func readJSONL(path string, fn func([]byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		if err := fn(line); err != nil {
			return err
		}
	}
	return sc.Err()
}
