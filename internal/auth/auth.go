// Package auth provides gRPC bearer-token authentication for labbuild
// (rule 7 in docs/design/cache-integrity.md).
package auth

import (
	"context"
	"crypto/subtle"
	"fmt"
	"io"
	"os"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const bearerPrefix = "Bearer "

var errUnauthenticated = status.Error(codes.Unauthenticated, "unauthenticated")

// LoadToken reads a bearer token from path, trimming surrounding whitespace.
// It refuses an empty token and any file accessible by group or others.
func LoadToken(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open token file: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat token file %q: %w", path, err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return "", fmt.Errorf("token file %q has mode %04o: must not be accessible by group or others", path, perm)
	}

	data, err := io.ReadAll(f)
	if err != nil {
		return "", fmt.Errorf("read token file %q: %w", path, err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("token file %q is empty", path)
	}
	return token, nil
}

// UnaryInterceptor returns a gRPC unary server interceptor that requires
// incoming calls to carry the metadata header "authorization: Bearer <token>".
func UnaryInterceptor(token string) grpc.UnaryServerInterceptor {
	want := []byte(token)
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if err := authenticate(ctx, want); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

// StreamInterceptor returns a gRPC stream server interceptor that requires
// incoming streams to carry the metadata header "authorization: Bearer <token>".
func StreamInterceptor(token string) grpc.StreamServerInterceptor {
	want := []byte(token)
	return func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := authenticate(ss.Context(), want); err != nil {
			return err
		}
		return handler(srv, ss)
	}
}

func authenticate(ctx context.Context, want []byte) error {
	if len(want) == 0 {
		return errUnauthenticated
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return errUnauthenticated
	}
	values := md.Get("authorization")
	if len(values) != 1 {
		return errUnauthenticated
	}
	got, ok := strings.CutPrefix(values[0], bearerPrefix)
	if !ok {
		return errUnauthenticated
	}
	if subtle.ConstantTimeCompare([]byte(got), want) != 1 {
		return errUnauthenticated
	}
	return nil
}
