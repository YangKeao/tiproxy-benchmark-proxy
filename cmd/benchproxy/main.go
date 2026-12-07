// Copyright 2026 PingCAP, Inc.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"math/big"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/YangKeao/tiproxy-benchmark-proxy/lib/config"
	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/balance/router"
	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/bench/epoch"
	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/bench/stats"
	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/bench/telemetry"
	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/manager/id"
	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/proxy"
	"github.com/YangKeao/tiproxy-benchmark-proxy/pkg/proxy/backend"
	pnet "github.com/YangKeao/tiproxy-benchmark-proxy/pkg/proxy/net"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}
	sub := os.Args[1]
	args := os.Args[2:]

	var err error
	switch sub {
	case "serve":
		err = runServe(args)
	case "analyze":
		err = runAnalyze(args)
	case "gencert":
		err = runGenCert(args)
	case "calibrate-aa":
		err = runCalibrateAA(args)
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n", sub)
		printUsage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `benchproxy - Route A A/B benchmarking proxy and statistical analyzer

Usage:
  benchproxy <command> [flags]

Commands:
  serve         Run the time-multiplexed A/B proxy and micro-epoch coordinator
  analyze       Run the 4-step statistical analysis on epoch_summary.jsonl + samples.jsonl
  gencert       Generate a shared RSA-2048 session-token signing cert and key (PEM)
  calibrate-aa  Aggregate multiple analyze JSON outputs to check A/A FPR and bias
`)
}

