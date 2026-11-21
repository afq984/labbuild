// Package actioncache defines the action cache: the record of which result
// executing an action produced, keyed by the digest of the action.
//
// Only the executor writes to the action cache (rule 1 in
// docs/design/cache-integrity.md). Clients can only read it, through the
// server package.
package actioncache

import (
	"context"
	"errors"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/afq984/labbuild/internal/digest"
)

// ErrNotFound reports that the cache has no entry for an action.
var ErrNotFound = errors.New("action result not found")

// Entry is what the cache records about one executed action.
type Entry struct {
	// Result is the result of executing the action.
	Result *repb.ActionResult
}

// Store holds entries keyed by action digest. Implementations are safe for
// concurrent use.
//
// A Store does not know about the CAS: an entry may reference blobs that are
// no longer there. Readers must check that (rule 6).
type Store interface {
	// Get returns the entry for the action with digest d, or ErrNotFound.
	Get(ctx context.Context, d digest.Digest) (*Entry, error)

	// Put records e as the entry for the action with digest d, replacing any
	// previous entry.
	Put(ctx context.Context, d digest.Digest, e *Entry) error
}
