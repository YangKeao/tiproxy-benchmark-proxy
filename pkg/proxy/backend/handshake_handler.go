// Copyright 2023 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package backend

import (
	"github.com/YangKeao/tiproxy-benchmark-proxy/lib/util/errors"
	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/balance/router"
	pnet "github.com/YangKeao/tiproxy-benchmark-proxy/pkg/proxy/net"
	"github.com/go-mysql-org/go-mysql/mysql"
	"go.uber.org/zap"
)

// Context keys.
type ConnContextKey string

const (
	ConnContextKeyTLSState ConnContextKey = "tls-state"
	ConnContextKeyConnID   ConnContextKey = "conn-id"
	ConnContextKeyConnAddr ConnContextKey = "conn-addr"
)

var _ HandshakeHandler = (*CustomHandshakeHandler)(nil)

// ConnContext saves the connection attributes that are read by HandshakeHandler.
// These interfaces should not request for locks because HandshakeHandler already holds the lock.
type ConnContext interface {
	ClientAddr() string
	ServerAddr() string
	ClientInBytes() uint64
	ClientOutBytes() uint64
	UpdateLogger(fields ...zap.Field)
	SetValue(key, val any)
	Value(key any) any
}

// HandshakeHandler contains the hooks that are called during the connection lifecycle.
// All the interfaces should be called within a lock so that the interfaces of ConnContext are thread-safe.
type HandshakeHandler interface {
	HandleHandshakeResp(ctx ConnContext, resp *pnet.HandshakeResp) error
	HandleHandshakeErr(ctx ConnContext, err *mysql.MyError) bool // return true means retry connect
	GetRouter(ctx ConnContext, resp *pnet.HandshakeResp) (router.Router, error)
	OnHandshake(ctx ConnContext, to string, err error, src ErrorSource)
	OnConnClose(ctx ConnContext, src ErrorSource) error
	OnTraffic(ctx ConnContext)
	GetCapability() pnet.Capability
	GetServerVersion() string
}

type CustomHandshakeHandler struct {
	GetRouterFn           func(ctx ConnContext, resp *pnet.HandshakeResp) (router.Router, error)
	OnHandshakeFn         func(ConnContext, string, error, ErrorSource)
	OnTrafficFn           func(ConnContext)
	OnConnCloseFn         func(ConnContext, ErrorSource) error
	HandleHandshakeRespFn func(ctx ConnContext, resp *pnet.HandshakeResp) error
	HandleHandshakeErrFn  func(ctx ConnContext, err *mysql.MyError) bool
	GetCapabilityFn       func() pnet.Capability
	GetServerVersionFn    func() string
}

func (h *CustomHandshakeHandler) GetRouter(ctx ConnContext, resp *pnet.HandshakeResp) (router.Router, error) {
	if h.GetRouterFn != nil {
		return h.GetRouterFn(ctx, resp)
	}
	return nil, errors.New("no router")
}

func (h *CustomHandshakeHandler) OnHandshake(ctx ConnContext, addr string, err error, src ErrorSource) {
	if h.OnHandshakeFn != nil {
		h.OnHandshakeFn(ctx, addr, err, src)
	}
}

func (h *CustomHandshakeHandler) OnTraffic(ctx ConnContext) {
	if h.OnTrafficFn != nil {
		h.OnTrafficFn(ctx)
	}
}

func (h *CustomHandshakeHandler) OnConnClose(ctx ConnContext, src ErrorSource) error {
	if h.OnConnCloseFn != nil {
		return h.OnConnCloseFn(ctx, src)
	}
	return nil
}

func (h *CustomHandshakeHandler) HandleHandshakeResp(ctx ConnContext, resp *pnet.HandshakeResp) error {
	if h.HandleHandshakeRespFn != nil {
		return h.HandleHandshakeRespFn(ctx, resp)
	}
	return nil
}

func (h *CustomHandshakeHandler) HandleHandshakeErr(ctx ConnContext, err *mysql.MyError) bool {
	if h.HandleHandshakeErrFn != nil {
		return h.HandleHandshakeErrFn(ctx, err)
	}
	return false
}

func (h *CustomHandshakeHandler) GetCapability() pnet.Capability {
	if h.GetCapabilityFn != nil {
		return h.GetCapabilityFn()
	}
	return SupportedServerCapabilities
}

func (h *CustomHandshakeHandler) GetServerVersion() string {
	if h.GetServerVersionFn != nil {
		return h.GetServerVersionFn()
	}
	return pnet.ServerVersion
}
