package server

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	"github.com/afq984/labbuild/internal/digest"
)

func TestParseReadResourceName(t *testing.T) {
	d := digest.OfBytes([]byte("blob"))
	for _, prefix := range []string{"blobs/", "compressed-blobs/zstd/"} {
		got, compressed, err := parseReadResourceName(prefix + d.String())
		if err != nil {
			t.Fatal(err)
		}
		if got != d || compressed != (prefix != "blobs/") {
			t.Errorf("parsed %q as digest %v, compressed %v", prefix+d.String(), got, compressed)
		}
	}
}

func TestParseReadResourceNameErrors(t *testing.T) {
	hash := digest.OfBytes([]byte("blob")).Hash()
	tests := map[string]string{
		"empty":              "",
		"no digest":          "blobs",
		"no size":            "blobs/" + hash,
		"bad size":           "blobs/" + hash + "/x",
		"negative size":      "blobs/" + hash + "/-1",
		"short hash":         "blobs/abc/3",
		"trailing segment":   "blobs/" + hash + "/3/extra",
		"upload name":        "uploads/u/blobs/" + hash + "/3",
		"instance name":      "main/blobs/" + hash + "/3",
		"nested instance":    "a/b/blobs/" + hash + "/3",
		"unknown compressor": "compressed-blobs/gzip/" + hash + "/3",
		"compressed in dir":  "main/compressed-blobs/zstd/" + hash + "/3",
	}
	for name, resource := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, err := parseReadResourceName(resource)
			wantCode(t, err, codes.InvalidArgument)
		})
	}
}

func TestParseWriteResourceName(t *testing.T) {
	d := digest.OfBytes([]byte("blob"))
	for _, prefix := range []string{"blobs/", "compressed-blobs/zstd/"} {
		for _, suffix := range []string{"", "/metadata", "/a/b"} {
			name := "uploads/u-1/" + prefix + d.String() + suffix
			uuid, got, compressed, err := parseWriteResourceName(name)
			if err != nil {
				t.Fatal(err)
			}
			if uuid != "u-1" || got != d || compressed != (prefix != "blobs/") {
				t.Errorf("parsed %q as UUID %q, digest %v, compressed %v", name, uuid, got, compressed)
			}
		}
	}
}

func TestParseWriteResourceNameErrors(t *testing.T) {
	hash := digest.OfBytes([]byte("blob")).Hash()
	tests := map[string]string{
		"empty":                   "",
		"read name":               "blobs/" + hash + "/3",
		"no uuid":                 "uploads//blobs/" + hash + "/3",
		"no digest":               "uploads/u/blobs",
		"no size":                 "uploads/u/blobs/" + hash,
		"bad hash":                "uploads/u/blobs/" + strings.Repeat("g", 64) + "/3",
		"not blobs":               "uploads/u/other/" + hash + "/3",
		"instance name":           "main/uploads/u/blobs/" + hash + "/3",
		"unknown compressor":      "uploads/u/compressed-blobs/gzip/" + hash + "/3",
		"missing compressed size": "uploads/u/compressed-blobs/zstd/" + hash,
	}
	for name, resource := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, _, err := parseWriteResourceName(resource)
			wantCode(t, err, codes.InvalidArgument)
		})
	}
}
