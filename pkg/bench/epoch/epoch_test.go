// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package epoch

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/balance/router"
	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/proxy/backend"
	pnet "github.com/YangKeao/tiproxy-benchmark-proxy/pkg/proxy/net"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type mockConn struct {
	id        uint64
	backendID atomic.Value
	receiver  atomic.Value
	rt        *ABEpochRouter
}

func (m *mockConn) SetEventReceiver(r router.ConnEventReceiver) { m.receiver.Store(r) }
func (m *mockConn) SetValue(key, val any)                        {}
func (m *mockConn) Value(key any) any                            { return nil }
func (m *mockConn) ConnectionID() uint64                         { return m.id }
func (m *mockConn) ConnInfo() []zap.Field                        { return nil }
func (m *mockConn) ForceClose() bool                             { return true }
func (m *mockConn) Redirect(be router.BackendInst) bool {
	from, _ := m.backendID.Load().(string)
	to := be.ID()
	m.backendID.Store(to)
	if r, ok := m.receiver.Load().(router.ConnEventReceiver); ok && r != nil {
		go func() {
			_ = r.OnRedirectSucceed(from, to, m)
		}()
	}
	return true
}

func TestCoordinatorLifecycleAndJSONL(t *testing.T) {
	outDir := t.TempDir()
	coord, rt, err := NewCoordinator(zap.NewNop(), "127.0.0.1:4001", "127.0.0.1:4002", 0, 0, CoordinatorConfig{
		Blocks:         3,
		WarmupDuration: 15 * time.Millisecond,
		RecordDuration: 45 * time.Millisecond,
		DrainTimeout:   1 * time.Second,
		WaitForClients: true,
		Seed:           12345,
		OutDir:         outDir,
	})
	require.NoError(t, err)

	adminSrv, err := StartAdminServer("127.0.0.1:0", coord)
	require.NoError(t, err)
	defer func() { _ = adminSrv.Close(context.Background()) }()

	obs := rt.Observer()
	sel := rt.GetBackendSelector(router.ClientInfo{})
	be, err := sel.Next()
	require.NoError(t, err)

	mc := &mockConn{id: 1, rt: rt}
	mc.backendID.Store(be.ID())
	sel.Finish(mc, true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		require.NoError(t, coord.Run(ctx))
	}()

	// Simulate client traffic until coordinator finishes.
	stopTraffic := make(chan struct{})
	var clientWG sync.WaitGroup
	clientWG.Add(1)
	go func() {
		defer clientWG.Done()
		for {
			select {
			case <-stopTraffic:
				return
			default:
				curBE, _ := mc.backendID.Load().(string)
				obs.OnCmdStart(curBE, mc.id)
				time.Sleep(1 * time.Millisecond)
				obs.OnCmdFinish(backend.CmdSample{
					ConnID:       mc.id,
					BackendID:    curBE,
					Cmd:          pnet.ComQuery,
					SQL:          "SELECT c FROM sbtest1 WHERE id = 42",
					BackendRTTNS: 100000,
				})
			}
		}
	}()

	select {
	case <-coord.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("coordinator did not finish in time")
	}
	close(stopTraffic)
	clientWG.Wait()
	wg.Wait()

	// Check admin /status
	resp, err := http.Get("http://" + adminSrv.Addr() + "/status")
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var st StatusSnapshot
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&st))
	require.True(t, st.Done)
	require.Equal(t, 3, st.BlockID)
	require.Greater(t, st.SamplesWritten, int64(0))
	require.Greater(t, st.RedirectOK, int64(0))

	// Verify epoch_summary.jsonl has 6 lines (3 blocks x 2 halves) and total sample_count matches samples.jsonl lines.
	sumBytes, err := os.ReadFile(filepath.Join(outDir, "epoch_summary.jsonl"))
	require.NoError(t, err)
	sumLines := strings.Split(strings.TrimSpace(string(sumBytes)), "\n")
	require.Len(t, sumLines, 6)

	var totalReported int
	for _, line := range sumLines {
		var es EpochSummary
		require.NoError(t, json.Unmarshal([]byte(line), &es))
		totalReported += es.SampleCount
		require.Contains(t, []string{"AB", "BA"}, es.PairOrder)
		require.Contains(t, []string{"A", "B"}, es.Backend)
	}

	sampBytes, err := os.ReadFile(filepath.Join(outDir, "samples.jsonl"))
	require.NoError(t, err)
	sampLines := strings.Split(strings.TrimSpace(string(sampBytes)), "\n")
	require.Equal(t, totalReported, len(sampLines))

	fpBytes, err := os.ReadFile(filepath.Join(outDir, "fingerprints.json"))
	require.NoError(t, err)
	require.Contains(t, string(fpBytes), "sbtest1")
}
