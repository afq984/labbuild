package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/status"

	"github.com/afq984/labbuild/internal/actioncache"
	"github.com/afq984/labbuild/internal/auth"
	"github.com/afq984/labbuild/internal/cas"
	"github.com/afq984/labbuild/internal/environment"
	"github.com/afq984/labbuild/internal/server"
	"github.com/afq984/labbuild/internal/worker"
)

const (
	shutdownTimeout = 5 * time.Second

	// Actions that set no timeout get the default one, and no action may
	// run longer than the maximum.
	defaultActionTimeout = 10 * time.Minute
	maxActionTimeout     = time.Hour

	// hostFingerprintInterval is how often the host is fingerprinted again.
	// The walk takes seconds, so this keeps its cost negligible, while a
	// host update is noticed within minutes.
	hostFingerprintInterval = 5 * time.Minute
)

type serveConfig struct {
	listen    string
	dataDir   string
	tokenFile string
	jobs      int
	verbose   bool
}

func runServe(ctx context.Context, args []string, stderr io.Writer) int {
	cfg, code, ok := parseServeFlags(args, stderr)
	if !ok {
		return code
	}

	level := slog.LevelInfo
	if cfg.verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	if err := serve(ctx, cfg, logger); err != nil {
		logger.Error("server failed", "err", err)
		return 1
	}
	return 0
}

func parseServeFlags(args []string, stderr io.Writer) (serveConfig, int, bool) {
	var cfg serveConfig
	fs := flag.NewFlagSet("labbuild serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.listen, "listen", "127.0.0.1:8980", "TCP address to listen on (plain TCP; TLS is not supported yet)")
	fs.StringVar(&cfg.dataDir, "data-dir", "", "directory for the CAS and action cache (required)")
	fs.StringVar(&cfg.tokenFile, "token-file", "", "file containing the bearer token (required)")
	fs.IntVar(&cfg.jobs, "jobs", runtime.NumCPU(), "number of actions that may run at once")
	fs.BoolVar(&cfg.verbose, "verbose", false, "log each RPC at debug level")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: labbuild serve --listen <addr> --data-dir <dir> --token-file <file> [--jobs <n>] [--verbose]")
		fmt.Fprintln(stderr)
		fmt.Fprintln(stderr, "Serves the Remote Execution API cache and execution over plain TCP (TLS is not supported yet).")
		fmt.Fprintln(stderr)
		fmt.Fprintln(stderr, "Flags:")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return serveConfig{}, 0, false
		}
		return serveConfig{}, 2, false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "labbuild serve: unexpected arguments: %v\n", fs.Args())
		fs.Usage()
		return serveConfig{}, 2, false
	}
	if cfg.jobs < 1 {
		fmt.Fprintln(stderr, "labbuild serve: --jobs must be at least 1")
		fs.Usage()
		return serveConfig{}, 2, false
	}
	if cfg.listen == "" || cfg.dataDir == "" || cfg.tokenFile == "" {
		fmt.Fprintln(stderr, "labbuild serve: --listen, --data-dir, and --token-file must be non-empty")
		fs.Usage()
		return serveConfig{}, 2, false
	}
	return cfg, 0, true
}

func serve(ctx context.Context, cfg serveConfig, logger *slog.Logger) error {
	grpcServer, err := newGRPCServer(ctx, cfg, logger)
	if err != nil {
		return err
	}

	lis, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return fmt.Errorf("listen on %q: %w", cfg.listen, err)
	}
	return serveListener(ctx, lis, grpcServer, cfg.dataDir, logger)
}

