package actioncache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/protobuf/proto"

	"github.com/afq984/labbuild/internal/digest"
	"github.com/afq984/labbuild/internal/environment"
)

// diskEntry is the JSON form of an Entry in a file. Result is the wire
// encoding of the ActionResult, which encoding/json writes as base64.
type diskEntry struct {
	EnvironmentName        string `json:"environment_name"`
	EnvironmentFingerprint string `json:"environment_fingerprint"`
	Result                 []byte `json:"result"`
}

// DiskStore is a Store that keeps action cache entries as files on the local
// filesystem.
type DiskStore struct {
	dir string
	tmp string
}

var _ Store = (*DiskStore)(nil)

// NewDiskStore creates the store directories and removes abandoned writes.
// Open the directory once at startup, before starting any writes to it.
func NewDiskStore(dir string) (*DiskStore, error) {
	s := &DiskStore{
		dir: dir,
		tmp: filepath.Join(dir, "tmp"),
	}
	if err := os.MkdirAll(s.tmp, 0o755); err != nil {
		return nil, fmt.Errorf("create action cache directory: %w", err)
	}
	entries, err := os.ReadDir(s.tmp)
	if err != nil {
		return nil, fmt.Errorf("list action cache temporary files: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if err := os.Remove(filepath.Join(s.tmp, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("remove abandoned action cache write: %w", err)
		}
	}
	return s, nil
}

// Get returns the cached entry for the action with digest d, or an error
// wrapping ErrNotFound. A corrupt file is reported as an error, not a miss.
func (s *DiskStore) Get(ctx context.Context, d digest.Digest) (*Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.Hash() == "" {
		return nil, fmt.Errorf("%v: %w", d, ErrNotFound)
	}
	data, err := os.ReadFile(s.entryPath(d))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%v: %w", d, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("read action %v: %w", d, err)
	}
	var de diskEntry
	if err := json.Unmarshal(data, &de); err != nil {
		return nil, fmt.Errorf("decode action %v: %w", d, err)
	}
	result := &repb.ActionResult{}
	if err := proto.Unmarshal(de.Result, result); err != nil {
		return nil, fmt.Errorf("decode result of action %v: %w", d, err)
	}
	return &Entry{
		Result:      result,
		Environment: environment.Environment{Name: de.EnvironmentName, Fingerprint: de.EnvironmentFingerprint},
	}, nil
}

// Put encodes e's ActionResult and atomically replaces the entry for action d.
func (s *DiskStore) Put(ctx context.Context, d digest.Digest, e *Entry) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.Hash() == "" {
		return fmt.Errorf("put action %v: empty digest hash", d)
	}
	if e == nil || e.Result == nil {
		return fmt.Errorf("put action %v: missing action result", d)
	}
	result, err := proto.Marshal(e.Result)
	if err != nil {
		return fmt.Errorf("encode result of action %v: %w", d, err)
	}
	data, err := json.Marshal(diskEntry{
		EnvironmentName:        e.Environment.Name,
		EnvironmentFingerprint: e.Environment.Fingerprint,
		Result:                 result,
	})
	if err != nil {
		return fmt.Errorf("encode action %v: %w", d, err)
	}

	f, err := os.CreateTemp(s.tmp, "entry-")
	if err != nil {
		return fmt.Errorf("create temporary file for action %v: %w", d, err)
	}
	defer func() {
		f.Close()
		if err != nil {
			os.Remove(f.Name())
		}
	}()
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write action %v: %w", d, err)
	}
	path := s.entryPath(d)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create shard for action %v: %w", d, err)
	}
	if err := f.Chmod(0o644); err != nil {
		return fmt.Errorf("set mode for action %v: %w", d, err)
	}
	// Sync the contents before a crash can leave a published name behind.
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync action %v: %w", d, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close action %v: %w", d, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return fmt.Errorf("publish action %v: %w", d, err)
	}
	return nil
}

func (s *DiskStore) entryPath(d digest.Digest) string {
	hash := d.Hash()
	return filepath.Join(s.dir, hash[:2], hash)
}
