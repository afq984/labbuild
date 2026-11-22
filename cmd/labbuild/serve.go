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
	"strings"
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

	// Built-in values of --default-action-timeout and --max-action-timeout.
	// Bazel sends a timeout only for tests, so the default must be long
	// enough for the longest compile or link.
	defaultActionTimeout = time.Hour
	maxActionTimeout     = 24 * time.Hour

	// fingerprintInterval is how often the host and the root filesystems
	// are fingerprinted again. The walk takes seconds, so this keeps its
	// cost negligible, while a host update is noticed within minutes.
	fingerprintInterval = 5 * time.Minute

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

	// Actions that set no timeout get defaultTimeout, and actions that ask
	// for more than maxTimeout are rejected.
	defaultTimeout, maxTimeout time.Duration

	// rootfs lists the root filesystem environments. defaultRootfs names
	// the one that actions without container-image run in; empty means
	// the host.
	rootfs        rootfsFlag
	defaultRootfs string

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
	fs.Var(&cfg.rootfs, "rootfs", "root filesystem `NAME=DIR`: actions with the platform property container-image=NAME run on the unpacked root filesystem in DIR, an absolute path (repeatable)")
	fs.StringVar(&cfg.defaultRootfs, "default-rootfs", "", "`NAME` of the --rootfs that actions without container-image run on (default: the host)")
	fs.DurationVar(&cfg.defaultTimeout, "default-action-timeout", defaultActionTimeout, "timeout of actions that set none")
	fs.DurationVar(&cfg.maxTimeout, "max-action-timeout", maxActionTimeout, "longest timeout an action may ask for; longer requests are rejected")
	fs.BoolVar(&cfg.verbose, "verbose", false, "log each RPC at debug level")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: labbuild serve --listen <addr> --data-dir <dir> --token-file <file> [--jobs <n>] [--action-memory <size>] [--total-action-memory <size>] [--rootfs <name>=<dir>]... [--default-rootfs <name>] [--default-action-timeout <duration>] [--max-action-timeout <duration>] [--verbose]")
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
	if cfg.defaultTimeout <= 0 || cfg.defaultTimeout > cfg.maxTimeout {
		fmt.Fprintf(stderr, "labbuild serve: --default-action-timeout (%v) must be positive and not longer than --max-action-timeout (%v)\n", cfg.defaultTimeout, cfg.maxTimeout)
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
		DefaultTimeout: cfg.defaultTimeout,
		MaxTimeout:     cfg.maxTimeout,
		Cgroups:        cgroups,
		ActionMemory:   actionMemory,
		ActionPids:     actionPids,
		Logger:         logger,
	})
	if err != nil {
		return nil, nil, err
	}

	// lifetime ends when the server has stopped handling requests: it stops
	// the fingerprint watcher and the executions that outlived their RPC.
	lifetime, cancel := context.WithCancel(ctx)
	environments, err := newEnvironments(lifetime, cfg, logger)
	if err != nil {
		cancel()
		return nil, nil, err
	}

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

// A rootfs is a root filesystem environment given with --rootfs.
type rootfs struct {
	name, dir string
}

// rootfsFlag collects the values of the repeatable --rootfs flag.
type rootfsFlag []rootfs

func (f *rootfsFlag) String() string {
	var values []string
	for _, r := range *f {
		values = append(values, r.name+"="+r.dir)
	}
	return strings.Join(values, " ")
}

// Set parses NAME=DIR. The name ends at the first "=": the likely names,
// image references, contain none. Whether the names are unique is up to
// environment.Set.
func (f *rootfsFlag) Set(value string) error {
	name, dir, ok := strings.Cut(value, "=")
	if !ok || name == "" {
		return errors.New("want NAME=DIR")
	}
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("%q is not an absolute path", dir)
	}
	dir = filepath.Clean(dir)
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	*f = append(*f, rootfs{name: name, dir: dir})
	return nil
}

// newEnvironments fingerprints the host and the root filesystems, and keeps
// their fingerprints current until ctx is cancelled.
func newEnvironments(ctx context.Context, cfg serveConfig, logger *slog.Logger) (*environment.Set, error) {
	start := time.Now()
	hostFingerprint, err := environment.HostFingerprint(ctx)
	if err != nil {
		return nil, fmt.Errorf("fingerprint the host: %w", err)
	}
	logger.Info("fingerprinted the host", "fingerprint", hostFingerprint, "duration", time.Since(start))
	environments := environment.NewSet(hostFingerprint)
	watched := []watchedEnvironment{{name: environment.HostName, fingerprint: environment.HostFingerprint}}

	for _, root := range cfg.rootfs {
		fingerprint := func(ctx context.Context) (string, error) {
			return environment.RootFingerprint(ctx, root.dir)
		}
		start := time.Now()
		fp, err := fingerprint(ctx)
		if err != nil {
			return nil, fmt.Errorf("fingerprint root filesystem %q: %w", root.name, err)
		}
		if err := environments.AddRoot(root.name, root.dir, fp); err != nil {
			return nil, err
		}
		logger.Info("fingerprinted a root filesystem", "environment", root.name, "dir", root.dir, "fingerprint", fp, "duration", time.Since(start))
		watched = append(watched, watchedEnvironment{name: root.name, fingerprint: fingerprint})
	}
	if cfg.defaultRootfs != "" {
		if err := environments.SetDefault(cfg.defaultRootfs); err != nil {
			return nil, fmt.Errorf("--default-rootfs: %w", err)
		}
		logger.Info("actions without container-image run in a root filesystem", "environment", cfg.defaultRootfs)
	}

	go watchFingerprints(ctx, environments, fingerprintInterval, watched, logger)
	return environments, nil
}

// A watchedEnvironment is an environment and how to fingerprint it.
type watchedEnvironment struct {
	name        string
	fingerprint func(context.Context) (string, error)
}

// watchFingerprints recomputes the fingerprints of the environments every
// interval until ctx is cancelled, one environment after the other, and
// updates environments when one changed. A failed recomputation keeps the
// previous fingerprint; the next one tries again.
func watchFingerprints(ctx context.Context, environments *environment.Set, interval time.Duration,
	watched []watchedEnvironment, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		for _, env := range watched {
			refreshFingerprint(ctx, environments, env, logger)
		}
	}
}

// refreshFingerprint fingerprints one environment again, and records and
// logs the new fingerprint if it changed.
func refreshFingerprint(ctx context.Context, environments *environment.Set, env watchedEnvironment, logger *slog.Logger) {
	start := time.Now()
	next, err := env.fingerprint(ctx)
	if err != nil {
		if ctx.Err() == nil {
			logger.Error("cannot fingerprint an environment; keeping the previous fingerprint", "environment", env.name, "err", err)
		}
		return
	}
	previous, _ := environments.Fingerprint(env.name)
	if next == previous {
		return
	}
	if err := environments.SetFingerprint(env.name, next); err != nil {
		logger.Error("cannot update a fingerprint", "environment", env.name, "err", err)
		return
	}
	logger.Info("an environment changed", "environment", env.name, "fingerprint", next, "previous", previous, "duration", time.Since(start))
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
