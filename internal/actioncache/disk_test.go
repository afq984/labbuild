package actioncache

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/afq984/labbuild/internal/digest"
	"github.com/afq984/labbuild/internal/environment"
)

func TestDiskStoreGetMissing(t *testing.T) {
	s, _ := newTestDiskStore(t)
	_, err := s.Get(t.Context(), digest.OfBytes([]byte("action")))
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() error = %v, want ErrNotFound", err)
	}
}

func TestDiskStorePutGetAndPersist(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, "tmp")
	if err := os.Mkdir(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "abandoned"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := NewDiskStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	checkNoTempFiles(t, dir)

	d := digest.OfBytes([]byte("action"))
	want := &Entry{
		Result: &repb.ActionResult{
			ExitCode: 3,
			OutputFiles: []*repb.OutputFile{
				{Path: "out.txt", Digest: digest.OfBytes([]byte("hello")).Proto()},
			},
		},
		Environment: environment.Environment{Name: "rootfs", Fingerprint: "sha256:abc"},
	}
	if err := s.Put(t.Context(), d, want); err != nil {
		t.Fatal(err)
	}
	checkNoTempFiles(t, dir)

	path := filepath.Join(dir, d.Hash()[:2], d.Hash())
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stat entry at %q: %v", path, err)
	}

	// Reopen the store on the same directory to verify persistence.
	s, err = NewDiskStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	if got.Environment != want.Environment {
		t.Errorf("environment = %+v, want %+v", got.Environment, want.Environment)
	}
	if got.Result.GetExitCode() != 3 {
		t.Errorf("exit code = %d, want 3", got.Result.GetExitCode())
	}
	if len(got.Result.GetOutputFiles()) != 1 || got.Result.GetOutputFiles()[0].GetPath() != "out.txt" {
		t.Errorf("output files = %v, want [out.txt]", got.Result.GetOutputFiles())
	}
}

func TestDiskStoreReplace(t *testing.T) {
	s, _ := newTestDiskStore(t)
	d := digest.OfBytes([]byte("action"))
	if err := s.Put(t.Context(), d, &Entry{Result: &repb.ActionResult{ExitCode: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(t.Context(), d, &Entry{Result: &repb.ActionResult{ExitCode: 2}}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	if got.Result.GetExitCode() != 2 {
		t.Errorf("exit code = %d, want 2", got.Result.GetExitCode())
	}
}

func TestDiskStoreIsolatesEntries(t *testing.T) {
	s, _ := newTestDiskStore(t)
	d := digest.OfBytes([]byte("action"))
	in := &Entry{Result: &repb.ActionResult{ExitCode: 1}}
	if err := s.Put(t.Context(), d, in); err != nil {
		t.Fatal(err)
	}
	in.Result.ExitCode = 2 // must not affect the store

	first, err := s.Get(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	first.Result.ExitCode = 3 // must not affect the store either

	second, err := s.Get(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	if got := second.Result.GetExitCode(); got != 1 {
		t.Errorf("exit code = %d, want 1", got)
	}
}

func TestDiskStoreCorruptEntry(t *testing.T) {
	s, dir := newTestDiskStore(t)
	d := digest.OfBytes([]byte("corrupt"))
	path := filepath.Join(dir, d.Hash()[:2], d.Hash())
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"not JSON":                 "\xff\xff\xff",
		"result is not a protobuf": `{"result": "/////w=="}`, // base64 of 0xff bytes
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := s.Get(t.Context(), d)
			if err == nil {
				t.Fatal("Get() succeeded on corrupt entry, want error")
			}
			if errors.Is(err, ErrNotFound) {
				t.Fatalf("Get() error = %v, must not be ErrNotFound", err)
			}
		})
	}
}

func TestDiskStoreFileFormat(t *testing.T) {
	s, dir := newTestDiskStore(t)
	d := digest.OfBytes([]byte("action"))
	e := &Entry{
		Result:      &repb.ActionResult{ExitCode: 0},
		Environment: environment.Environment{Name: "host", Fingerprint: "fp"},
	}
	if err := s.Put(t.Context(), d, e); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, d.Hash()[:2], d.Hash()))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Name        string `json:"environment_name"`
		Fingerprint string `json:"environment_fingerprint"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("entry file is not JSON: %v", err)
	}
	if got.Name != "host" || got.Fingerprint != "fp" {
		t.Errorf("environment in file = %q, %q; want host, fp", got.Name, got.Fingerprint)
	}
}

func TestDiskStoreConcurrentPuts(t *testing.T) {
	s, dir := newTestDiskStore(t)
	ctx := t.Context()
	d := digest.OfBytes([]byte("concurrent"))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 16 {
		wg.Go(func() {
			<-start
			if err := s.Put(ctx, d, &Entry{Result: &repb.ActionResult{ExitCode: int32(i)}}); err != nil {
				t.Errorf("concurrent Put: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if _, err := s.Get(ctx, d); err != nil {
		t.Fatal(err)
	}
	checkNoTempFiles(t, dir)
}

func TestDiskStoreCancelledContext(t *testing.T) {
	s, _ := newTestDiskStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	d := digest.OfBytes([]byte("action"))
	if err := s.Put(ctx, d, &Entry{Result: &repb.ActionResult{}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put() error = %v, want context.Canceled", err)
	}
	if _, err := s.Get(ctx, d); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get() error = %v, want context.Canceled", err)
	}
}

func newTestDiskStore(t *testing.T) (*DiskStore, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := NewDiskStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func checkNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "tmp"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("temporary directory = %v, %v, want no entries", entries, err)
	}
}
