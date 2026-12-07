// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package epoch

import (
	"sync"
	"sync/atomic"

	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/balance/router"
	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/bench/fingerprint"
	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/proxy/backend"
	pnet "github.com/YangKeao/tiproxy-benchmark-proxy/pkg/proxy/net"
	"go.uber.org/zap"
)

var (
	_ router.Router            = (*ABEpochRouter)(nil)
	_ router.ConnEventReceiver = (*ABEpochRouter)(nil)
	_ backend.CmdObserver      = cmdObserverAdapter{}
	_ router.BackendInst       = (*ABBackend)(nil)
)

// ABBackend implements router.BackendInst with an explicit logical ID ("A" or "B").
type ABBackend struct {
	id      string
	addr    string
	pid     int
	healthy atomic.Bool
}

func NewABBackend(id, addr string, pid int) *ABBackend {
	b := &ABBackend{
		id:   id,
		addr: addr,
		pid:  pid,
	}
	b.healthy.Store(true)
	return b
}

func (b *ABBackend) ID() string          { return b.id }
func (b *ABBackend) Addr() string        { return b.addr }
func (b *ABBackend) PID() int            { return b.pid }
func (b *ABBackend) Healthy() bool       { return b.healthy.Load() }
func (b *ABBackend) SetHealthy(h bool)   { b.healthy.Store(h) }
func (b *ABBackend) Local() bool         { return true }
func (b *ABBackend) Keyspace() string    { return "" }
func (b *ABBackend) ClusterName() string { return "" }

type connEntry struct {
	conn          router.RedirectableConn
	backendID     string
	redirectingTo string
}

type recordGate struct {
	mu          sync.RWMutex
	closed      bool
	blockID     int
	backend     string
	sampleCount atomic.Int64
}

// ABEpochRouter implements router.Router, router.ConnEventReceiver, and backend.CmdObserver
// for time-multiplexed A/B micro-epoch benchmarking.
type ABEpochRouter struct {
	logger   *zap.Logger
	backends map[string]*ABBackend
	order    [2]*ABBackend
	tracker  *fingerprint.Tracker
	writer   *jsonlWriter

	activeTarget atomic.Pointer[ABBackend]
	gate         atomic.Pointer[recordGate]

	mu    sync.Mutex
	conns map[uint64]*connEntry

	connsA    atomic.Int64
	connsB    atomic.Int64
	inflightA atomic.Int64
	inflightB atomic.Int64

	redirectOK   atomic.Int64
	redirectFail atomic.Int64
	firstTraffic atomic.Bool
	trafficCh    chan struct{}
	trafficOnce  sync.Once
}

// NewABEpochRouter creates an ABEpochRouter for backends A and B.
func NewABEpochRouter(logger *zap.Logger, addrA, addrB string, pidA, pidB int, writer *jsonlWriter) *ABEpochRouter {
	beA := NewABBackend("A", addrA, pidA)
	beB := NewABBackend("B", addrB, pidB)
	r := &ABEpochRouter{
		logger: logger,
		backends: map[string]*ABBackend{
			"A": beA,
			"B": beB,
		},
		order:     [2]*ABBackend{beA, beB},
		tracker:   fingerprint.NewTracker(),
		writer:    writer,
		conns:     make(map[uint64]*connEntry, 128),
		trafficCh: make(chan struct{}),
	}
	r.activeTarget.Store(beA)
	return r
}

func (r *ABEpochRouter) setActiveTarget(id string) *ABBackend {
	be := r.backends[id]
	r.activeTarget.Store(be)
	return be
}

func (r *ABEpochRouter) getActiveTarget() *ABBackend {
	return r.activeTarget.Load()
}

