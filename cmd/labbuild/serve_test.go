package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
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
	"github.com/afq984/labbuild/internal/sandbox"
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
		listen:         "bufnet",
		dataDir:        dataDir,
		tokenFile:      tokenFile,
		jobs:           1,
		defaultTimeout: defaultActionTimeout,
		maxTimeout:     maxActionTimeout,
		verbose:        true,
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

func TestWatchFingerprints(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	environments := environment.NewSet("host:a")
	if err := environments.AddRoot("debian", "/roots/debian", "rootfs:a"); err != nil {
		t.Fatal(err)
	}
	check := func(round int, wantHost, wantRoot string) {
		t.Helper()
		host, _ := environments.Fingerprint(environment.HostName)
		root, _ := environments.Fingerprint("debian")
		if host != wantHost || root != wantRoot {
			t.Errorf("before round %d: fingerprints %q, %q; want %q, %q", round, host, root, wantHost, wantRoot)
		}
	}

	// Each round fingerprints the host and then the root, so each call
	// checks what the previous round led to and no waiting is needed.
	rounds := 0
	host := func(context.Context) (string, error) {
		rounds++
		switch rounds {
		case 1:
			return "", errors.New("cannot read the host")
		case 2:
			check(2, "host:a", "rootfs:b")
			return "host:b", nil
		default:
			check(3, "host:b", "rootfs:b")
			cancel()
			return "host:b", nil
		}
	}
	root := func(context.Context) (string, error) {
		if rounds == 2 {
			return "", errors.New("cannot read the root")
		}
		return "rootfs:b", nil
	}

	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchFingerprints(ctx, environments, time.Millisecond, []watchedEnvironment{
			{name: environment.HostName, fingerprint: host},
			{name: "debian", fingerprint: root},
		}, logger)
	}()
	<-done
	if rounds != 3 {
		t.Errorf("fingerprinted the host %d times, want 3", rounds)
	}
	for _, want := range []string{
		`msg="an environment changed" environment=debian fingerprint=rootfs:b previous=rootfs:a`,
		`msg="an environment changed" environment=host fingerprint=host:b previous=host:a`,
		`environment=host err="cannot read the host"`,
		`environment=debian err="cannot read the root"`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs do not contain %q:\n%s", want, logs.String())
		}
	}
}

func TestRootfsFlags(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	required := []string{"--data-dir", "data", "--token-file", "token"}

	args := slices.Concat(required, []string{"--rootfs", "docker.io/library/debian:13-slim=" + dir + "/",
		"--rootfs", "other=" + dir, "--default-rootfs", "other"})
	cfg, _, ok := parseServeFlags(args, io.Discard)
	want := rootfsFlag{{"docker.io/library/debian:13-slim", dir}, {"other", dir}}
	if !ok || !slices.Equal(cfg.rootfs, want) || cfg.defaultRootfs != "other" {
		t.Errorf("parsed %+v, %q, %v; want %+v, other", cfg.rootfs, cfg.defaultRootfs, ok, want)
	}

	for _, value := range []string{"", "name", "=" + dir, "name=relative/dir", "name=" + file, "name=" + link, "name=" + filepath.Join(dir, "absent")} {
		var stderr bytes.Buffer
		if _, code, ok := parseServeFlags(slices.Concat(required, []string{"--rootfs", value}), &stderr); ok || code != 2 {
			t.Errorf("--rootfs %q was accepted", value)
		}
	}
}

func TestActionTimeoutFlags(t *testing.T) {
	required := []string{"--data-dir", "data", "--token-file", "token"}

	cfg, _, ok := parseServeFlags(required, io.Discard)
	if !ok || cfg.defaultTimeout != time.Hour || cfg.maxTimeout != 24*time.Hour {
		t.Errorf("defaults are %v, %v, %v; want 1h, 24h", cfg.defaultTimeout, cfg.maxTimeout, ok)
	}

	args := slices.Concat(required, []string{"--default-action-timeout", "45m", "--max-action-timeout", "2h"})
	cfg, _, ok = parseServeFlags(args, io.Discard)
	if !ok || cfg.defaultTimeout != 45*time.Minute || cfg.maxTimeout != 2*time.Hour {
		t.Errorf("parsed %v, %v, %v; want 45m, 2h", cfg.defaultTimeout, cfg.maxTimeout, ok)
	}

	for _, bad := range [][]string{
		{"--default-action-timeout", "0"},
		{"--default-action-timeout", "-1m"},
		{"--default-action-timeout", "2h", "--max-action-timeout", "1h"},
		{"--max-action-timeout", "30m"}, // Below the built-in default.
	} {
		var stderr bytes.Buffer
		if _, code, ok := parseServeFlags(slices.Concat(required, bad), &stderr); ok || code != 2 {
			t.Errorf("%v was accepted", bad)
		} else if !strings.Contains(stderr.String(), "--default-action-timeout") || !strings.Contains(stderr.String(), "--max-action-timeout") {
			t.Errorf("%v: error does not name the flags: %q", bad, stderr.String())
		}
	}
}

func TestNewEnvironments(t *testing.T) {
	dir := t.TempDir()
	cfg := serveConfig{rootfs: rootfsFlag{{"debian", dir}}, defaultRootfs: "debian"}
	environments, err := newEnvironments(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	env, err := environments.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	if env.Name != "debian" || env.Root != sandbox.Root(dir) || !strings.HasPrefix(env.Fingerprint, "rootfs:") {
		t.Errorf("the default environment is %+v, want the root filesystem debian on %s", env, dir)
	}
}
