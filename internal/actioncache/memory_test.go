package actioncache

import (
	"errors"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/afq984/labbuild/internal/digest"
	"github.com/afq984/labbuild/internal/environment"
)

func TestMemoryStoreGetMissing(t *testing.T) {
	s := NewMemoryStore()
	_, err := s.Get(t.Context(), digest.OfBytes([]byte("action")))
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() error = %v, want ErrNotFound", err)
	}
}

func TestMemoryStorePutGet(t *testing.T) {
	s := NewMemoryStore()
	d := digest.OfBytes([]byte("action"))
	env := environment.Environment{Name: "host", Fingerprint: "fp"}
	if err := s.Put(t.Context(), d, &Entry{Result: &repb.ActionResult{ExitCode: 3}, Environment: env}); err != nil {
		t.Fatal(err)
	}
	e, err := s.Get(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.Result.GetExitCode(); got != 3 {
		t.Errorf("exit code = %d, want 3", got)
	}
	if e.Environment != env {
		t.Errorf("environment = %+v, want %+v", e.Environment, env)
	}
}

func TestMemoryStoreIsolatesEntries(t *testing.T) {
	s := NewMemoryStore()
	d := digest.OfBytes([]byte("action"))
	in := &Entry{Result: &repb.ActionResult{ExitCode: 1}}
	if err := s.Put(t.Context(), d, in); err != nil {
		t.Fatal(err)
	}
	in.Result.ExitCode = 2 // must not affect the store

	first, _ := s.Get(t.Context(), d)
	first.Result.ExitCode = 3 // must not affect the store either

	second, err := s.Get(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	if got := second.Result.GetExitCode(); got != 1 {
		t.Errorf("exit code = %d, want 1", got)
	}
}
