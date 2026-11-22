package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/afq984/labbuild/internal/environment"
)

func TestSubcommandDispatch(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantCode int
		wantOut  string
	}{
		{name: "no args", args: nil, wantCode: 2, wantOut: "Usage: labbuild"},
		{name: "unknown subcommand", args: []string{"bogus"}, wantCode: 2, wantOut: "unknown subcommand"},
		{name: "help flag", args: []string{"--help"}, wantCode: 0, wantOut: "Usage: labbuild"},
		{name: "serve help mentions plain TCP", args: []string{"serve", "--help"}, wantCode: 0, wantOut: "TLS is not supported yet"},
		{name: "serve missing required flags", args: []string{"serve"}, wantCode: 2, wantOut: "--data-dir"},
		{name: "serve unexpected positional arg", args: []string{"serve", "--data-dir", "data", "--token-file", "token", "extra"}, wantCode: 2, wantOut: "unexpected arguments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			got := run(t.Context(), tc.args, &stderr)
			if got != tc.wantCode {
				t.Fatalf("run(%v) = %d, want %d (stderr: %s)", tc.args, got, tc.wantCode, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantOut) {
				t.Fatalf("stderr = %q, want substring %q", stderr.String(), tc.wantOut)
			}
		})
	}
}

func TestServeListenerAuthLoggingAndShutdown(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("test-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	cfg := serveConfig{
		listen:    "bufnet",
		dataDir:   dataDir,
		tokenFile: tokenFile,
		jobs:      1,
		verbose:   true,
	}
	serveCtx, cancelServe := context.WithCancel(t.Context())
	defer cancelServe()
	grpcServer, closeServer, err := newGRPCServer(serveCtx, cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer closeServer()

	lis := bufconn.Listen(1 << 20)
	done := make(chan error, 1)
	go func() {
		done <- serveListener(serveCtx, lis, grpcServer, dataDir, logger)
	}()

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		cancelServe()
		t.Fatal(err)
	}
	defer conn.Close()

	client := repb.NewCapabilitiesClient(conn)

	// Unauthenticated call must fail with UNAUTHENTICATED.
	if _, err := client.GetCapabilities(t.Context(), &repb.GetCapabilitiesRequest{}); status.Code(err) != codes.Unauthenticated {
		cancelServe()
		t.Fatalf("unauthenticated GetCapabilities = %v, want Unauthenticated", err)
	}

	// Authenticated call must succeed.
	authCtx := metadata.NewOutgoingContext(t.Context(), metadata.Pairs("authorization", "Bearer test-secret"))
	if _, err := client.GetCapabilities(authCtx, &repb.GetCapabilitiesRequest{}); err != nil {
		cancelServe()
		t.Fatalf("authenticated GetCapabilities = %v", err)
	}

	// Graceful shutdown via context cancellation.
	cancelServe()
	if err := <-done; err != nil {
		t.Fatalf("serveListener() = %v, want nil", err)
	}

	// Verify CAS and AC subdirectories were created.
	for _, sub := range []string{"cas", "ac"} {
		if _, err := os.Stat(filepath.Join(dataDir, sub)); err != nil {
			t.Errorf("expected %s directory under data-dir: %v", sub, err)
		}
	}

	// Verify startup log and per-RPC debug logs.
	logs := logBuf.String()
	for _, want := range []string{
		"msg=listening",
		"msg=\"recovered unsynced CAS blobs\" kept=0 removed=0",
		"data_dir=",
		"GetCapabilities",
		"code=Unauthenticated",
		"code=OK",
		"duration=",
		"msg=\"shutting down\"",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs missing %q:\n%s", want, logs)
		}
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestWatchHostFingerprint(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	environments := environment.NewSet("host:a")
	current := func() string {
		fp, _ := environments.Fingerprint(environment.HostName)
		return fp
	}

	// Each call checks what the previous one led to, so no waiting is needed.
	calls := 0
	fingerprint := func(context.Context) (string, error) {
		calls++
		switch calls {
		case 1:
			return "", errors.New("cannot read the host")
		case 2:
			if got := current(); got != "host:a" {
				t.Errorf("after a failure the fingerprint is %q, want host:a", got)
			}
			return "host:b", nil
		default:
			if got := current(); got != "host:b" {
				t.Errorf("after a change the fingerprint is %q, want host:b", got)
			}
			cancel()
			return "host:b", nil
		}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		watchHostFingerprint(ctx, environments, time.Millisecond, fingerprint, slog.New(slog.DiscardHandler))
	}()
	<-done
	if calls != 3 {
		t.Errorf("fingerprinted %d times, want 3", calls)
	}
}
