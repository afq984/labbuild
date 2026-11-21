package cas

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/afq984/labbuild/internal/digest"
)

func TestDiskStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, "tmp")
	if err := os.Mkdir(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "abandoned"), []byte("partial upload"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := NewDiskStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	checkNoDiskUploads(t, dir)
	ctx := t.Context()
	d := digest.OfBytes([]byte("hello"))
	checkMissingDiskBlobs(t, s, []digest.Digest{d}, []digest.Digest{d})
	if r, err := s.Open(ctx, d); !errors.Is(err, ErrNotFound) {
		if r != nil {
			r.Close()
		}
		t.Fatalf("Open before Put = %v, want ErrNotFound", err)
	}
	if err := s.Put(ctx, d, strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	checkNoDiskUploads(t, dir)
	checkFileMode(t, diskBlobPath(dir, d), 0o444)

	s, err = NewDiskStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	checkMissingDiskBlobs(t, s, []digest.Digest{d}, nil)
	r, err := s.Open(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Seek(2, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(r); err != nil || string(b) != "llo" {
		t.Fatalf("read after seeking = %q, %v, want llo", b, err)
	}
}

func TestDiskStoreRejectsMismatch(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"wrong content", "jello"},
		{"too short", "hell"},
		{"too long", "hello!"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := newTestDiskStore(t)
			d := digest.OfBytes([]byte("hello"))
			if err := s.Put(t.Context(), d, strings.NewReader(tc.content)); !errors.Is(err, ErrDigestMismatch) {
				t.Fatalf("Put = %v, want ErrDigestMismatch", err)
			}
			checkMissingDiskBlobs(t, s, []digest.Digest{d}, []digest.Digest{d})
			if _, err := os.Stat(diskBlobPath(dir, d)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("stat blob = %v, want ErrNotExist", err)
			}
			checkNoDiskUploads(t, dir)
		})
	}
}

func TestDiskStoreConcurrentPuts(t *testing.T) {
	s, dir := newTestDiskStore(t)
	ctx := t.Context()
	content := strings.Repeat("hello", 4096)
	d := digest.OfBytes([]byte(content))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 16 {
		wg.Go(func() {
			<-start
			if err := s.Put(ctx, d, strings.NewReader(content)); err != nil {
				t.Errorf("concurrent Put: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	checkDiskBlob(t, s, d, content)
	checkNoDiskUploads(t, dir)
}

func TestDiskStoreWrongSize(t *testing.T) {
	s, dir := newTestDiskStore(t)
	d := digest.OfBytes([]byte("hello"))
	path := diskBlobPath(dir, d)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("hell"), 0o444); err != nil {
		t.Fatal(err)
	}
	checkMissingDiskBlobs(t, s, []digest.Digest{d}, []digest.Digest{d})
	if r, err := s.Open(t.Context(), d); !errors.Is(err, ErrNotFound) {
		if r != nil {
			r.Close()
		}
		t.Fatalf("Open with wrong size = %v, want ErrNotFound", err)
	}
	if err := s.Put(t.Context(), d, strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	checkDiskBlob(t, s, d, "hello")
}

func TestDiskStoreEmpty(t *testing.T) {
	s, dir := newTestDiskStore(t)
	ctx := t.Context()
	checkMissingDiskBlobs(t, s, []digest.Digest{digest.Empty}, nil)
	checkDiskBlob(t, s, digest.Empty, "")
	if err := s.Put(ctx, digest.Empty, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, digest.Empty, strings.NewReader("x")); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("Put nonempty data for empty blob = %v, want ErrDigestMismatch", err)
	}
	if _, err := os.Stat(diskBlobPath(dir, digest.Empty)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat empty blob = %v, want ErrNotExist", err)
	}
	checkNoDiskUploads(t, dir)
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

func diskBlobPath(dir string, d digest.Digest) string {
	return filepath.Join(dir, "blobs", "sha256", d.Hash()[:2], d.Hash())
}

func checkMissingDiskBlobs(t *testing.T, s *DiskStore, ds, want []digest.Digest) {
	t.Helper()
	if missing, err := s.FindMissing(t.Context(), ds); err != nil || !slices.Equal(missing, want) {
		t.Fatalf("FindMissing = %v, %v, want %v", missing, err, want)
	}
}

func checkDiskBlob(t *testing.T, s *DiskStore, d digest.Digest, want string) {
	t.Helper()
	r, err := s.Open(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if b, err := io.ReadAll(r); err != nil || string(b) != want {
		t.Fatalf("read blob %v: got %d bytes, err %v, want %d matching bytes", d, len(b), err, len(want))
	}
}

func checkNoDiskUploads(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "tmp"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("temporary directory = %v, %v, want no entries", entries, err)
	}
}

func checkFileMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != want {
		t.Fatalf("mode of %q = %v, want %v", path, info.Mode(), want)
	}
}
