package server

import (
	"bytes"
	"context"
	"net"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"github.com/afq984/labbuild/internal/actioncache"
	"github.com/afq984/labbuild/internal/cas"
	"github.com/afq984/labbuild/internal/digest"
	"github.com/afq984/labbuild/internal/environment"
)

// testEnv is a server on an in-memory connection, with clients for each
// service and direct access to the stores behind it.
type testEnv struct {
	blobs        cas.Store
	results      *actioncache.MemoryStore
	environments *environment.Set

	capabilities repb.CapabilitiesClient
	cas          repb.ContentAddressableStorageClient
	actionCache  repb.ActionCacheClient
	byteStream   bytestream.ByteStreamClient
	execution    repb.ExecutionClient
	stop         func()
}

// A configOption changes the server configuration of a test environment.
type configOption func(*Config)

func newTestEnv(t *testing.T, options ...configOption) *testEnv {
	t.Helper()
	env := &testEnv{
		blobs:        cas.NewMemoryStore(),
		results:      actioncache.NewMemoryStore(),
		environments: environment.NewSet("test-host"),
	}

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(ServerOptions()...)
	cfg := Config{Blobs: env.blobs, Results: env.results, Environments: env.environments, Lifetime: t.Context()}
	for _, o := range options {
		o(&cfg)
	}
	env.blobs = cfg.Blobs
	closeUploads := Register(srv, cfg)
	go srv.Serve(lis)
	env.stop = func() {
		srv.Stop()
		closeUploads()
	}
	t.Cleanup(env.stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxBatchTotalSize+messageSizeSlack)),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	env.capabilities = repb.NewCapabilitiesClient(conn)
	env.cas = repb.NewContentAddressableStorageClient(conn)
	env.actionCache = repb.NewActionCacheClient(conn)
	env.byteStream = bytestream.NewByteStreamClient(conn)
	env.execution = repb.NewExecutionClient(conn)
	return env
}

// put stores data in the CAS and returns its digest.
func (e *testEnv) put(t *testing.T, data []byte) digest.Digest {
	t.Helper()
	d := digest.OfBytes(data)
	if err := e.blobs.Put(t.Context(), d, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	return d
}

// wantCode fails the test unless err is a gRPC error with the given code.
func wantCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("error = %v (code %v), want code %v", err, got, want)
	}
}

// putMessage stores the serialized form of m in the CAS and returns its
// digest.
func (e *testEnv) putMessage(t *testing.T, m proto.Message) digest.Digest {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return e.put(t, b)
}
