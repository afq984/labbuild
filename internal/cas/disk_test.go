package cas

import (
	"context"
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

func TestDiskStoreKeepsExistingBlob(t *testing.T) {
	s, dir := newTestDiskStore(t)
	ctx := t.Context()
	const content = "hello"
	d := digest.OfBytes([]byte(content))
	if err := s.Put(ctx, d, strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	path := diskBlobPath(dir, d)
	original, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, d, strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	checkSameDiskFile(t, path, original)
	checkNoDiskUploads(t, dir)

	src := filepath.Join(t.TempDir(), "output")
	if err := os.WriteFile(src, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got, err := s.PutFile(ctx, f); err != nil || got != d {
		t.Fatalf("PutFile = %v, %v, want %v", got, err, d)
	}
	checkSameDiskFile(t, path, original)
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
	checkNoDiskUploads(t, dir)
}

func TestDiskStoreWrongType(t *testing.T) {
	s, dir := newTestDiskStore(t)
	d := digest.OfBytes([]byte("hello"))
	target := filepath.Join(dir, "other-file")
	if err := os.WriteFile(target, []byte("jello"), 0o444); err != nil {
		t.Fatal(err)
	}
	path := diskBlobPath(dir, d)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	checkMissingDiskBlobs(t, s, []digest.Digest{d}, []digest.Digest{d})
	if r, err := s.Open(t.Context(), d); !errors.Is(err, ErrNotFound) {
		if r != nil {
			r.Close()
		}
		t.Fatalf("Open with a symlink at the blob path = %v, want ErrNotFound", err)
	}
	if err := s.Put(t.Context(), d, strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	checkDiskBlob(t, s, d, "hello")
	checkNoDiskUploads(t, dir)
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
	dst := filepath.Join(t.TempDir(), "empty")
	if err := s.Clone(ctx, digest.Empty, dst, true); err != nil {
		t.Fatal(err)
	}
	checkFileMode(t, dst, 0o555)
	if b, err := os.ReadFile(dst); err != nil || len(b) != 0 {
		t.Fatalf("empty clone = %q, %v, want empty file", b, err)
	}
}

func TestDiskStorePutFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"reflink", minPutFileReflinkSize},
		{"copy", minPutFileReflinkSize - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := newTestDiskStore(t)
			f, err := os.Create(filepath.Join(dir, "output"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			content := strings.Repeat("h", tc.size)
			if _, err := f.WriteString(content); err != nil {
				t.Fatal(err)
			}
			want := digest.OfBytes([]byte(content))

			var reflinkErr error
			got, err := s.putFile(t.Context(), f, func(dst, src *os.File) error {
				if tc.name == "copy" {
					return errors.ErrUnsupported
				}
				reflinkErr = reflink(dst, src)
				if reflinkErr != nil {
					return reflinkErr
				}
				// Change the source before hashing starts to check that the
				// digest describes the clone.
				_, err := src.WriteAt([]byte("X"), 0)
				return err
			})
			if err != nil || got != want {
				t.Fatalf("putFile = %v, %v, want %v", got, err, want)
			}
			if errors.Is(reflinkErr, errors.ErrUnsupported) {
				t.Skip("temporary filesystem does not support reflinks")
			}
			if offset, err := f.Seek(0, io.SeekCurrent); err != nil || offset != int64(len(content)) {
				t.Fatalf("source offset = %d, %v, want %d", offset, err, len(content))
			}
			if _, err := f.WriteAt([]byte("Y"), 0); err != nil {
				t.Fatal(err)
			}
			checkDiskBlob(t, s, got, content)
			checkNoDiskUploads(t, dir)

			if _, err := f.WriteAt([]byte(content[:1]), 0); err != nil {
				t.Fatal(err)
			}
			if got, err := s.PutFile(t.Context(), f); err != nil || got != want {
				t.Fatalf("PutFile for existing blob = %v, %v, want %v", got, err, want)
			}
			checkDiskBlob(t, s, want, content)
			checkFileMode(t, diskBlobPath(dir, want), 0o444)
			checkNoDiskUploads(t, dir)
		})
	}
}

func TestDiskStorePutFileEmpty(t *testing.T) {
	s, dir := newTestDiskStore(t)
	f, err := os.Create(filepath.Join(dir, "empty"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if d, err := s.PutFile(t.Context(), f); err != nil || d != digest.Empty {
		t.Fatalf("PutFile = %v, %v, want %v", d, err, digest.Empty)
	}
	if _, err := os.Stat(diskBlobPath(dir, digest.Empty)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("stat empty blob = %v, want ErrNotExist", err)
	}
	checkNoDiskUploads(t, dir)
}

func TestDiskStorePutFileCanceled(t *testing.T) {
	s, dir := newTestDiskStore(t)
	f, err := os.Create(filepath.Join(dir, "output"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const content = "hello"
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err = s.putFile(ctx, f, func(_, _ *os.File) error {
		cancel()
		return errors.ErrUnsupported
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("putFile = %v, want context.Canceled", err)
	}
	d := digest.OfBytes([]byte(content))
	checkMissingDiskBlobs(t, s, []digest.Digest{d}, []digest.Digest{d})
	checkNoDiskUploads(t, dir)
}

func TestDiskStoreClone(t *testing.T) {
	s, _ := newTestDiskStore(t)
	d := digest.OfBytes([]byte("hello"))
	dst := filepath.Join(t.TempDir(), "input")
	ctx := t.Context()
	if err := s.Clone(ctx, d, dst, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Clone missing blob = %v, want ErrNotFound", err)
	}
	if err := s.Put(ctx, d, strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	if err := s.Clone(ctx, d, dst, true); err != nil {
		t.Fatal(err)
	}
	if err := s.Clone(ctx, d, dst, false); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("Clone over existing file = %v, want ErrExist", err)
	}
	checkIndependentClone(t, s, d, dst, 0o555, "hello")
}

func TestDiskStoreCloneFallback(t *testing.T) {
	s, _ := newTestDiskStore(t)
	ctx := t.Context()
	d := digest.OfBytes([]byte("hello"))
	if err := s.Put(ctx, d, strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "input")
	if err := s.clone(ctx, d, dst, false, func(_, _ *os.File) error {
		return errors.ErrUnsupported
	}); err != nil {
		t.Fatal(err)
	}
	checkIndependentClone(t, s, d, dst, 0o444, "hello")
}

func TestDiskStoreCloneReflink(t *testing.T) {
	s, dir := newTestDiskStore(t)
	ctx := t.Context()
	content := strings.Repeat("hello", 4096)
	d := digest.OfBytes([]byte(content))
	if err := s.Put(ctx, d, strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "input")
	attempted := false
	var reflinkErr error
	if err := s.clone(ctx, d, dst, false, func(dst, src *os.File) error {
		attempted = true
		reflinkErr = reflink(dst, src)
		return reflinkErr
	}); err != nil {
		t.Fatal(err)
	}
	if !attempted {
		t.Fatal("Clone did not attempt a reflink")
	}
	if errors.Is(reflinkErr, errors.ErrUnsupported) {
		t.Skip("temporary filesystem does not support reflinks")
	}
	checkIndependentClone(t, s, d, dst, 0o444, content)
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

func checkSameDiskFile(t *testing.T, path string, original fs.FileInfo) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(info, original) {
		t.Fatalf("file at %q was replaced", path)
	}
}

func checkIndependentClone(t *testing.T, s *DiskStore, d digest.Digest, dst string, mode fs.FileMode, content string) {
	t.Helper()
	checkFileMode(t, dst, mode)
	if b, err := os.ReadFile(dst); err != nil || string(b) != content {
		t.Fatalf("read clone: got %d bytes, err %v, want %d matching bytes", len(b), err, len(content))
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(dst, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.WriteString("X")
	if err := errors.Join(writeErr, f.Close()); err != nil {
		t.Fatal(err)
	}
	checkDiskBlob(t, s, d, content)
	checkFileMode(t, s.blobPath(d), 0o444)
}
