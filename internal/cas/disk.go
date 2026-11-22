package cas

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/afq984/labbuild/internal/digest"
)

// DiskStore is a Store that keeps immutable blob files on the local filesystem.
type DiskStore struct {
	blobs    string
	unsynced string
	tmp      string

	// Serialize staging repairs and coordinate publication with removal of
	// staged names. Readers use the order in blobPaths and need no lock.
	publishMu sync.Mutex
	flushMu   sync.Mutex
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

var _ Store = (*DiskStore)(nil)

// NewDiskStore removes abandoned uploads, recovers staged blobs and starts the
// background flusher. A nil logger uses slog.Default.
// Open the directory once at startup, before starting any uploads to it.
func NewDiskStore(dir string, logger *slog.Logger) (*DiskStore, error) {
	if logger == nil {
		logger = slog.Default()
	}
	s := &DiskStore{
		blobs:    filepath.Join(dir, "blobs", "sha256"),
		unsynced: filepath.Join(dir, "unsynced", "sha256"),
		tmp:      filepath.Join(dir, "tmp"),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	for _, path := range []string{s.blobs, s.unsynced, s.tmp} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			return nil, fmt.Errorf("create CAS directory: %w", err)
		}
	}
	entries, err := os.ReadDir(s.tmp)
	if err != nil {
		return nil, fmt.Errorf("list CAS temporary files: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if err := os.Remove(filepath.Join(s.tmp, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("remove abandoned CAS upload: %w", err)
		}
	}
	kept, removed, err := s.persistPending(true)
	if err != nil {
		return nil, fmt.Errorf("recover unsynced CAS blobs: %w", err)
	}
	logger.Info("recovered unsynced CAS blobs", "kept", kept, "removed", removed)
	go s.flushInBackground(logger)
	return s, nil
}

// FindMissing returns the digests whose blob files are absent or have the wrong size.
func (s *DiskStore) FindMissing(ctx context.Context, ds []digest.Digest) ([]digest.Digest, error) {
	var missing []digest.Digest
	for _, d := range ds {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if d == digest.Empty {
			continue
		}
		if d.Hash() == "" {
			missing = append(missing, d)
			continue
		}
		staged, persisted := s.blobPaths(d)
		present, err := blobFileMatches(staged, d)
		if err == nil && !present {
			present, err = blobFileMatches(persisted, d)
		}
		if err != nil {
			return nil, err
		}
		if !present {
			missing = append(missing, d)
		}
	}
	return missing, nil
}

// Open returns a seekable reader for the blob or an error wrapping ErrNotFound.
func (s *DiskStore) Open(ctx context.Context, d digest.Digest) (io.ReadSeekCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d == digest.Empty {
		return nopCloser{bytes.NewReader(nil)}, nil
	}
	f, err := s.openBlob(d)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (s *DiskStore) blobPath(d digest.Digest) string {
	hash := d.Hash()
	return filepath.Join(s.blobs, hash[:2], hash)
}

func (s *DiskStore) stagedPath(d digest.Digest) string {
	hash := d.Hash()
	// Keep the claimed size so recovery can verify the whole digest.
	return filepath.Join(s.unsynced, hash[:2], hash+"-"+strconv.FormatInt(d.Size(), 10))
}

// Look in unsynced before blobs. Promotion installs the blob in blobs before
// removing it from unsynced, so a lookup cannot miss a blob that moves between
// the two checks (which clients would see as a lost input).
func (s *DiskStore) blobPaths(d digest.Digest) (staged, persisted string) {
	return s.stagedPath(d), s.blobPath(d)
}

func (s *DiskStore) openBlob(d digest.Digest) (*os.File, error) {
	if d.Hash() == "" {
		return nil, fmt.Errorf("%v: %w", d, ErrNotFound)
	}
	staged, persisted := s.blobPaths(d)
	f, err := openBlobFile(staged, d)
	if errors.Is(err, fs.ErrNotExist) {
		f, err = openBlobFile(persisted, d)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%v: %w", d, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("open blob %v: %w", d, err)
	}
	return f, nil
}

func openBlobFile(path string, d digest.Digest) (*os.File, error) {
	present, err := blobFileMatches(path, d)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, fs.ErrNotExist
	}
	return os.Open(path)
}

