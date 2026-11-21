package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/afq984/labbuild/internal/cas"
	"github.com/afq984/labbuild/internal/digest"
	"github.com/afq984/labbuild/internal/execution"
)

// materialize builds the input tree that rootDigest names in dir, which must
// exist and be empty.
//
// It first reads the whole tree and collects every blob the CAS lacks, so
// that the client can upload them all in one go instead of one per attempt.
func (w *Worker) materialize(ctx context.Context, rootDigest *repb.Digest, dir string) error {
	root, err := digest.FromProto(rootDigest)
	if err != nil {
		return invalidAction(fmt.Errorf("input root digest: %w", err))
	}
	dirs, err := w.loadDirectories(ctx, root)
	if err != nil {
		return err
	}
	return w.writeDirectory(ctx, dirs, root, dir)
}

// loadDirectories reads every Directory message under root. If any blob of
// the tree is missing from the CAS it returns a *execution.MissingBlobsError
// listing all of them.
func (w *Worker) loadDirectories(ctx context.Context, root digest.Digest) (map[digest.Digest]*repb.Directory, error) {
	dirs := map[digest.Digest]*repb.Directory{}
	var missing, files []digest.Digest
	pending := []digest.Digest{root}
	for len(pending) > 0 {
		d := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if _, seen := dirs[d]; seen {
			continue
		}
		dir := &repb.Directory{}
		if err := w.readMessage(ctx, d, dir); errors.Is(err, cas.ErrNotFound) {
			missing = append(missing, d)
			dirs[d] = nil // Do not report it twice.
			continue
		} else if err != nil {
			return nil, fmt.Errorf("read input directory: %w", err)
		}
		if err := checkUniqueNames(dir); err != nil {
			return nil, invalidAction(err)
		}
		dirs[d] = dir
		for _, f := range dir.GetFiles() {
			fd, err := digest.FromProto(f.GetDigest())
			if err != nil {
				return nil, invalidAction(fmt.Errorf("input file %q: %w", f.GetName(), err))
			}
			files = append(files, fd)
		}
		for _, sub := range dir.GetDirectories() {
			sd, err := digest.FromProto(sub.GetDigest())
			if err != nil {
				return nil, invalidAction(fmt.Errorf("input directory %q: %w", sub.GetName(), err))
			}
			pending = append(pending, sd)
		}
	}
	absent, err := w.cfg.Blobs.FindMissing(ctx, files)
	if err != nil {
		return nil, fmt.Errorf("check input files: %w", err)
	}
	missing = append(missing, absent...)
	if len(missing) > 0 {
		return nil, &execution.MissingBlobsError{Digests: unique(missing)}
	}
	return dirs, nil
}

// checkUniqueNames checks that no name occurs twice in dir. Files,
// directories and symlinks share one namespace: "Each child in the directory
// must have a unique path segment (file name)." Checking here means we never
// depend on the filesystem failing with EEXIST.
func checkUniqueNames(dir *repb.Directory) error {
	var names []string
	for _, f := range dir.GetFiles() {
		names = append(names, f.GetName())
	}
	for _, sub := range dir.GetDirectories() {
		names = append(names, sub.GetName())
	}
	for _, link := range dir.GetSymlinks() {
		names = append(names, link.GetName())
	}
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			return fmt.Errorf("input directory has the name %q more than once", name)
		}
		seen[name] = true
	}
	return nil
}

func unique(ds []digest.Digest) []digest.Digest {
	seen := map[digest.Digest]bool{}
	var out []digest.Digest
	for _, d := range ds {
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

// writeDirectory fills the existing directory path with the contents of the
// directory d. Every name is checked before it is used, and only the entries
// of one directory are ever joined to a path that this function created, so
// no input can place a file outside path.
func (w *Worker) writeDirectory(ctx context.Context, dirs map[digest.Digest]*repb.Directory, d digest.Digest, path string) error {
	dir := dirs[d]
	for _, f := range dir.GetFiles() {
		if err := checkName(f.GetName()); err != nil {
			return invalidAction(fmt.Errorf("input file: %w", err))
		}
		fd, err := digest.FromProto(f.GetDigest())
		if err != nil {
			return invalidAction(err)
		}
		// Clone copies the blob (a reflink where the filesystem has them),
		// so changing the file cannot change the CAS (rule 4).
		if err := w.cfg.Blobs.Clone(ctx, fd, filepath.Join(path, f.GetName()), f.GetIsExecutable()); err != nil {
			return fmt.Errorf("materialize input file %q: %w", f.GetName(), err)
		}
	}
	for _, sub := range dir.GetDirectories() {
		if err := checkName(sub.GetName()); err != nil {
			return invalidAction(fmt.Errorf("input directory: %w", err))
		}
		sd, err := digest.FromProto(sub.GetDigest())
		if err != nil {
			return invalidAction(err)
		}
		subPath := filepath.Join(path, sub.GetName())
		if err := os.Mkdir(subPath, 0o755); err != nil {
			return fmt.Errorf("materialize input directory %q: %w", sub.GetName(), err)
		}
		if err := w.writeDirectory(ctx, dirs, sd, subPath); err != nil {
			return err
		}
	}
	for _, link := range dir.GetSymlinks() {
		if err := checkName(link.GetName()); err != nil {
			return invalidAction(fmt.Errorf("input symlink: %w", err))
		}
		// The server advertises that absolute targets are disallowed.
		if link.GetTarget() == "" || strings.HasPrefix(link.GetTarget(), "/") || strings.ContainsRune(link.GetTarget(), 0) {
			return invalidAction(fmt.Errorf("input symlink %q: invalid target %q", link.GetName(), link.GetTarget()))
		}
		if err := os.Symlink(link.GetTarget(), filepath.Join(path, link.GetName())); err != nil {
			return fmt.Errorf("materialize input symlink %q: %w", link.GetName(), err)
		}
	}
	return nil
}
