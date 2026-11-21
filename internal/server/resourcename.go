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
//	blobs/{hash}/{size}                                                      (read)
//	compressed-blobs/zstd/{hash}/{size}                                      (read)
//	uploads/{uuid}/blobs/{hash}/{size}[/{metadata...}]                        (write)
//	uploads/{uuid}/compressed-blobs/zstd/{hash}/{size}[/{metadata...}]        (write)
//
// The instance name is empty, so the leading "/" is omitted. The keywords
// below cannot be part of an instance name, which is how a non-empty instance
// name is recognised.
var resourceKeywords = []string{"blobs", "uploads", "compressed-blobs", "actions", "actionResults", "operations", "capabilities"}

// parseReadResourceName returns the blob digest and whether the client wants zstd.
func parseReadResourceName(name string) (digest.Digest, bool, error) {
	parts, err := splitResourceName(name)
	if err != nil {
		return digest.Digest{}, false, err
	}
	compressed := parts[0] == "compressed-blobs"
	switch {
	case compressed && len(parts) == 4:
		if parts[1] != "zstd" {
			return digest.Digest{}, false, errUnsupportedCompressor(name)
		}
	case parts[0] == "blobs" && len(parts) == 3:
	default:
		return digest.Digest{}, false, errBadResourceName(name, "want blobs/{hash}/{size} or compressed-blobs/zstd/{hash}/{size}")
	}
	d, err := parseBlobDigest(name, parts[len(parts)-2], parts[len(parts)-1])
	return d, compressed, err
}

// parseWriteResourceName returns the upload ID, blob digest and whether the
// client sends zstd.
func parseWriteResourceName(name string) (uuid string, d digest.Digest, compressed bool, err error) {
	parts, err := splitResourceName(name)
	if err != nil {
		return "", digest.Digest{}, false, err
	}
	const want = "want uploads/{uuid}/blobs/{hash}/{size} or uploads/{uuid}/compressed-blobs/zstd/{hash}/{size}"
	if parts[0] != "uploads" || len(parts) < 5 || parts[1] == "" {
		return "", digest.Digest{}, false, errBadResourceName(name, want)
	}
	parts, uuid = parts[2:], parts[1]
	switch parts[0] {
	case "compressed-blobs":
		if parts[1] != "zstd" {
			return "", digest.Digest{}, false, errUnsupportedCompressor(name)
		}
		if len(parts) < 4 {
			return "", digest.Digest{}, false, errBadResourceName(name, want)
		}
		compressed = true
		parts = parts[1:]
	case "blobs":
	default:
		return "", digest.Digest{}, false, errBadResourceName(name, want)
	}
	d, err = parseBlobDigest(name, parts[1], parts[2])
	return uuid, d, compressed, err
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

func errUnsupportedCompressor(name string) error {
	return errBadResourceName(name, "only zstd compression is supported")
}
