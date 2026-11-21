package actioncache

import (
	"context"
	"fmt"
	"sync"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/protobuf/proto"

	"github.com/afq984/labbuild/internal/digest"
)

// MemoryStore is a Store that keeps entries in memory. It is meant for tests.
type MemoryStore struct {
	mu      sync.Mutex
	entries map[digest.Digest]*Entry
}

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{entries: make(map[digest.Digest]*Entry)}
}

func (s *MemoryStore) Get(ctx context.Context, d digest.Digest) (*Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[d]
	if !ok {
		return nil, fmt.Errorf("%v: %w", d, ErrNotFound)
	}
	return clone(e), nil
}

func (s *MemoryStore) Put(ctx context.Context, d digest.Digest, e *Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[d] = clone(e)
	return nil
}

// clone copies e so that callers cannot change what the store holds.
func clone(e *Entry) *Entry {
	return &Entry{
		Result:      proto.Clone(e.Result).(*repb.ActionResult),
		Environment: e.Environment,
	}
}
