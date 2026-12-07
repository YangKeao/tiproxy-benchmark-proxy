// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package fingerprint

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/proxy/backend"
	pnet "github.com/YangKeao/tiproxy-benchmark-proxy/pkg/proxy/net"
	"github.com/pingcap/tidb/pkg/parser"
)

const maxRawCacheEntries = 16384

// SampleRecord is a single normalized sample ready to be written to samples.jsonl.
type SampleRecord struct {
	ConnID       uint64
	Fingerprint  string
	TxnSeq       uint64
	IsRollback   bool
	BackendRTTNS int64
}

type connState struct {
	stmts         map[uint32]string
	txnSeq        uint64
	inExplicitTxn bool
	txnRTTNS      int64
	txnMarkers    uint32
}

const (
	markerStock uint32 = 1 << iota
	markerOrderLine
	markerNewOrder
	markerOrders
	markerCustomer
	markerHistory
	markerWarehouse
	markerDistrict
	markerUpdate
	markerInsert
	markerDelete
)

// Tracker normalizes SQL queries, tracks per-connection prepared statements and transactions,
// and emits statement-level and transaction-level fingerprints.
type Tracker struct {
	mu       sync.Mutex
	rawCache map[string]string // raw SQL -> fpID
	catalog  map[string]string // fpID -> normalized SQL
	conns    map[uint64]*connState
}

func NewTracker() *Tracker {
	return &Tracker{
		rawCache: make(map[string]string, 256),
		catalog:  make(map[string]string, 256),
		conns:    make(map[uint64]*connState, 64),
	}
}

func (t *Tracker) getOrCreateConnLocked(connID uint64) *connState {
	st, ok := t.conns[connID]
	if !ok {
		st = &connState{
			stmts: make(map[uint32]string, 16),
		}
		t.conns[connID] = st
	}
	return st
}

func (t *Tracker) normalizeLocked(rawSQL string) (fpID, normSQL string) {
	if id, ok := t.rawCache[rawSQL]; ok {
		return id, t.catalog[id]
	}
	normSQL = parser.Normalize(rawSQL, "ON")
	if normSQL == "" {
		normSQL = strings.TrimSpace(rawSQL)
	}
	sum := sha256.Sum256([]byte(normSQL))
	fpID = "sql:" + hex.EncodeToString(sum[:6])
	if len(t.rawCache) >= maxRawCacheEntries {
		clear(t.rawCache)
	}
	t.rawCache[rawSQL] = fpID
	t.catalog[fpID] = normSQL
	return fpID, normSQL
}

// OnConnClosed cleans up per-connection prepared statement and transaction state.
func (t *Tracker) OnConnClosed(connID uint64) {
	t.mu.Lock()
	delete(t.conns, connID)
	t.mu.Unlock()
}

// SnapshotCatalog returns a copy of all seen fingerprints to their normalized SQL representations.
func (t *Tracker) SnapshotCatalog() map[string]string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]string, len(t.catalog))
	for k, v := range t.catalog {
		out[k] = v
	}
	return out
}