// Put verifies a streamed upload before atomically publishing its blob file.
func (s *DiskStore) Put(ctx context.Context, d digest.Digest, r io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r = contextReader{ctx, r}
	if d == digest.Empty {
		return writeVerifiedBlob(io.Discard, d, r)
	}

	f, err := os.CreateTemp(s.tmp, "upload-")
	if err != nil {
		return fmt.Errorf("create temporary file for blob %v: %w", d, err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := writeVerifiedBlob(f, d, r); err != nil {
		return err
	}
	return s.publishBlob(ctx, d, f)
}

// A reflink costs more than copying a small file.
const minPutFileReflinkSize = 1 << 20

// PutFile stores the whole contents of f and returns their digest without
// changing f's offset. For files of at least 1 MiB, it attempts a reflink,
// which requires f to be on the store's filesystem. After a reflink, PutFile
// hashes the store's own copy so that the digest describes the published bytes
// even if f changes. For smaller files or when a reflink is unavailable,
// PutFile copies f while hashing the bytes it writes.
func (s *DiskStore) PutFile(ctx context.Context, f *os.File) (digest.Digest, error) {
	if err := ctx.Err(); err != nil {
		return digest.Digest{}, err
	}
	info, err := f.Stat()
	if err != nil {
		return digest.Digest{}, fmt.Errorf("stat local file %q: %w", f.Name(), err)
	}
	if info.Size() < minPutFileReflinkSize {
		return s.putFile(ctx, f, func(_, _ *os.File) error {
			return errors.ErrUnsupported
		})
	}
	return s.putFile(ctx, f, reflink)
}

func (s *DiskStore) putFile(ctx context.Context, src *os.File, cloneFile func(dst, src *os.File) error) (digest.Digest, error) {
	if err := ctx.Err(); err != nil {
		return digest.Digest{}, err
	}
	f, err := os.CreateTemp(s.tmp, "upload-")
	if err != nil {
		return digest.Digest{}, fmt.Errorf("create temporary blob for %q: %w", src.Name(), err)
	}
	defer os.Remove(f.Name())
	defer f.Close()

	hasher := digest.NewHasher()
	switch err := cloneFile(f, src); {
	case errors.Is(err, errors.ErrUnsupported):
		r := io.NewSectionReader(src, 0, math.MaxInt64)
		if _, err := io.Copy(io.MultiWriter(f, hasher), contextReader{ctx, r}); err != nil {
			return digest.Digest{}, fmt.Errorf("copy local file %q: %w", src.Name(), err)
		}
	case err != nil:
		return digest.Digest{}, fmt.Errorf("reflink local file %q: %w", src.Name(), err)
	default:
		if _, err := io.Copy(hasher, contextReader{ctx, f}); err != nil {
			return digest.Digest{}, fmt.Errorf("hash reflink of %q: %w", src.Name(), err)
		}
	}
	d := hasher.Digest()
	if d == digest.Empty {
		return d, nil
	}
	if err := s.publishBlob(ctx, d, f); err != nil {
		return digest.Digest{}, err
	}
	return d, nil
}

func (s *DiskStore) publishBlob(ctx context.Context, d digest.Digest, f *os.File) error {
	if err := f.Chmod(0o444); err != nil {
		return fmt.Errorf("set mode for blob %v: %w", d, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close blob %v: %w", d, err)
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	// A promotion cannot unlink the staged file between this check and
	// the link below, which would let a duplicate publish a different inode.
	if present, err := blobFileMatches(s.blobPath(d), d); present || err != nil {
		return err
	}
	path := s.stagedPath(d)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create shard for blob %v: %w", d, err)
	}
	replace, err := linkBlob(f.Name(), path, d)
	if err != nil || !replace {
		return err
	}
	return renameBlob(f.Name(), path, d)
}

func blobFileMatches(path string, d digest.Digest) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat blob %v: %w", d, err)
	}
	return info.Mode().IsRegular() && info.Size() == d.Size(), nil
}

// linkBlob keeps an existing valid file and signals when an invalid
// destination needs to be replaced instead.
func linkBlob(src, dst string, d digest.Digest) (replace bool, err error) {
	if err := os.Link(src, dst); errors.Is(err, fs.ErrExist) {
		present, err := blobFileMatches(dst, d)
		return !present, err
	} else if err != nil {
		return false, fmt.Errorf("publish blob %v: %w", d, err)
	}
	return false, nil
}

func renameBlob(src, dst string, d digest.Digest) error {
	if err := os.Rename(src, dst); err != nil {
		return fmt.Errorf("replace invalid blob %v: %w", d, err)
	}
	return nil
}

func writeVerifiedBlob(dst io.Writer, d digest.Digest, src io.Reader) error {
	hasher := digest.NewHasher()
	if _, err := io.Copy(io.MultiWriter(dst, hasher), io.LimitReader(src, d.Size())); err != nil {
		return fmt.Errorf("stream blob %v: %w", d, err)
	}
	if got := hasher.Digest(); got != d {
		return fmt.Errorf("got %v, want %v: %w", got, d, ErrDigestMismatch)
	}
	// Check for trailing content without writing it or adding one to the size.
	switch _, err := io.CopyN(io.Discard, src, 1); err {
	case io.EOF:
		return nil
	case nil:
		return fmt.Errorf("blob %v has trailing content: %w", d, ErrDigestMismatch)
	default:
		return fmt.Errorf("check end of blob %v: %w", d, err)
	}
}

// Clone creates a separate file at dst, using a reflink when available.
// The destination must not already exist. Its mode is 0555 if executable and
// 0444 otherwise.
func (s *DiskStore) Clone(ctx context.Context, d digest.Digest, dst string, executable bool) error {
	return s.clone(ctx, d, dst, executable, reflink)
}

func (s *DiskStore) clone(ctx context.Context, d digest.Digest, dst string, executable bool, cloneFile func(dst, src *os.File) error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	var src *os.File
	if d != digest.Empty {
		src, err = s.openBlob(d)
		if err != nil {
			return err
		}
		defer src.Close()
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create clone of blob %v: %w", d, err)
	}
	defer func() {
		f.Close()
		if err != nil {
			os.Remove(dst)
		}
	}()
	if src != nil {
		if err := cloneFile(f, src); errors.Is(err, errors.ErrUnsupported) {
			if _, err := io.Copy(f, contextReader{ctx, src}); err != nil {
				return fmt.Errorf("copy blob %v to %q: %w", d, dst, err)
			}
		} else if err != nil {
			return fmt.Errorf("reflink blob %v to %q: %w", d, dst, err)
		}
	}
	mode := fs.FileMode(0o444)
	if executable {
		mode = 0o555
	}
	if err := f.Chmod(mode); err != nil {
		return fmt.Errorf("set mode of clone %q: %w", dst, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close clone %q: %w", dst, err)
	}
	return ctx.Err()
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