// newGRPCServer builds the server. Executions run until ctx is cancelled.
func newGRPCServer(ctx context.Context, cfg serveConfig, logger *slog.Logger) (*grpc.Server, error) {
	token, err := auth.LoadToken(cfg.tokenFile)
	if err != nil {
		return nil, err
	}
	blobs, err := cas.NewDiskStore(filepath.Join(cfg.dataDir, "cas"))
	if err != nil {
		return nil, err
	}
	results, err := actioncache.NewDiskStore(filepath.Join(cfg.dataDir, "ac"))
	if err != nil {
		return nil, err
	}

	hostname, err := os.Hostname()
	if err != nil {
		hostname = "labbuild"
	}
	executor, err := worker.New(worker.Config{
		Name:           hostname,
		Blobs:          blobs,
		BuildRoot:      filepath.Join(cfg.dataDir, "build"), // Same filesystem as the CAS, for reflinks.
		Jobs:           cfg.jobs,
		DefaultTimeout: defaultActionTimeout,
		MaxTimeout:     maxActionTimeout,
	})
	if err != nil {
		return nil, err
	}

	start := time.Now()
	hostFingerprint, err := environment.HostFingerprint(ctx)
	if err != nil {
		return nil, fmt.Errorf("fingerprint the host: %w", err)
	}
	logger.Info("fingerprinted the host", "fingerprint", hostFingerprint, "duration", time.Since(start))
	environments := environment.NewSet(hostFingerprint)
	go watchHostFingerprint(ctx, environments, hostFingerprintInterval, environment.HostFingerprint, logger)

	opts := append(server.ServerOptions(),
		grpc.ChainUnaryInterceptor(logUnaryInterceptor(logger), auth.UnaryInterceptor(token)),
		grpc.ChainStreamInterceptor(logStreamInterceptor(logger), auth.StreamInterceptor(token)),
	)
	grpcServer := grpc.NewServer(opts...)
	server.Register(grpcServer, server.Config{
		Blobs:        blobs,
		Results:      results,
		Environments: environments,
		Executor:     executor,
		Lifetime:     ctx,
	})
	return grpcServer, nil
}

// watchHostFingerprint recomputes the host's fingerprint every interval until
// ctx is cancelled, and updates environments when it changed. A failed
// recomputation keeps the previous fingerprint; the next one tries again.
func watchHostFingerprint(ctx context.Context, environments *environment.Set, interval time.Duration,
	fingerprint func(context.Context) (string, error), logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		start := time.Now()
		next, err := fingerprint(ctx)
		if err != nil {
			if ctx.Err() == nil {
				logger.Error("cannot fingerprint the host; keeping the previous fingerprint", "err", err)
			}
			continue
		}
		previous, _ := environments.Fingerprint(environment.HostName)
		if next != previous {
			environments.SetHostFingerprint(next)
			logger.Info("the host changed", "fingerprint", next, "previous", previous, "duration", time.Since(start))
		}
	}
}

func serveListener(ctx context.Context, lis net.Listener, grpcServer *grpc.Server, dataDir string, logger *slog.Logger) error {
	logger.Info("listening", "addr", lis.Addr().String(), "data_dir", dataDir)

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- grpcServer.Serve(lis)
	}()

	select {
	case err := <-serveErr:
		if err != nil {
			return fmt.Errorf("serve gRPC: %w", err)
		}
		return nil
	case <-ctx.Done():
		logger.Info("shutting down")
		stopDone := make(chan struct{})
		go func() {
			grpcServer.GracefulStop()
			close(stopDone)
		}()
		select {
		case <-stopDone:
		case <-time.After(shutdownTimeout):
			logger.Warn("graceful shutdown timed out; forcing stop")
			grpcServer.Stop()
			<-stopDone
		}
		if err := <-serveErr; err != nil {
			return fmt.Errorf("serve gRPC: %w", err)
		}
		return nil
	}
}

func logUnaryInterceptor(logger *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		logger.Debug("rpc",
			"method", info.FullMethod,
			"code", status.Code(err).String(),
			"duration", time.Since(start),
		)
		return resp, err
	}
}

func logStreamInterceptor(logger *slog.Logger) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		start := time.Now()
		err := handler(srv, ss)
		logger.Debug("rpc",
			"method", info.FullMethod,
			"code", status.Code(err).String(),
			"duration", time.Since(start),
		)
		return err
	}
}
