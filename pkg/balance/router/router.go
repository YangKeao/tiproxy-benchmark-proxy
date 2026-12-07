// Copyright 2023 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package router

import (
	"github.com/YangKeao/tiproxy-benchmark-proxy/lib/util/errors"
	"go.uber.org/zap"
)

var (
	ErrNoBackend    = errors.New("no available backend")
	ErrPortConflict = errors.New("port routing conflict")
)

// ConnEventReceiver receives connection events.
type ConnEventReceiver interface {
	OnRedirectSucceed(from, to string, conn RedirectableConn) error
	OnRedirectFail(from, to string, conn RedirectableConn) error
	OnConnClosed(backendID string, conn RedirectableConn) error
}

// Router routes client connections to backends.
type Router interface {
	GetBackendSelector(clientInfo ClientInfo) BackendSelector
	HealthyBackendCount() int
	RefreshBackend()
	RedirectConnections() error
	ConnCount() int
	// ServerVersion returns the TiDB version.
	ServerVersion() string
	Close()
}

// RedirectableConn indicates a redirect-able connection.
type RedirectableConn interface {
	SetEventReceiver(receiver ConnEventReceiver)
	SetValue(key, val any)
	Value(key any) any
	// Redirect returns false if the current conn is not redirectable.
	Redirect(backend BackendInst) bool
	// ForceClose closes the connection immediately and returns false if it's already closing.
	ForceClose() bool
	ConnectionID() uint64
	ConnInfo() []zap.Field
}

// BackendInst defines a backend that a connection is redirecting to.
type BackendInst interface {
	ID() string
	Addr() string
	Healthy() bool
	Local() bool
	Keyspace() string
	ClusterName() string
}