func (r *ABEpochRouter) GetBackendSelector(_ router.ClientInfo) router.BackendSelector {
	return router.NewBackendSelector(
		func(excluded []router.BackendInst) (router.BackendInst, error) {
			cur := r.activeTarget.Load()
			candidates := [2]*ABBackend{cur, r.otherBackend(cur.ID())}
			for _, cand := range candidates {
				if !cand.Healthy() {
					continue
				}
				skip := false
				for _, ex := range excluded {
					if ex.ID() == cand.ID() {
						skip = true
						break
					}
				}
				if !skip {
					return cand, nil
				}
			}
			return nil, router.ErrNoBackend
		},
		func(be router.BackendInst, conn router.RedirectableConn, succeed bool) {
			if !succeed || conn == nil || be == nil {
				return
			}
			r.registerConn(conn, be.ID())
			conn.SetEventReceiver(r)
			// If active target switched while this connection was dialing, redirect it immediately.
			cur := r.activeTarget.Load()
			if cur != nil && cur.ID() != be.ID() && r.markRedirecting(conn.ConnectionID(), cur.ID()) {
				r.sendRedirects([]router.RedirectableConn{conn}, cur)
			}
		},
	)
}

func (r *ABEpochRouter) otherBackend(id string) *ABBackend {
	if id == "A" {
		return r.backends["B"]
	}
	return r.backends["A"]
}

func (r *ABEpochRouter) registerConn(conn router.RedirectableConn, backendID string) {
	cid := conn.ConnectionID()
	r.mu.Lock()
	if old, ok := r.conns[cid]; ok {
		if old.backendID != backendID {
			r.adjustConnCount(old.backendID, -1)
			r.adjustConnCount(backendID, 1)
			old.backendID = backendID
		}
		old.conn = conn
		old.redirectingTo = ""
	} else {
		r.conns[cid] = &connEntry{conn: conn, backendID: backendID}
		r.adjustConnCount(backendID, 1)
	}
	r.mu.Unlock()
}

func (r *ABEpochRouter) markRedirecting(connID uint64, targetID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.conns[connID]
	if !ok || entry.backendID == targetID || entry.redirectingTo == targetID {
		return false
	}
	entry.redirectingTo = targetID
	return true
}

func (r *ABEpochRouter) clearRedirecting(connID uint64, targetID string) {
	r.mu.Lock()
	if entry, ok := r.conns[connID]; ok && (targetID == "" || entry.redirectingTo == targetID) {
		entry.redirectingTo = ""
	}
	r.mu.Unlock()
}

func (r *ABEpochRouter) removeConn(connID uint64) {
	r.mu.Lock()
	if entry, ok := r.conns[connID]; ok {
		delete(r.conns, connID)
		r.adjustConnCount(entry.backendID, -1)
	}
	r.mu.Unlock()
}

func (r *ABEpochRouter) adjustConnCount(backendID string, delta int64) {
	switch backendID {
	case "A":
		r.connsA.Add(delta)
	case "B":
		r.connsB.Add(delta)
	}
}

func (r *ABEpochRouter) connsOn(backendID string) int64 {
	if backendID == "A" {
		return r.connsA.Load()
	}
	return r.connsB.Load()
}

func (r *ABEpochRouter) inflightOn(backendID string) int64 {
	if backendID == "A" {
		return r.inflightA.Load()
	}
	return r.inflightB.Load()
}

// redirectAwayFrom triggers Redirect(target) for every connection currently on otherID
// that does not already have a redirect to target in flight.
func (r *ABEpochRouter) redirectAwayFrom(target *ABBackend) int {
	targetID := target.ID()
	r.mu.Lock()
	var toRedirect []router.RedirectableConn
	for _, entry := range r.conns {
		if entry.backendID != targetID && entry.redirectingTo != targetID {
			entry.redirectingTo = targetID
			toRedirect = append(toRedirect, entry.conn)
		}
	}
	r.mu.Unlock()

	return r.sendRedirects(toRedirect, target)
}

func (r *ABEpochRouter) sendRedirects(conns []router.RedirectableConn, target *ABBackend) int {
	sent := 0
	targetID := target.ID()
	for _, c := range conns {
		if c.Redirect(target) {
			sent++
		} else {
			r.clearRedirecting(c.ConnectionID(), targetID)
		}
	}
	return sent
}

