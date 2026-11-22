package cas

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/afq984/labbuild/internal/digest"
)

const flushInterval = 3 * time.Second

func (s *DiskStore) flushInBackground(logger *slog.Logger) {
	defer close(s.done)
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
			if err := s.flush(); err != nil {
				logger.Error("cannot persist unsynced CAS blobs", "err", err)
			}
		}
	}
}

// Close stops the background flusher and persists pending blobs. Call it
// after stopping the writers.
func (s *DiskStore) Close() error {
	s.closeOnce.Do(func() {
		close(s.stop)
		<-s.done
		s.closeErr = s.flush()
	})
	return s.closeErr
}

func (s *DiskStore) flush() error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	_, _, err := s.persistPending(false)
	return err
}

// persistPending runs at startup or under flushMu. Published names are
// synced as a batch before their staged names are removed.
func (s *DiskStore) persistPending(recovering bool) (kept, removed int, err error) {
	shards := make(map[string]struct{})
	var published, stagingDirs []string
	filepath.WalkDir(s.unsynced, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			err = errors.Join(err, walkErr)
			return nil
		}
		if entry.IsDir() {
			if recovering && path != s.unsynced {
				stagingDirs = append(stagingDirs, path)
			}
			return nil
		}
		d, blobErr := s.persistBlob(path, recovering)
		switch {
		case recovering && errors.Is(blobErr, ErrDigestMismatch):
			if removeErr := os.Remove(path); removeErr != nil {
				err = errors.Join(err, fmt.Errorf("remove invalid staged blob: %w", removeErr))
			} else {
				removed++
			}
		case blobErr != nil:
			err = errors.Join(err, blobErr)
		default:
			shards[filepath.Dir(s.blobPath(d))] = struct{}{}
			published = append(published, path)
		}
		return nil
	})
	if len(published) > 0 {
		if syncErr := s.syncBlobDirectories(shards); syncErr != nil {
			return kept, removed, errors.Join(err, syncErr)
		}
	}
	for _, path := range published {
		s.publishMu.Lock()
		removeErr := os.Remove(path)
		s.publishMu.Unlock()
		if removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove persisted blob from staging: %w", removeErr))
		} else {
			kept++
		}
	}
	if err == nil {
		for _, path := range slices.Backward(stagingDirs) {
			if err := os.Remove(path); err != nil {
				return kept, removed, fmt.Errorf("remove empty staging directory: %w", err)
			}
		}
	}
	return kept, removed, err
}

func (s *DiskStore) persistBlob(path string, recovering bool) (digest.Digest, error) {
	hash, size, _ := strings.Cut(filepath.Base(path), "-")
	n, sizeErr := strconv.ParseInt(size, 10, 64)
	d, digestErr := digest.New(hash, n)
	if sizeErr != nil || digestErr != nil || s.stagedPath(d) != path {
		return digest.Digest{}, fmt.Errorf("invalid staged blob %q: %w", path, ErrDigestMismatch)
	}
	// Once opened, a regular staged file of the expected size cannot be
	// replaced by an upload. Sync and publish that same inode.
	f, err := openBlobFile(path, d)
	if errors.Is(err, fs.ErrNotExist) {
		return digest.Digest{}, fmt.Errorf("invalid staged blob %v: %w", d, ErrDigestMismatch)
	}
	if err != nil {
		return digest.Digest{}, fmt.Errorf("open staged blob %v: %w", d, err)
	}
	defer f.Close()
	if recovering {
		if err := writeVerifiedBlob(io.Discard, d, f); err != nil {
			return digest.Digest{}, err
		}
		if err := f.Chmod(0o444); err != nil {
			return digest.Digest{}, fmt.Errorf("set mode of recovered blob %v: %w", d, err)
		}
	}
	if err := f.Sync(); err != nil {
		return digest.Digest{}, fmt.Errorf("sync staged blob %v: %w", d, err)
	}
	dst := s.blobPath(d)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return digest.Digest{}, fmt.Errorf("create shard for blob %v: %w", d, err)
	}
	replace, err := linkBlob(path, dst, d)
	if err != nil || !replace {
		return d, err
	}
	// Only the flusher uses this scratch name. Rename a hard link so the
	// staged name stays in place until the destination directory is synced.
	repair := filepath.Join(s.tmp, "repair")
	if err := os.Link(path, repair); err != nil {
		return d, fmt.Errorf("link staged blob %v for repair: %w", d, err)
	}
	defer os.Remove(repair)
	return d, renameBlob(repair, dst, d)
}

func (s *DiskStore) syncBlobDirectories(shards map[string]struct{}) error {
	for shard := range shards {
		if err := syncDirectory(shard); err != nil {
			return err
		}
	}
	blobs := filepath.Dir(s.blobs)
	cas := filepath.Dir(blobs)
	for _, path := range []string{s.blobs, blobs, cas, filepath.Dir(cas)} {
		if err := syncDirectory(path); err != nil {
			return err
		}
	}
	return nil
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open CAS directory for sync: %w", err)
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return fmt.Errorf("sync CAS directory %q: %w", path, err)
	}
	return nil
}
