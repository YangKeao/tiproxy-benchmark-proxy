// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package fingerprint

import (
	"testing"

	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/proxy/backend"
	pnet "github.com/YangKeao/tiproxy-benchmark-proxy/pkg/proxy/net"
	"github.com/stretchr/testify/require"
)

func TestTrackerPrepareExecuteAndClose(t *testing.T) {
	tr := NewTracker()

	prep := tr.Record(backend.CmdSample{
		ConnID:       1,
		BackendID:    "A",
		Cmd:          pnet.ComStmtPrepare,
		SQL:          "SELECT c FROM sbtest1 WHERE id = ?",
		StmtID:       7,
		BackendRTTNS: 50000,
	})
	require.Len(t, prep, 1)
	require.Contains(t, prep[0].Fingerprint, "prep:sql:")

	exec1 := tr.Record(backend.CmdSample{
		ConnID:       1,
		BackendID:    "A",
		Cmd:          pnet.ComStmtExecute,
		StmtID:       7,
		BackendRTTNS: 120000,
	})
	require.Len(t, exec1, 1)
	require.True(t, len(exec1[0].Fingerprint) > 4)
	require.Equal(t, "prep:"+exec1[0].Fingerprint, prep[0].Fingerprint)

	closed := tr.Record(backend.CmdSample{
		ConnID:    1,
		BackendID: "A",
		Cmd:       pnet.ComStmtClose,
		StmtID:    7,
	})
	require.Empty(t, closed)

	// After close, executing stmtID 7 falls back to stmt:7.
	execAfterClose := tr.Record(backend.CmdSample{
		ConnID:       1,
		BackendID:    "A",
		Cmd:          pnet.ComStmtExecute,
		StmtID:       7,
		BackendRTTNS: 10000,
	})
	require.Len(t, execAfterClose, 1)
	require.Equal(t, "stmt:7", execAfterClose[0].Fingerprint)
}

func TestTrackerTPCCTransactionAndRollback(t *testing.T) {
	tr := NewTracker()

	// NewOrder commit
	tr.Record(backend.CmdSample{ConnID: 10, Cmd: pnet.ComQuery, SQL: "BEGIN", BackendRTTNS: 10})
	tr.Record(backend.CmdSample{ConnID: 10, Cmd: pnet.ComQuery, SQL: "UPDATE stock SET s_quantity = 5 WHERE s_i_id = 1", BackendRTTNS: 100})
	tr.Record(backend.CmdSample{ConnID: 10, Cmd: pnet.ComQuery, SQL: "INSERT INTO order_line VALUES (1,2,3)", BackendRTTNS: 200})
	recs := tr.Record(backend.CmdSample{ConnID: 10, Cmd: pnet.ComQuery, SQL: "COMMIT", BackendRTTNS: 300})
	require.Len(t, recs, 2)
	require.Equal(t, "txn:NewOrder", recs[1].Fingerprint)
	require.False(t, recs[1].IsRollback)
	require.Equal(t, int64(610), recs[1].BackendRTTNS)

	// NewOrder rollback
	tr.Record(backend.CmdSample{ConnID: 10, Cmd: pnet.ComQuery, SQL: "BEGIN", BackendRTTNS: 10})
	tr.Record(backend.CmdSample{ConnID: 10, Cmd: pnet.ComQuery, SQL: "UPDATE stock SET s_quantity = 5 WHERE s_i_id = 1", BackendRTTNS: 100})
	tr.Record(backend.CmdSample{ConnID: 10, Cmd: pnet.ComQuery, SQL: "INSERT INTO order_line VALUES (1,2,3)", BackendRTTNS: 200})
	rbRecs := tr.Record(backend.CmdSample{ConnID: 10, Cmd: pnet.ComQuery, SQL: "ROLLBACK", BackendRTTNS: 50})
	require.Len(t, rbRecs, 2)
	require.True(t, rbRecs[0].IsRollback)
	require.Equal(t, "txn:NewOrder", rbRecs[1].Fingerprint)
	require.True(t, rbRecs[1].IsRollback)
	require.Equal(t, int64(360), rbRecs[1].BackendRTTNS)
}
