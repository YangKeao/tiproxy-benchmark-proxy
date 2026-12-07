// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package epoch

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"time"
)

// AdminServer exposes /status and /stop over HTTP for benchmark orchestration scripts.
type AdminServer struct {
	srv      *http.Server
	listener net.Listener
}

// StartAdminServer starts the admin HTTP server on addr.
func StartAdminServer(addr string, coord *Coordinator) (*AdminServer, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(coord.Status())
	})
	mux.HandleFunc("/stop", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		coord.Stop()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"stopping": true})
	})
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	return &AdminServer{srv: srv, listener: ln}, nil
}

func (a *AdminServer) Addr() string {
	return a.listener.Addr().String()
}

func (a *AdminServer) Close(ctx context.Context) error {
	return a.srv.Shutdown(ctx)
}
