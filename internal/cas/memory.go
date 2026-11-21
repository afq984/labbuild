package cas

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"

	"github.com/afq984/labbuild/internal/digest"
)

// MemoryStore is a Store that keeps blobs in memory. It is meant for tests.
type MemoryStore struct {
	mu    sync.Mutex
	blobs map[digest.Digest][]byte
}

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{blobs: make(map[digest.Digest][]byte)}
}

func (s *MemoryStore) FindMissing(ctx context.Context, ds []digest.Digest) ([]digest.Digest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var missing []digest.Digest
	for _, d := range ds {
		if _, ok := s.blobs[d]; !ok && d != digest.Empty {
			missing = append(missing, d)
		}
	}
	return missing, nil
}

func (s *MemoryStore) Open(ctx context.Context, d digest.Digest) (io.ReadSeekCloser, error) {
	if d == digest.Empty {
		return nopCloser{bytes.NewReader(nil)}, nil
	}
	s.mu.Lock()
	b, ok := s.blobs[d]
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%v: %w", d, ErrNotFound)
	}
	return nopCloser{bytes.NewReader(b)}, nil
}

func (s *MemoryStore) Put(ctx context.Context, d digest.Digest, r io.Reader) error {
	// Read one byte more than expected so that oversized content is detected.
	b, err := io.ReadAll(io.LimitReader(r, d.Size()+1))
	if err != nil {
		return err
	}
	if got := digest.OfBytes(b); got != d {
		return fmt.Errorf("got %v, want %v: %w", got, d, ErrDigestMismatch)
	}
	s.mu.Lock()
	s.blobs[d] = b
	s.mu.Unlock()
	return nil
}

type nopCloser struct{ io.ReadSeeker }

func (nopCloser) Close() error { return nil }
