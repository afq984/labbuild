package auth

import (
	"context"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestLoadToken(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		mode    fs.FileMode
		want    string
		wantErr bool
	}{
		{name: "valid 0600", content: "secret-token\n", mode: 0o600, want: "secret-token"},
		{name: "valid 0400 with whitespace", content: "  \tsecret-token \r\n", mode: 0o400, want: "secret-token"},
		{name: "empty file", content: "", mode: 0o600, wantErr: true},
		{name: "whitespace only", content: " \n\t ", mode: 0o600, wantErr: true},
		{name: "group readable", content: "secret", mode: 0o640, wantErr: true},
		{name: "world readable", content: "secret", mode: 0o604, wantErr: true},
		{name: "group and world readable", content: "secret", mode: 0o644, wantErr: true},
		{name: "group writable", content: "secret", mode: 0o620, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			// Chmod explicitly so umask does not mask away group/other bits.
			if err := os.Chmod(path, tc.mode); err != nil {
				t.Fatal(err)
			}
			got, err := LoadToken(path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("LoadToken() = %q, nil; want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadToken() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("LoadToken() = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("missing file", func(t *testing.T) {
		if _, err := LoadToken(filepath.Join(t.TempDir(), "missing")); err == nil {
			t.Fatal("LoadToken() succeeded on missing file, want error")
		}
	})
}

func TestInterceptors(t *testing.T) {
	const secret = "s3cr3t-token"

	env := newTestEnv(t, secret)
	cases := []struct {
		name    string
		headers []string
		wantOK  bool
	}{
		{name: "no header"},
		{name: "wrong scheme Basic", headers: []string{"Basic " + secret}},
		{name: "wrong scheme lowercase", headers: []string{"bearer " + secret}},
		{name: "no scheme", headers: []string{secret}},
		{name: "wrong token", headers: []string{"Bearer wrong"}},
		{name: "close token", headers: []string{"Bearer " + secret + "x"}},
		{name: "empty bearer token", headers: []string{"Bearer "}},
		{name: "multiple headers", headers: []string{"Bearer " + secret, "Bearer other"}},
		{name: "right token", headers: []string{"Bearer " + secret}, wantOK: true},
	}

	var rejectedMsgs []string

	for _, tc := range cases {
		t.Run("unary/"+tc.name, func(t *testing.T) {
			before := env.unaryCalls.Load()
			ctx := withAuthHeaders(t.Context(), tc.headers)
			_, err := env.capabilities.GetCapabilities(ctx, &repb.GetCapabilitiesRequest{})
			if tc.wantOK {
				if err != nil {
					t.Fatalf("GetCapabilities() error = %v, want nil", err)
				}
				if env.unaryCalls.Load() != before+1 {
					t.Fatal("unary handler was not called")
				}
				return
			}
			if got := status.Code(err); got != codes.Unauthenticated {
				t.Fatalf("GetCapabilities() error = %v (code %v), want Unauthenticated", err, got)
			}
			if env.unaryCalls.Load() != before {
				t.Fatal("unary handler was called for unauthenticated request")
			}
			rejectedMsgs = append(rejectedMsgs, status.Convert(err).Message())
		})

		t.Run("stream/"+tc.name, func(t *testing.T) {
			before := env.streamCalls.Load()
			ctx := withAuthHeaders(t.Context(), tc.headers)
			stream, err := env.byteStream.Read(ctx, &bytestream.ReadRequest{})
			if err == nil {
				_, err = stream.Recv()
			}
			if tc.wantOK {
				if err != nil && err != io.EOF {
					t.Fatalf("Read() error = %v, want nil or EOF", err)
				}
				if env.streamCalls.Load() != before+1 {
					t.Fatal("stream handler was not called")
				}
				return
			}
			if got := status.Code(err); got != codes.Unauthenticated {
				t.Fatalf("Read() error = %v (code %v), want Unauthenticated", err, got)
			}
			if env.streamCalls.Load() != before {
				t.Fatal("stream handler was called for unauthenticated request")
			}
			rejectedMsgs = append(rejectedMsgs, status.Convert(err).Message())
		})
	}

	// Rejections must not reveal whether a token was missing, malformed, or close.
	for i := 1; i < len(rejectedMsgs); i++ {
		if rejectedMsgs[i] != rejectedMsgs[0] {
			t.Fatalf("unauthenticated error message differed: %q vs %q", rejectedMsgs[i], rejectedMsgs[0])
		}
	}
}

func TestEmptyConfiguredTokenRejectsAll(t *testing.T) {
	env := newTestEnv(t, "")
	ctx := withAuthHeaders(t.Context(), []string{"Bearer "})
	if _, err := env.capabilities.GetCapabilities(ctx, &repb.GetCapabilitiesRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("GetCapabilities() error = %v, want Unauthenticated", err)
	}
}

type testEnv struct {
	capabilities repb.CapabilitiesClient
	byteStream   bytestream.ByteStreamClient
	unaryCalls   atomic.Int64
	streamCalls  atomic.Int64
}

func newTestEnv(t *testing.T, token string) *testEnv {
	t.Helper()
	env := &testEnv{}

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(
		grpc.UnaryInterceptor(UnaryInterceptor(token)),
		grpc.StreamInterceptor(StreamInterceptor(token)),
	)
	repb.RegisterCapabilitiesServer(srv, &stubCapabilities{calls: &env.unaryCalls})
	bytestream.RegisterByteStreamServer(srv, &stubByteStream{calls: &env.streamCalls})
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	env.capabilities = repb.NewCapabilitiesClient(conn)
	env.byteStream = bytestream.NewByteStreamClient(conn)
	return env
}

func withAuthHeaders(ctx context.Context, values []string) context.Context {
	if len(values) == 0 {
		return ctx
	}
	md := metadata.MD{"authorization": values}
	return metadata.NewOutgoingContext(ctx, md)
}

type stubCapabilities struct {
	repb.UnimplementedCapabilitiesServer
	calls *atomic.Int64
}

func (s *stubCapabilities) GetCapabilities(context.Context, *repb.GetCapabilitiesRequest) (*repb.ServerCapabilities, error) {
	s.calls.Add(1)
	return &repb.ServerCapabilities{}, nil
}

type stubByteStream struct {
	bytestream.UnimplementedByteStreamServer
	calls *atomic.Int64
}

func (s *stubByteStream) Read(_ *bytestream.ReadRequest, stream bytestream.ByteStream_ReadServer) error {
	s.calls.Add(1)
	return stream.Send(&bytestream.ReadResponse{Data: []byte("ok")})
}
