package server

import (
	"context"
	"errors"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/afq984/labbuild/internal/actioncache"
	"github.com/afq984/labbuild/internal/cas"
	"github.com/afq984/labbuild/internal/digest"
)

// checkInstanceName rejects every instance name: labbuild has one instance,
// which is addressed by the empty name.
func checkInstanceName(name string) error {
	if name != "" {
		return status.Errorf(codes.InvalidArgument,
			"instance_name %q is not supported: labbuild serves a single instance, use an empty instance_name", name)
	}
	return nil
}

// checkDigestFunction accepts SHA-256, which is also what UNKNOWN means.
func checkDigestFunction(f repb.DigestFunction_Value) error {
	switch f {
	case repb.DigestFunction_UNKNOWN, repb.DigestFunction_SHA256:
		return nil
	}
	return status.Errorf(codes.InvalidArgument, "digest_function %v is not supported: only SHA256 is", f)
}

// checkRequest validates the fields shared by most requests.
func checkRequest(instanceName string, f repb.DigestFunction_Value) error {
	if err := checkInstanceName(instanceName); err != nil {
		return err
	}
	return checkDigestFunction(f)
}

// parseDigest converts a digest received from a client.
func parseDigest(p *repb.Digest) (digest.Digest, error) {
	d, err := digest.FromProto(p)
	if err != nil {
		return digest.Digest{}, status.Error(codes.InvalidArgument, err.Error())
	}
	return d, nil
}

// storeError converts an error from a store into a gRPC status error.
func storeError(err error) error {
	switch {
	case errors.Is(err, cas.ErrNotFound), errors.Is(err, actioncache.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, cas.ErrDigestMismatch):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, context.Canceled):
		return status.FromContextError(err).Err()
	case errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	}
	return status.Error(codes.Internal, err.Error())
}

// storeErrorOrNil is storeError that also accepts nil.
func storeErrorOrNil(err error) error {
	if err == nil {
		return nil
	}
	return storeError(err)
}

// statusProto converts err, nil or a gRPC status error, into the status of
// one entry of a batch response.
func statusProto(err error) *rpcstatus.Status {
	return status.Convert(err).Proto()
}
