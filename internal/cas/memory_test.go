package cas

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/afq984/labbuild/internal/digest"
)

func TestMemoryStore(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore()
	hello := digest.OfBytes([]byte("hello"))

	missing, err := s.FindMissing(ctx, []digest.Digest{hello, digest.Empty})
	if err != nil || len(missing) != 1 || missing[0] != hello {
		t.Fatalf("FindMissing before Put = %v, %v; want [%v]", missing, err, hello)
	}
	if _, err := s.Open(ctx, hello); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open before Put: got %v, want ErrNotFound", err)
	}

	if err := s.Put(ctx, hello, strings.NewReader("hello")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	r, err := s.Open(ctx, hello)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer r.Close()
	if b, _ := io.ReadAll(r); string(b) != "hello" {
		t.Errorf("Open read %q, want %q", b, "hello")
	}
	missing, err = s.FindMissing(ctx, []digest.Digest{hello})
	if err != nil || len(missing) != 0 {
		t.Errorf("FindMissing after Put = %v, %v; want none", missing, err)
	}
}

func TestMemoryStoreRejectsMismatch(t *testing.T) {
	ctx := context.Background()
	hello := digest.OfBytes([]byte("hello"))
	for _, content := range []string{"jello", "hell", "hello!"} {
		s := NewMemoryStore()
		if err := s.Put(ctx, hello, strings.NewReader(content)); !errors.Is(err, ErrDigestMismatch) {
			t.Errorf("Put(%q) error = %v, want ErrDigestMismatch", content, err)
		}
		if missing, _ := s.FindMissing(ctx, []digest.Digest{hello}); len(missing) != 1 {
			t.Errorf("blob stored after mismatched Put(%q)", content)
		}
	}
}
