// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package backend

import (
	"context"
	"sync"
	"testing"
	"time"

	pnet "github.com/YangKeao/tiproxy-benchmark-proxy/pkg/proxy/net"
	"github.com/stretchr/testify/require"
)

type recordingObserver struct {
	mu      sync.Mutex
	starts  []string
	samples []CmdSample
	closed  []string
}

func (o *recordingObserver) OnCmdStart(backendID string, connID uint64) {
	o.mu.Lock()
	o.starts = append(o.starts, backendID)
	o.mu.Unlock()
}

func (o *recordingObserver) OnCmdFinish(sample CmdSample) {
	o.mu.Lock()
	o.samples = append(o.samples, sample)
	o.mu.Unlock()
}

func (o *recordingObserver) OnConnClosed(backendID string, connID uint64) {
	o.mu.Lock()
	o.closed = append(o.closed, backendID)
	o.mu.Unlock()
}

func TestCmdObserverPureBackendRTT(t *testing.T) {
	obs := &recordingObserver{}
	ts := newBackendMgrTester(t, func(config *testConfig) {
		config.proxyConfig.bcConfig.CmdObserver = obs
	})
	runners := []runner{
		{
			client:  ts.mc.authenticate,
			proxy:   ts.firstHandshake4Proxy,
			backend: ts.handshake4Backend,
		},
		{
			client: func(packetIO pnet.PacketIO) error {
				// Simulate client think time BEFORE sending the query.
				time.Sleep(40 * time.Millisecond)
				ts.mc.sql = "select 42"
				return ts.mc.request(packetIO)
			},
			proxy: ts.forwardCmd4Proxy,
			backend: func(packetIO pnet.PacketIO) error {
				ts.mb.respondType = responseTypeResultSet
				ts.mb.columns = 1
				ts.mb.rows = 1
				return ts.mb.respond(packetIO)
			},
		},
		{
			client: func(packetIO pnet.PacketIO) error {
				ts.mc.cmd = pnet.ComStmtPrepare
				ts.mc.sql = "select ? + 1"
				return ts.mc.request(packetIO)
			},
			proxy: ts.forwardCmd4Proxy,
			backend: func(packetIO pnet.PacketIO) error {
				ts.mb.respondType = responseTypePrepareOK
				ts.mb.params = 1
				ts.mb.columns = 0
				return ts.mb.respond(packetIO)
			},
		},
	}
	ts.runTests(runners)

	require.Len(t, obs.starts, 2)
	require.Len(t, obs.samples, 2)

	qSample := obs.samples[0]
	require.Equal(t, pnet.ComQuery, qSample.Cmd)
	require.Equal(t, "select 42", qSample.SQL)
	require.False(t, qSample.IsInternal)
	require.False(t, qSample.IsError)
	// Pure backend RTT must exclude the 40ms client think time.
	require.Greater(t, qSample.BackendRTTNS, int64(0))
	require.Less(t, qSample.BackendRTTNS, int64(20*time.Millisecond))

	prepSample := obs.samples[1]
	require.Equal(t, pnet.ComStmtPrepare, prepSample.Cmd)
	require.Equal(t, "select ? + 1", prepSample.SQL)
	require.EqualValues(t, mockCmdInt, prepSample.StmtID)
}

func TestInitSQLOnConnectAndRedirect(t *testing.T) {
	var initCalls []string
	ts := newBackendMgrTester(t, func(config *testConfig) {
		config.proxyConfig.bcConfig.InitSQL = func(backendID string) string {
			initCalls = append(initCalls, backendID)
			return "SET SESSION tidb_bench_tag = '" + backendID + "'"
		}
	})

	// Step 1: initial handshake + InitSQL
	errClient, errBackend, errProxy := ts.tc.run(t,
		ts.mc.authenticate,
		func(_ pnet.PacketIO) error {
			if err := ts.handshake4Backend(nil); err != nil {
				return err
			}
			ts.tc.backendIO.ResetSequence()
			pkt, err := ts.tc.backendIO.ReadPacket()
			if err != nil {
				return err
			}
			require.Equal(t, pnet.ComQuery.Byte(), pkt[0])
			require.Contains(t, string(pkt[1:]), "tidb_bench_tag")
			return ts.tc.backendIO.WritePacket(pnet.MakeOKPacket(0, pnet.OKHeader), true)
		},
		ts.firstHandshake4Proxy,
	)
	require.NoError(t, errClient)
	require.NoError(t, errBackend)
	require.NoError(t, errProxy)
	require.Len(t, initCalls, 1)

	// Step 2: redirect + InitSQL on new backend
	errClient, errBackend, errProxy = ts.tc.run(t,
		nil,
		func(packetIO pnet.PacketIO) error {
			ts.mb.respondType = responseTypeResultSet
			if err := ts.mb.respond(packetIO); err != nil {
				return err
			}
			if err := ts.handshake4Backend(ts.tc.backendIO); err != nil {
				return err
			}
			// SET SESSION_STATES
			if err := ts.respondWithNoTxn4Backend(ts.tc.backendIO); err != nil {
				return err
			}
			// InitSQL after SET SESSION_STATES
			ts.tc.backendIO.ResetSequence()
			pkt, err := ts.tc.backendIO.ReadPacket()
			if err != nil {
				return err
			}
			require.Equal(t, pnet.ComQuery.Byte(), pkt[0])
			require.Contains(t, string(pkt[1:]), "tidb_bench_tag")
			if err := ts.tc.backendIO.WritePacket(pnet.MakeOKPacket(0, pnet.OKHeader), true); err != nil {
				return err
			}
			_, err = packetIO.ReadPacket()
			require.True(t, pnet.IsDisconnectError(err))
			return nil
		},
		ts.redirectSucceed4Proxy,
	)
	require.NoError(t, errClient)
	require.NoError(t, errBackend)
	require.NoError(t, errProxy)
	require.Len(t, initCalls, 2)
	_ = context.Background()
}
