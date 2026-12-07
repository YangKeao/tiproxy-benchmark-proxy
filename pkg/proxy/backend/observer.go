// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package backend

import (
	"time"

	pnet "github.com/YangKeao/tiproxy-benchmark-proxy/pkg/proxy/net"
)

// CmdSample records pure backend execution telemetry for a single MySQL protocol command.
type CmdSample struct {
	ConnID       uint64
	BackendID    string
	Cmd          pnet.Command
	SQL          string
	StmtID       uint32
	InTxnBefore  bool
	InTxnAfter   bool
	IsError      bool
	IsMySQLError bool
	IsInternal   bool
	StartTime    time.Time
	BackendRTTNS int64
}

// CmdObserver observes backend command lifecycles and connection closure for micro-epoch control and sampling.
type CmdObserver interface {
	OnCmdStart(backendID string, connID uint64)
	OnCmdFinish(sample CmdSample)
	OnConnClosed(backendID string, connID uint64)
}
