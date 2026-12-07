// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package epoch

import (
	"sync/atomic"
	"testing"

	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/balance/router"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type countingRedirectConn struct {
	id        uint64
	redirects atomic.Int32
	receiver  atomic.Value
	allow     atomic.Bool
}

func newCountingRedirectConn(id uint64) *countingRedirectConn {
	c := &countingRedirectConn{id: id}
	c.allow.Store(true)
	return c
}

func (c *countingRedirectConn) SetEventReceiver(r router.ConnEventReceiver) { c.receiver.Store(r) }
func (c *countingRedirectConn) SetValue(key, val any)                        {}
func (c *countingRedirectConn) Value(key any) any                            { return nil }
func (c *countingRedirectConn) ConnectionID() uint64                         { return c.id }
func (c *countingRedirectConn) ConnInfo() []zap.Field                        { return nil }
func (c *countingRedirectConn) ForceClose() bool                             { return true }
func (c *countingRedirectConn) Redirect(_ router.BackendInst) bool {
	if !c.allow.Load() {
		return false
	}
	c.redirects.Add(1)
	return true
}

func TestABEpochRouterDeduplicatesInFlightRedirects(t *testing.T) {
	rt := NewABEpochRouter(zap.NewNop(), "127.0.0.1:4001", "127.0.0.1:4002", 0, 0, nil)
	conn := newCountingRedirectConn(42)
	rt.registerConn(conn, "A")
	conn.SetEventReceiver(rt)

	beA := rt.backends["A"]
	beB := rt.backends["B"]

	// Multiple retry ticks while redirect A -> B is in flight should send only one signal.
	require.Equal(t, 1, rt.redirectAwayFrom(beB))
	require.Equal(t, 0, rt.redirectAwayFrom(beB))
	require.Equal(t, 0, rt.redirectAwayFrom(beB))
	require.Equal(t, int32(1), conn.redirects.Load())

	// Failure clears in-flight state so a subsequent retry can resend.
	require.NoError(t, rt.OnRedirectFail("A", "B", conn))
	require.Equal(t, 1, rt.redirectAwayFrom(beB))
	require.Equal(t, int32(2), conn.redirects.Load())

	// Completing redirect moves connection to B and allows redirecting back to A later.
	require.NoError(t, rt.OnRedirectSucceed("A", "B", conn))
	require.Equal(t, int64(0), rt.connsOn("A"))
	require.Equal(t, int64(1), rt.connsOn("B"))

	// If Redirect returns false synchronously, in-flight flag is cleared so next tick retries.
	conn.allow.Store(false)
	require.Equal(t, 0, rt.redirectAwayFrom(beA))
	conn.allow.Store(true)
	require.Equal(t, 1, rt.redirectAwayFrom(beA))
	require.Equal(t, int32(3), conn.redirects.Load())
}
