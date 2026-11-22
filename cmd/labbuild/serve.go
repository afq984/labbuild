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
	"github.com/afq984/labbuild/internal/cgroup"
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

	// actionPids limits the processes and threads of one action. Threads
	// count, and rustc and Chrome use hundreds, so this only stops runaway
	// forking.
	actionPids = 16384

	// Defaults for the memory limits, as percentages of physical memory.
	// The total leaves room for the server and the host.
	defaultActionMemoryPercent      = 25
	defaultTotalActionMemoryPercent = 90
)

type serveConfig struct {
	listen    string
	dataDir   string
	tokenFile string
	jobs      int
	verbose   bool

	// Memory limits in bytes of one action and of all actions together.
	// Zero means the default percentage of physical memory.
	actionMemory, totalActionMemory size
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
	fs.Var(&cfg.actionMemory, "action-memory", "memory limit of one action, such as 16G or 512M (default 25% of physical memory)")
	fs.Var(&cfg.totalActionMemory, "total-action-memory", "memory limit of all actions together (default 90% of physical memory)")
	fs.BoolVar(&cfg.verbose, "verbose", false, "log each RPC at debug level")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: labbuild serve --listen <addr> --data-dir <dir> --token-file <file> [--jobs <n>] [--action-memory <size>] [--total-action-memory <size>] [--verbose]")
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
	grpcServer, closeServer, err := newGRPCServer(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer closeServer()

	lis, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return fmt.Errorf("listen on %q: %w", cfg.listen, err)
	}
	return serveListener(ctx, lis, grpcServer, cfg.dataDir, logger)
}

// newGRPCServer builds the server and returns its cleanup function, which
// must run after gRPC has finished handling requests.
func newGRPCServer(ctx context.Context, cfg serveConfig, logger *slog.Logger) (*grpc.Server, func(), error) {
	token, err := auth.LoadToken(cfg.tokenFile)
	if err != nil {
		return nil, nil, err
	}
	blobs, err := cas.NewDiskStore(filepath.Join(cfg.dataDir, "cas"), logger)
	if err != nil {
		return nil, nil, err
	}
	closeBlobs := func() {
		if err := blobs.Close(); err != nil {
			logger.Error("cannot persist CAS blobs on shutdown", "err", err)
		}
	}
	built := false
	defer func() {
		if !built {
			closeBlobs()
		}
	}()
	results, err := actioncache.NewDiskStore(filepath.Join(cfg.dataDir, "ac"))
	if err != nil {
		return nil, nil, err
	}

	hostname, err := os.Hostname()
	if err != nil {
		hostname = "labbuild"
	}
	cgroups, actionMemory := openCgroups(cfg, logger)
	executor, err := worker.New(worker.Config{
		Name:           hostname,
		Blobs:          blobs,
		BuildRoot:      filepath.Join(cfg.dataDir, "build"), // Same filesystem as the CAS, for reflinks.
		Jobs:           cfg.jobs,
		DefaultTimeout: defaultActionTimeout,
		MaxTimeout:     maxActionTimeout,
		Cgroups:        cgroups,
		ActionMemory:   actionMemory,
		ActionPids:     actionPids,
		Logger:         logger,
	})
	if err != nil {
		return nil, nil, err
	}

	start := time.Now()
	hostFingerprint, err := environment.HostFingerprint(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("fingerprint the host: %w", err)
	}
	logger.Info("fingerprinted the host", "fingerprint", hostFingerprint, "duration", time.Since(start))
	environments := environment.NewSet(hostFingerprint)
	lifetime, cancel := context.WithCancel(ctx)
	go watchHostFingerprint(lifetime, environments, hostFingerprintInterval, environment.HostFingerprint, logger)

	opts := append(server.ServerOptions(),
		grpc.WaitForHandlers(true),
		grpc.ChainUnaryInterceptor(logUnaryInterceptor(logger), auth.UnaryInterceptor(token)),
		grpc.ChainStreamInterceptor(logStreamInterceptor(logger), auth.StreamInterceptor(token)),
	)
	grpcServer := grpc.NewServer(opts...)
	closeServices := server.Register(grpcServer, server.Config{
		Blobs:        blobs,
		Results:      results,
		Environments: environments,
		Executor:     executor,
		Lifetime:     lifetime,
	})
	built = true
	return grpcServer, func() {
		cancel()
		closeServices()
		closeBlobs()
	}, nil
}

// openCgroups takes over the cgroup this process runs in, if it is delegated
// to us, to limit the actions. It returns the cgroup and the memory limit of
// one action. Without a usable cgroup it returns nil and runs actions without
// limits: cache integrity does not depend on them, because the PID namespace
// already guarantees that nothing survives an action.
func openCgroups(cfg serveConfig, logger *slog.Logger) (*cgroup.Root, int64) {
	root, actionMemory, err := tryOpenCgroups(cfg)
	if err != nil {
		logger.Warn("running actions without resource limits: " + err.Error())
		return nil, 0
	}
	logger.Info("limiting actions with cgroups", "action_memory", actionMemory, "action_pids", actionPids)
	return root, actionMemory
}

func tryOpenCgroups(cfg serveConfig) (*cgroup.Root, int64, error) {
	actionMemory, total := int64(cfg.actionMemory), int64(cfg.totalActionMemory)
	if actionMemory == 0 || total == 0 {
		physical, err := physicalMemory()
		if err != nil {
			return nil, 0, fmt.Errorf("cannot find the default memory limits: %w", err)
		}
		if actionMemory == 0 {
			actionMemory = physical / 100 * defaultActionMemoryPercent
		}
		if total == 0 {
			total = physical / 100 * defaultTotalActionMemoryPercent
		}
	}
	root, err := cgroup.Open("", total)
	if err != nil {
		return nil, 0, err
	}
	return root, actionMemory, nil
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
		if next == previous {
			continue
		}
		if err := environments.SetFingerprint(environment.HostName, next); err != nil {
			logger.Error("cannot update the host fingerprint", "err", err)
			continue
		}
		logger.Info("the host changed", "fingerprint", next, "previous", previous, "duration", time.Since(start))
	}
}

func serveListener(ctx context.Context, lis net.Listener, grpcServer *grpc.Server, dataDir string, logger *slog.Logger) error {
	defer grpcServer.Stop()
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
