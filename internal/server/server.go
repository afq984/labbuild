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

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"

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

// ServerOptions returns the options a grpc.Server needs so that a batch
// request at the advertised size limit fits in one gRPC message. gRPC's
// default limit of 4 MiB would reject it.
func ServerOptions() []grpc.ServerOption {
	const limit = maxBatchTotalSize + messageSizeSlack
	return []grpc.ServerOption{
		grpc.MaxRecvMsgSize(limit),
		grpc.MaxSendMsgSize(limit),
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

	// Lifetime bounds the executions: they run until it is cancelled, which
	// is meant for server shutdown, and not just until their client goes
	// away. If it is nil, they are not bounded.
	Lifetime context.Context

	// Logger receives errors that no client sees. If it is nil, it is
	// slog.Default().
	Logger *slog.Logger
}

// Register registers the services on s. It takes a *grpc.Server rather than
// a grpc.ServiceRegistrar because the ByteStream package requires one.
func Register(s *grpc.Server, cfg Config) {
	cache := &resultCache{blobs: cfg.Blobs, results: cfg.Results, environments: cfg.Environments}
	repb.RegisterCapabilitiesServer(s, &capabilitiesServer{execEnabled: cfg.Executor != nil})
	repb.RegisterContentAddressableStorageServer(s, &casServer{blobs: cfg.Blobs})
	bytestream.RegisterByteStreamServer(s, &byteStreamServer{blobs: cfg.Blobs})
	repb.RegisterActionCacheServer(s, &actionCacheServer{cache: cache})
	if cfg.Executor != nil {
		repb.RegisterExecutionServer(s, newExecutionServer(cfg, cache))
	}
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