// Record processes a completed command sample and returns zero or more SampleRecords.
func (t *Tracker) Record(sample backend.CmdSample) []SampleRecord {
	if sample.IsInternal {
		return nil
	}
	switch sample.Cmd {
	case pnet.ComQuit, pnet.ComStmtClose, pnet.ComStmtSendLongData, pnet.ComStmtReset:
		if sample.Cmd == pnet.ComStmtClose {
			t.mu.Lock()
			if st, ok := t.conns[sample.ConnID]; ok {
				delete(st.stmts, sample.StmtID)
			}
			t.mu.Unlock()
		} else if sample.Cmd == pnet.ComQuit {
			t.OnConnClosed(sample.ConnID)
		}
		return nil
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	st := t.getOrCreateConnLocked(sample.ConnID)

	if sample.Cmd == pnet.ComStmtPrepare {
		fpID, _ := t.normalizeLocked(sample.SQL)
		if !sample.IsError && sample.StmtID > 0 {
			st.stmts[sample.StmtID] = fpID
		}
		prepFP := "prep:" + fpID
		t.catalog[prepFP] = "PREPARE " + t.catalog[fpID]
		return []SampleRecord{{
			ConnID:       sample.ConnID,
			Fingerprint:  prepFP,
			TxnSeq:       st.txnSeq,
			IsRollback:   false,
			BackendRTTNS: sample.BackendRTTNS,
		}}
	}

	var fpID, normSQL string
	switch sample.Cmd {
	case pnet.ComStmtExecute:
		if id, ok := st.stmts[sample.StmtID]; ok {
			fpID = id
			normSQL = t.catalog[id]
		} else {
			fpID = fmt.Sprintf("stmt:%d", sample.StmtID)
			t.catalog[fpID] = fpID
		}
	case pnet.ComQuery:
		fpID, normSQL = t.normalizeLocked(sample.SQL)
	default:
		fpID = "cmd:" + sample.Cmd.String()
		t.catalog[fpID] = sample.Cmd.String()
	}

	upper := strings.ToUpper(strings.TrimSpace(sample.SQL))
	isBegin := sample.Cmd == pnet.ComQuery && (upper == "BEGIN" || strings.HasPrefix(upper, "BEGIN ") || strings.HasPrefix(upper, "START TRANSACTION"))
	isCommit := sample.Cmd == pnet.ComQuery && (upper == "COMMIT" || strings.HasPrefix(upper, "COMMIT "))
	isRollback := sample.Cmd == pnet.ComQuery && (upper == "ROLLBACK" || strings.HasPrefix(upper, "ROLLBACK "))

	if isBegin {
		st.txnSeq++
		st.inExplicitTxn = true
		st.txnRTTNS = sample.BackendRTTNS
		st.txnMarkers = 0
		return []SampleRecord{{
			ConnID:       sample.ConnID,
			Fingerprint:  fpID,
			TxnSeq:       st.txnSeq,
			IsRollback:   false,
			BackendRTTNS: sample.BackendRTTNS,
		}}
	}

	if st.inExplicitTxn {
		st.txnRTTNS += sample.BackendRTTNS
		st.txnMarkers |= classifySQLMarkers(normSQL)
		if isCommit || isRollback {
			txnName := classifyTPCCTransaction(st.txnMarkers)
			txnFP := "txn:" + txnName
			t.catalog[txnFP] = "Explicit transaction (" + txnName + ")"
			totalRTT := st.txnRTTNS
			seq := st.txnSeq
			st.inExplicitTxn = false
			st.txnRTTNS = 0
			st.txnMarkers = 0
			return []SampleRecord{
				{
					ConnID:       sample.ConnID,
					Fingerprint:  fpID,
					TxnSeq:       seq,
					IsRollback:   isRollback,
					BackendRTTNS: sample.BackendRTTNS,
				},
				{
					ConnID:       sample.ConnID,
					Fingerprint:  txnFP,
					TxnSeq:       seq,
					IsRollback:   isRollback,
					BackendRTTNS: totalRTT,
				},
			}
		}
		return []SampleRecord{{
			ConnID:       sample.ConnID,
			Fingerprint:  fpID,
			TxnSeq:       st.txnSeq,
			IsRollback:   false,
			BackendRTTNS: sample.BackendRTTNS,
		}}
	}

	// Autocommit statement gets its own monotonically increasing txnSeq.
	st.txnSeq++
	return []SampleRecord{{
		ConnID:       sample.ConnID,
		Fingerprint:  fpID,
		TxnSeq:       st.txnSeq,
		IsRollback:   isRollback,
		BackendRTTNS: sample.BackendRTTNS,
	}}
}

func classifySQLMarkers(normSQL string) uint32 {
	if normSQL == "" {
		return 0
	}
	lower := strings.ToLower(normSQL)
	var m uint32
	if strings.Contains(lower, "update ") {
		m |= markerUpdate
	}
	if strings.Contains(lower, "insert ") {
		m |= markerInsert
	}
	if strings.Contains(lower, "delete ") {
		m |= markerDelete
	}
	if strings.Contains(lower, "stock") {
		m |= markerStock
	}
	if strings.Contains(lower, "order_line") {
		m |= markerOrderLine
	}
	if strings.Contains(lower, "new_order") {
		m |= markerNewOrder
	}
	if strings.Contains(lower, "orders") {
		m |= markerOrders
	}
	if strings.Contains(lower, "customer") {
		m |= markerCustomer
	}
	if strings.Contains(lower, "history") {
		m |= markerHistory
	}
	if strings.Contains(lower, "warehouse") {
		m |= markerWarehouse
	}
	if strings.Contains(lower, "district") {
		m |= markerDistrict
	}
	return m
}

func classifyTPCCTransaction(m uint32) string {
	hasWrite := m&(markerUpdate|markerInsert|markerDelete) != 0
	if m&(markerStock|markerOrderLine) == (markerStock|markerOrderLine) && !hasWrite {
		return "StockLevel"
	}
	if m&(markerCustomer|markerOrders|markerOrderLine) == (markerCustomer|markerOrders|markerOrderLine) && !hasWrite {
		return "OrderStatus"
	}
	if m&markerNewOrder != 0 && m&markerDelete != 0 && m&markerOrders != 0 {
		return "Delivery"
	}
	if m&markerHistory != 0 && m&markerCustomer != 0 && m&markerStock == 0 {
		return "Payment"
	}
	if m&markerStock != 0 && m&markerOrderLine != 0 && (m&markerInsert != 0 || m&markerUpdate != 0) {
		return "NewOrder"
	}
	return "explicit"
}