func (r *ABEpochRouter) HealthyBackendCount() int {
	cnt := 0
	for _, b := range r.order {
		if b.Healthy() {
			cnt++
		}
	}
	return cnt
}

func (r *ABEpochRouter) RefreshBackend() {}

func (r *ABEpochRouter) RedirectConnections() error {
	r.redirectAwayFrom(r.activeTarget.Load())
	return nil
}

func (r *ABEpochRouter) ConnCount() int {
	r.mu.Lock()
	n := len(r.conns)
	r.mu.Unlock()
	return n
}

func (r *ABEpochRouter) ServerVersion() string { return "" }
func (r *ABEpochRouter) Close()                {}

// ConnEventReceiver implementation.
func (r *ABEpochRouter) OnRedirectSucceed(from, to string, conn router.RedirectableConn) error {
	r.redirectOK.Add(1)
	r.registerConn(conn, to)
	return nil
}

func (r *ABEpochRouter) OnRedirectFail(from, to string, conn router.RedirectableConn) error {
	r.redirectFail.Add(1)
	if conn != nil {
		r.clearRedirecting(conn.ConnectionID(), to)
	}
	return nil
}

func (r *ABEpochRouter) OnConnClosed(backendID string, conn router.RedirectableConn) error {
	if conn != nil {
		r.removeConn(conn.ConnectionID())
	}
	return nil
}

// backend.CmdObserver implementation.
func (r *ABEpochRouter) OnCmdStart(backendID string, connID uint64) {
	switch backendID {
	case "A":
		r.inflightA.Add(1)
	case "B":
		r.inflightB.Add(1)
	}
	if !r.firstTraffic.Load() {
		if r.firstTraffic.CompareAndSwap(false, true) {
			r.trafficOnce.Do(func() { close(r.trafficCh) })
		}
	}
}

func (r *ABEpochRouter) OnCmdFinish(sample backend.CmdSample) {
	switch sample.BackendID {
	case "A":
		r.inflightA.Add(-1)
	case "B":
		r.inflightB.Add(-1)
	}

	if sample.IsInternal || sample.Cmd == pnet.ComQuit {
		return
	}

	records := r.tracker.Record(sample)
	if len(records) == 0 {
		return
	}

	g := r.gate.Load()
	if g == nil || g.backend != sample.BackendID {
		return
	}
	g.mu.RLock()
	if !g.closed && r.writer != nil {
		for _, rec := range records {
			if r.writer.EnqueueSample(SampleEntry{
				BlockID:      g.blockID,
				Backend:      g.backend,
				ConnID:       rec.ConnID,
				Fingerprint:  rec.Fingerprint,
				TxnSeq:       rec.TxnSeq,
				IsRollback:   rec.IsRollback,
				BackendRTTNS: rec.BackendRTTNS,
			}) {
				g.sampleCount.Add(1)
			}
		}
	}
	g.mu.RUnlock()
}

func (r *ABEpochRouter) OnConnClosedObserver(backendID string, connID uint64) {
	r.tracker.OnConnClosed(connID)
	r.removeConn(connID)
}

// Note: Go doesn't allow two methods with the same name OnConnClosed with different signatures on the same struct.
// Provide a thin CmdObserver adapter returned by Observer() so both router.ConnEventReceiver and backend.CmdObserver are satisfied cleanly!
type cmdObserverAdapter struct {
	r *ABEpochRouter
}

func (a cmdObserverAdapter) OnCmdStart(backendID string, connID uint64) {
	a.r.OnCmdStart(backendID, connID)
}

func (a cmdObserverAdapter) OnCmdFinish(sample backend.CmdSample) {
	a.r.OnCmdFinish(sample)
}

func (a cmdObserverAdapter) OnConnClosed(backendID string, connID uint64) {
	a.r.OnConnClosedObserver(backendID, connID)
}

// Observer returns a backend.CmdObserver backed by this router.
func (r *ABEpochRouter) Observer() backend.CmdObserver {
	return cmdObserverAdapter{r: r}
}
