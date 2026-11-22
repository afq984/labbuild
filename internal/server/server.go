// Package server implements the gRPC services of the Remote Execution API
// that a client needs from a cache: Capabilities, ContentAddressableStorage,
// ByteStream and ActionCache.
//
// labbuild serves a single, unnamed instance and supports SHA-256 and
// uncompressed blobs only; requests that ask for anything else are rejected
// with INVALID_ARGUMENT.
package server

import (
	"context"
	"log/slog"
	"time"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"

	"github.com/afq984/labbuild/internal/actioncache"
	"github.com/afq984/labbuild/internal/cas"
	"github.com/afq984/labbuild/internal/environment"
	"github.com/afq984/labbuild/internal/execution"
)

const (
	// maxBatchTotalSize is the most blob data a batch RPC may carry. It is
	// advertised in the capabilities.
	maxBatchTotalSize = 4 << 20

	// messageSizeSlack is how much a gRPC message may exceed the blob data
	// it carries, for digests and other fields.
	messageSizeSlack = 1 << 20
)

// ServerOptions returns the options a grpc.Server needs: a message size limit
// that lets a batch request at the advertised size limit fit in one gRPC
// message (gRPC's default of 4 MiB would reject it), and a keepalive policy
// that tolerates clients that ping often.
func ServerOptions() []grpc.ServerOption {
	const limit = maxBatchTotalSize + messageSizeSlack
	return []grpc.ServerOption{
		grpc.MaxRecvMsgSize(limit),
		grpc.MaxSendMsgSize(limit),
		// By default gRPC-Go closes a connection whose client pings more
		// often than every 5 minutes (GOAWAY "too_many_pings"), which
		// Bazel reports as "UNAVAILABLE: io exception". Bazel users set
		// --grpc_keepalive_time to keep idle connections alive through
		// NATs and VPNs, and clients may ping while no call is active.
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	}
}

// Config says what the services are backed by.
type Config struct {
	// Blobs is the CAS.
	Blobs cas.Store

	// Results is the action cache.
	Results actioncache.Store

	// Environments holds the environments actions can run in. It is
	// required.
	Environments *environment.Set

	// Executor runs actions. If it is nil the Execution service is not
	// registered and the capabilities say that execution is disabled.
	Executor execution.Executor

	// Lifetime is the server shutdown context. Executions and uploads can
	// continue after their RPC ends. If nil, the context has no deadline or
	// cancellation.
	Lifetime context.Context

	// Logger receives errors that no client sees. If it is nil, it is
	// slog.Default().
	Logger *slog.Logger

	uploadIdleTime time.Duration // overrides the default in tests
}

// Register registers the services on s. Call the returned function after
// stopping the RPC handlers and cancelling cfg.Lifetime. It aborts unfinished
// uploads and waits for them and any detached executions to finish.
func Register(s *grpc.Server, cfg Config) func() {
	cache := &resultCache{blobs: cfg.Blobs, results: cfg.Results, environments: cfg.Environments}
	uploads := newUploadRegistry(cfg.Lifetime, cfg.uploadIdleTime)
	repb.RegisterCapabilitiesServer(s, &capabilitiesServer{execEnabled: cfg.Executor != nil})
	repb.RegisterContentAddressableStorageServer(s, &casServer{blobs: cfg.Blobs})
	bytestream.RegisterByteStreamServer(s, &byteStreamServer{blobs: cfg.Blobs, uploads: uploads})
	repb.RegisterActionCacheServer(s, &actionCacheServer{cache: cache})
	if cfg.Executor != nil {
		execution := newExecutionServer(cfg, cache)
		repb.RegisterExecutionServer(s, execution)
		return func() {
			uploads.close()
			execution.running.Wait()
		}
	}
	return uploads.close
}

func newExecutionServer(cfg Config, cache *resultCache) *executionServer {
	srv := &executionServer{
		blobs:        cfg.Blobs,
		results:      cfg.Results,
		cache:        cache,
		environments: cfg.Environments,
		executor:     cfg.Executor,
		operations:   newOperations(),
		lifetime:     cfg.Lifetime,
		logger:       cfg.Logger,
	}
	if srv.lifetime == nil {
		srv.lifetime = context.Background()
	}
	if srv.logger == nil {
		srv.logger = slog.Default()
	}
	return srv
}
