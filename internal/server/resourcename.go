package server

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/afq984/labbuild/internal/digest"
)

// Resource names are "{instance_name}/" followed by one of
//
//	blobs/{hash}/{size}                                  (read)
//	uploads/{uuid}/blobs/{hash}/{size}[/{metadata...}]   (write)
//
// and the "compressed-blobs" variants of both. The instance name is empty, so
// the leading "/" is omitted. The keywords below cannot be part of an instance
// name, which is how a non-empty instance name is recognised.
var resourceKeywords = []string{"blobs", "uploads", "compressed-blobs", "actions", "actionResults", "operations", "capabilities"}

// parseReadResourceName returns the digest of the blob that a ByteStream Read
// asks for.
func parseReadResourceName(name string) (digest.Digest, error) {
	parts, err := splitResourceName(name)
	if err != nil {
		return digest.Digest{}, err
	}
	if parts[0] == "compressed-blobs" {
		return digest.Digest{}, errCompressed(name)
	}
	if parts[0] != "blobs" || len(parts) != 3 {
		return digest.Digest{}, errBadResourceName(name, "want blobs/{hash}/{size}")
	}
	return parseBlobDigest(name, parts[1], parts[2])
}

// parseWriteResourceName returns the upload id and the digest of the blob
// that a ByteStream Write sends.
func parseWriteResourceName(name string) (uuid string, d digest.Digest, err error) {
	parts, err := splitResourceName(name)
	if err != nil {
		return "", digest.Digest{}, err
	}
	const want = "want uploads/{uuid}/blobs/{hash}/{size}"
	if parts[0] != "uploads" || len(parts) < 4 {
		return "", digest.Digest{}, errBadResourceName(name, want)
	}
	if parts[2] == "compressed-blobs" {
		return "", digest.Digest{}, errCompressed(name)
	}
	if parts[2] != "blobs" || len(parts) < 5 || parts[1] == "" {
		return "", digest.Digest{}, errBadResourceName(name, want)
	}
	d, err = parseBlobDigest(name, parts[3], parts[4])
	return parts[1], d, err
}

// splitResourceName splits name into its segments after making sure that it
// has no instance name.
func splitResourceName(name string) ([]string, error) {
	parts := strings.Split(name, "/")
	if i := slices.IndexFunc(parts, func(p string) bool { return slices.Contains(resourceKeywords, p) }); i > 0 {
		return nil, status.Errorf(codes.InvalidArgument,
			"resource name %q has instance name %q: labbuild serves a single instance, use an empty instance name",
			name, strings.Join(parts[:i], "/"))
	}
	return parts, nil
}

func parseBlobDigest(name, hash, size string) (digest.Digest, error) {
	n, err := strconv.ParseInt(size, 10, 64)
	if err != nil {
		return digest.Digest{}, errBadResourceName(name, fmt.Sprintf("invalid size %q", size))
	}
	d, err := digest.New(hash, n)
	if err != nil {
		return digest.Digest{}, errBadResourceName(name, err.Error())
	}
	return d, nil
}

func errBadResourceName(name, reason string) error {
	return status.Errorf(codes.InvalidArgument, "invalid resource name %q: %s", name, reason)
}

func errCompressed(name string) error {
	return status.Errorf(codes.InvalidArgument,
		"invalid resource name %q: compressed blobs are not supported, use blobs/", name)
}