func buildLogger(levelStr string) (*zap.Logger, error) {
	lvl := zapcore.InfoLevel
	if err := lvl.UnmarshalText([]byte(levelStr)); err != nil {
		return nil, err
	}
	cfg := zap.NewProductionConfig()
	cfg.Level = zap.NewAtomicLevelAt(lvl)
	cfg.Encoding = "console"
	cfg.EncoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
	return cfg.Build()
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	var (
		listen            = fs.String("listen", "127.0.0.1:6000", "MySQL proxy listen address")
		adminAddr         = fs.String("admin-addr", "127.0.0.1:16080", "Admin HTTP listen address (/status, /stop)")
		backendA          = fs.String("backend-a", "127.0.0.1:4001", "TiDB-A SQL address")
		backendB          = fs.String("backend-b", "127.0.0.1:4002", "TiDB-B SQL address")
		pidA              = fs.Int("tidb-a-pid", 0, "TiDB-A OS PID for perf/schedstat")
		pidB              = fs.Int("tidb-b-pid", 0, "TiDB-B OS PID for perf/schedstat")
		benchCPUsSpec     = fs.String("bench-cpus", "6,7", "CPU list assigned to TiDB A/B for cpufreq monitoring")
		extCPUsSpec       = fs.String("ext-cpus", "0-5,12-17", "External workload CPU list for /proc/stat busy ratio")
		enablePerf        = fs.Bool("enable-perf", true, "Run perf stat on active TiDB PID during RECORDING windows")
		blocks            = fs.Int("blocks", 10, "Number of randomized AB/BA paired blocks")
		targetCleanBlocks = fs.Int("target-clean-blocks", 0, "Stop adaptively after this many clean blocks (0 = fixed --blocks)")
		maxBlocks         = fs.Int("max-blocks", 60, "Maximum blocks when --target-clean-blocks > 0")
		warmup            = fs.Duration("warmup", 1*time.Second, "Warmup discard duration after drain")
		record            = fs.Duration("record", 6*time.Second, "Recording duration per half-block")
		drainTimeout      = fs.Duration("drain-timeout", 15*time.Second, "Max wait for old backend drain")
		outDir            = fs.String("out-dir", "./results/latest", "Output directory for epoch_summary.jsonl and samples.jsonl")
		seed              = fs.Uint64("seed", 0, "Random seed for AB/BA coin flips (0 = time-based)")
		initSQLA          = fs.String("init-sql-a", "", "Optional SQL executed on session init/redirect to A")
		initSQLB          = fs.String("init-sql-b", "", "Optional SQL executed on session init/redirect to B")
		injectDelayB      = fs.Duration("inject-delay-b", 0, "Optional busy-spin delay injected per command on backend B for MDE calibration")
		waitForClients    = fs.Bool("wait-for-clients", true, "Wait for first client traffic before starting block 1")
		exitOnDone        = fs.Bool("exit-on-done", false, "Exit process automatically when coordinator reaches DONE")
		maxExtCPU         = fs.Float64("max-ext-cpu", 0, "Blinded noise gate: max ext_cpu_busy_ratio (0 = disabled)")
		maxRunDelayNS     = fs.Uint64("max-run-delay-ns", 0, "Blinded noise gate: max sched_run_delay_ns (0 = disabled)")
		minFreqMHz        = fs.Float64("min-freq-mhz", 0, "Blinded noise gate: min cpu_freq_mhz_mean (0 = disabled)")
		logLevel          = fs.String("log-level", "info", "Log level (debug, info, warn, error)")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger, err := buildLogger(*logLevel)
	if err != nil {
		return err
	}
	defer func() { _ = logger.Sync() }()

	benchCPUs, err := telemetry.ParseCPUList(*benchCPUsSpec)
	if err != nil {
		return fmt.Errorf("invalid --bench-cpus: %w", err)
	}
	extCPUs, err := telemetry.ParseCPUList(*extCPUsSpec)
	if err != nil {
		return fmt.Errorf("invalid --ext-cpus: %w", err)
	}

	coord, rt, err := epoch.NewCoordinator(logger.Named("epoch"), *backendA, *backendB, *pidA, *pidB, epoch.CoordinatorConfig{
		Blocks:            *blocks,
		TargetCleanBlocks: *targetCleanBlocks,
		MaxBlocks:         *maxBlocks,
		WarmupDuration:    *warmup,
		RecordDuration:    *record,
		DrainTimeout:      *drainTimeout,
		WaitForClients:    *waitForClients,
		Seed:              *seed,
		OutDir:            *outDir,
		Telemetry: telemetry.Config{
			BenchCPUs:  benchCPUs,
			ExtCPUs:    extCPUs,
			EnablePerf: *enablePerf,
		},
		NoiseGate: epoch.NoiseGate{
			MaxExtCPUBusyRatio: *maxExtCPU,
			MaxSchedRunDelayNS: *maxRunDelayNS,
			MinCPUFreqMHz:      *minFreqMHz,
		},
	})
	if err != nil {
		return err
	}

	cfg := config.NewConfig()
	cfg.Proxy.Addr = *listen
	cfg.Proxy.MaxConnections = 0
	cfg.Proxy.FrontendKeepalive.Enabled = false
	cfg.Proxy.BackendHealthyKeepalive.Enabled = false
	cfg.Proxy.BackendUnhealthyKeepalive.Enabled = false
	cfg.Proxy.GracefulWaitBeforeShutdown = 0
	cfg.Proxy.GracefulCloseConnTimeout = 5

	hsHandler := &backend.CustomHandshakeHandler{
		GetRouterFn: func(_ backend.ConnContext, _ *pnet.HandshakeResp) (router.Router, error) {
			return rt, nil
		},
	}

	srv, err := proxy.NewSQLServer(logger.Named("proxy"), cfg, nil, id.NewIDManager(), nil, hsHandler, nil, nil)
	if err != nil {
		return err
	}
	srv.SetCmdObserver(rt.Observer())
	srv.SetDisableBackendMonitor(true)
	if *initSQLA != "" || *initSQLB != "" {
		sqlA, sqlB := *initSQLA, *initSQLB
		srv.SetInitSQL(func(backendID string) string {
			if backendID == "A" {
				return sqlA
			}
			return sqlB
		})
	}
	if *injectDelayB > 0 {
		delayB := *injectDelayB
		srv.SetInjectDelay(func(backendID string) time.Duration {
			if backendID == "B" {
				return delayB
			}
			return 0
		})
	}

	var adminSrv *epoch.AdminServer
	if *adminAddr != "" {
		adminSrv, err = epoch.StartAdminServer(*adminAddr, coord)
		if err != nil {
			_ = srv.Close()
			return err
		}
		logger.Info("admin HTTP server listening", zap.String("addr", adminSrv.Addr()))
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	cfgCh := make(chan *config.Config)
	srv.Run(ctx, cfgCh)
	logger.Info("benchproxy SQL server listening",
		zap.Strings("addrs", srv.Addrs()),
		zap.String("backend_a", *backendA),
		zap.String("backend_b", *backendB),
		zap.String("out_dir", *outDir),
	)

	coordErrCh := make(chan error, 1)
	go func() {
		coordErrCh <- coord.Run(ctx)
	}()

	var runErr error
	if *exitOnDone {
		select {
		case runErr = <-coordErrCh:
		case <-ctx.Done():
			coord.Stop()
			runErr = <-coordErrCh
		}
	} else {
		<-ctx.Done()
		coord.Stop()
		runErr = <-coordErrCh
	}

	close(cfgCh)
	if adminSrv != nil {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = adminSrv.Close(shutCtx)
		shutCancel()
	}
	srv.PreClose()
	_ = srv.Close()
	return runErr
}

func runAnalyze(args []string) error {
	fs := flag.NewFlagSet("analyze", flag.ExitOnError)
	def := stats.DefaultOptions()
	var (
		dir          = fs.String("dir", "./results/latest", "Directory containing epoch_summary.jsonl and samples.jsonl")
		trimLow      = fs.Float64("trim-low", def.TrimLow, "Lower quantile bound for asymmetric trimmed mean")
		trimHigh     = fs.Float64("trim-high", def.TrimHigh, "Upper quantile bound for asymmetric trimmed mean")
		minSamples   = fs.Int("min-samples", def.MinSamples, "Minimum samples per half-block")
		exclRollback = fs.Bool("exclude-rollbacks", def.ExcludeRollbacks, "Exclude samples with is_rollback=true")
		alpha        = fs.Float64("alpha", def.Alpha, "Significance level alpha")
		perms        = fs.Int("permutations", def.Permutations, "Monte Carlo sign-flip permutations")
		seed         = fs.Uint64("seed", def.Seed, "Random seed for permutation test")
		useHuber     = fs.Bool("use-huber", def.UseHuber, "Use sign-invariant Huber clipping")
		maxExtCPU    = fs.Float64("max-ext-cpu", 0, "Exogenous gate: max ext_cpu_busy_ratio (0 = off)")
		maxRunDelay  = fs.Uint64("max-run-delay-ns", 0, "Exogenous gate: max sched_run_delay_ns (0 = off)")
		minFreqMHz   = fs.Float64("min-freq-mhz", 0, "Exogenous gate: min cpu_freq_mhz_mean (0 = off)")
		inclPerStmt  = fs.Bool("include-per-stmt", def.IncludePerStmt, "Analyze per-statement and per-transaction strata")
		jsonOut      = fs.String("json-out", "", "Optional path to write JSON report")
		mdOut        = fs.String("md-out", "", "Optional path to write Markdown report")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	opts := stats.Options{
		TrimLow:            *trimLow,
		TrimHigh:           *trimHigh,
		UpperTrimHigh:      def.UpperTrimHigh,
		MinSamples:         *minSamples,
		ExcludeRollbacks:   *exclRollback,
		Alpha:              *alpha,
		Permutations:       *perms,
		Seed:               *seed,
		UseHuber:           *useHuber,
		MaxExtCPUBusy:      *maxExtCPU,
		MaxSchedRunDelayNS: *maxRunDelay,
		MinCPUFreqMHz:      *minFreqMHz,
		IncludePerStmt:     *inclPerStmt,
	}

	rep, err := stats.Analyze(*dir, opts)
	if err != nil {
		return err
	}
	md := stats.FormatMarkdown(rep)
	fmt.Print(md)

	if *mdOut != "" {
		if err := os.MkdirAll(filepath.Dir(*mdOut), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(*mdOut, []byte(md), 0o644); err != nil {
			return err
		}
	}
	if *jsonOut != "" {
		if err := os.MkdirAll(filepath.Dir(*jsonOut), 0o755); err != nil {
			return err
		}
		data, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(*jsonOut, append(data, '\n'), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func runGenCert(args []string) error {
	fs := flag.NewFlagSet("gencert", flag.ExitOnError)
	certPath := fs.String("cert", "./certs/session-token.crt", "Output PEM certificate path")
	keyPath := fs.String("key", "./certs/session-token.key", "Output PEM private key path")
	if err := fs.Parse(args); err != nil {
		return err
	}

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return err
	}
	now := time.Now().Add(-1 * time.Hour)
	tmpl := x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "tiproxy-benchmark-session-token",
			Organization: []string{"tiproxy-benchmark-proxy"},
		},
		NotBefore:             now,
		NotAfter:              now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(*certPath), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*keyPath), 0o755); err != nil {
		return err
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(*certPath, certPEM, 0o644); err != nil {
		return err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)})
	if err := os.WriteFile(*keyPath, keyPEM, 0o600); err != nil {
		return err
	}
	fmt.Printf("generated session-token cert=%s key=%s\n", *certPath, *keyPath)
	return nil
}

func runCalibrateAA(args []string) error {
	fs := flag.NewFlagSet("calibrate-aa", flag.ExitOnError)
	alpha := fs.Float64("alpha", 0.05, "Significance level alpha")
	inputs := fs.String("inputs", "", "Comma-separated JSON report paths or globs")
	jsonOut := fs.String("json-out", "", "Optional path to write aggregate JSON report")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var paths []string
	if *inputs != "" {
		for _, pat := range strings.Split(*inputs, ",") {
			pat = strings.TrimSpace(pat)
			if pat == "" {
				continue
			}
			matches, err := filepath.Glob(pat)
			if err != nil {
				return err
			}
			paths = append(paths, matches...)
		}
	}
	paths = append(paths, fs.Args()...)
	if len(paths) == 0 {
		return fmt.Errorf("no input JSON report files provided")
	}

	reports := make([]*stats.AnalysisReport, 0, len(paths))
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var rep stats.AnalysisReport
		if err := json.Unmarshal(data, &rep); err != nil {
			return fmt.Errorf("parse %s: %w", p, err)
		}
		reports = append(reports, &rep)
	}

	cal := stats.AggregateAACalibration(reports, *alpha)
	fmt.Print(stats.FormatAACalibrationMarkdown(cal))

	if *jsonOut != "" {
		if err := os.MkdirAll(filepath.Dir(*jsonOut), 0o755); err != nil {
			return err
		}
		data, err := json.MarshalIndent(cal, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(*jsonOut, append(data, '\n'), 0o644); err != nil {
			return err
		}
	}
	return nil
}
