// Package cas defines the content-addressable storage (CAS): blobs keyed by
// the digest of their content.
//
// Every Store verifies content against its digest before making a blob
// visible (rule 2 in docs/design/cache-integrity.md), so a blob read from a
// Store always matches its digest.
package cas

import (
	"context"
	"errors"
	"io"

	"github.com/afq984/labbuild/internal/digest"
)

var (
	// ErrNotFound reports that a blob is not in the store.
	ErrNotFound = errors.New("blob not found")

	// ErrDigestMismatch reports that content does not match its claimed
	// digest.
	ErrDigestMismatch = errors.New("content does not match digest")
)

// Store holds blobs keyed by digest. Implementations are safe for concurrent
// use.
//
// The empty blob is always present, whether or not it was ever stored.
type Store interface {
	// FindMissing returns the digests in ds whose blobs are not in the store.
	FindMissing(ctx context.Context, ds []digest.Digest) ([]digest.Digest, error)

	// Open returns a reader for the blob with digest d, or ErrNotFound. The
	// reader supports seeking so that callers can start at an offset.
	Open(ctx context.Context, d digest.Digest) (io.ReadSeekCloser, error)

	// Put stores the blob with digest d, reading its content from r. If r
	// does not yield exactly d.Size() bytes with SHA-256 hash d.Hash(), Put
	// stores nothing and returns an error wrapping ErrDigestMismatch.
	// Storing a blob that is already present succeeds.
	Put(ctx context.Context, d digest.Digest, r io.Reader) error
}
