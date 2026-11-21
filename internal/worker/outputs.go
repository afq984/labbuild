package worker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"syscall"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/afq984/labbuild/internal/digest"
)

// What an output path is expected to be. Paths from output_paths can be
// anything; the legacy fields name files and directories separately.
type outputKind int

const (
	anyOutput outputKind = iota
	fileOutput
	directoryOutput
)

type outputRequest struct {
	path string // As the client wrote it, relative to the working directory.
	kind outputKind
}

// An outputSpec says which outputs to collect and where they are.
type outputSpec struct {
	workingDirectory string
	requests         []outputRequest
	legacy           bool // The command used output_files and output_directories.
}

// newOutputSpec lists the outputs of command and validates their paths. As
// the Remote Execution API requires, output_paths wins over the legacy
// fields when it is not empty.
func newOutputSpec(command *repb.Command) (outputSpec, error) {
	spec := outputSpec{workingDirectory: command.GetWorkingDirectory()}
	if len(command.GetOutputPaths()) > 0 {
		for _, p := range command.GetOutputPaths() {
			spec.requests = append(spec.requests, outputRequest{p, anyOutput})
		}
	} else {
		spec.legacy = true
		for _, p := range command.GetOutputFiles() {
			spec.requests = append(spec.requests, outputRequest{p, fileOutput})
		}
		for _, p := range command.GetOutputDirectories() {
			spec.requests = append(spec.requests, outputRequest{p, directoryOutput})
		}
	}
	for _, r := range spec.requests {
		// The empty path, which the legacy fields allow for "everything",
		// is not supported.
		if err := checkRelativePath(r.path, false); err != nil {
			return outputSpec{}, invalidAction(fmt.Errorf("output path: %w", err))
		}
	}
	return spec, nil
}

// createParents creates the directories that lead to the outputs, but not the
// outputs themselves: the action must create those. An output directory that
// already exists would be indistinguishable from one the action made.
func (s outputSpec) createParents(workDir string) error {
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return fmt.Errorf("open work directory: %w", err)
	}
	defer root.Close()
	for _, r := range s.requests {
		parent := path.Dir(path.Join(s.workingDirectory, r.path))
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return fmt.Errorf("create parent of output %q: %w", r.path, err)
		}
	}
	return nil
}

// collectOutputs adds the outputs that the action left in workDir to result.
// Outputs that do not exist are left out. It must run only after every
// process of the action has exited.
//
// Everything is resolved through an os.Root, which refuses to leave workDir
// even through symlinks, and nothing is opened before Lstat has shown that it
// is a regular file, so that a FIFO or device that the action planted cannot
// block or surprise us (rule 5).
func (w *Worker) collectOutputs(ctx context.Context, workDir string, spec outputSpec, result *repb.ActionResult) error {
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return fmt.Errorf("open work directory: %w", err)
	}
	defer root.Close()
	for _, r := range spec.requests {
		if err := w.collectOutput(ctx, root, spec, r, result); err != nil {
			return fmt.Errorf("collect output %q: %w", r.path, err)
		}
	}
	return nil
}

func (w *Worker) collectOutput(ctx context.Context, root *os.Root, spec outputSpec, r outputRequest, result *repb.ActionResult) error {
	name := path.Join(spec.workingDirectory, r.path)
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := root.Readlink(name)
		if err != nil {
			return err
		}
		link := &repb.OutputSymlink{Path: r.path, Target: target}
		switch {
		case !spec.legacy:
			result.OutputSymlinks = append(result.OutputSymlinks, link)
		case r.kind == fileOutput:
			result.OutputFileSymlinks = append(result.OutputFileSymlinks, link)
		default:
			result.OutputDirectorySymlinks = append(result.OutputDirectorySymlinks, link)
		}
	case info.Mode().IsRegular() && r.kind != directoryOutput:
		file, err := w.uploadOutputFile(ctx, root, name, info)
		if err != nil {
			return err
		}
		file.Path = r.path
		result.OutputFiles = append(result.OutputFiles, file)
	case info.IsDir() && r.kind != fileOutput:
		tree, err := w.treeOf(ctx, root, name)
		if err != nil {
			return err
		}
		d, err := w.uploadMessage(ctx, tree)
		if err != nil {
			return err
		}
		result.OutputDirectories = append(result.OutputDirectories, &repb.OutputDirectory{Path: r.path, TreeDigest: d.Proto()})
	}
	// Anything else, such as a FIFO or a directory where a file was
	// expected, is not an output.
	return nil
}

func (w *Worker) uploadOutputFile(ctx context.Context, root *os.Root, name string, info fs.FileInfo) (*repb.OutputFile, error) {
	// Root.OpenFile follows symlinks inside the root, so O_NOFOLLOW keeps
	// the file we hashed the one Lstat saw.
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d, err := w.upload(ctx, f)
	if err != nil {
		return nil, err
	}
	return &repb.OutputFile{Digest: d, IsExecutable: info.Mode()&0o100 != 0}, nil
}

// treeOf uploads the files under the directory name and returns the Tree that
// describes it. Symlinks are recorded, not followed, and other file types
// are skipped.
func (w *Worker) treeOf(ctx context.Context, root *os.Root, name string) (*repb.Tree, error) {
	tree := &repb.Tree{}
	seen := map[digest.Digest]bool{}
	var walk func(name string) (*repb.Directory, error)
	walk = func(name string) (*repb.Directory, error) {
		entries, err := fs.ReadDir(root.FS(), name)
		if err != nil {
			return nil, err
		}
		dir := &repb.Directory{}
		for _, entry := range entries {
			child := path.Join(name, entry.Name())
			switch entry.Type() {
			case fs.ModeSymlink:
				target, err := root.Readlink(child)
				if err != nil {
					return nil, err
				}
				dir.Symlinks = append(dir.Symlinks, &repb.SymlinkNode{Name: entry.Name(), Target: target})
			case fs.ModeDir:
				sub, err := walk(child)
				if err != nil {
					return nil, err
				}
				d, err := digestOf(sub)
				if err != nil {
					return nil, err
				}
				if !seen[d] {
					seen[d] = true
					tree.Children = append(tree.Children, sub)
				}
				dir.Directories = append(dir.Directories, &repb.DirectoryNode{Name: entry.Name(), Digest: d.Proto()})
			case 0: // A regular file.
				info, err := root.Lstat(child)
				if err != nil {
					return nil, err
				}
				if !info.Mode().IsRegular() {
					continue // Replaced by something else since ReadDir.
				}
				file, err := w.uploadOutputFile(ctx, root, child, info)
				if err != nil {
					return nil, err
				}
				dir.Files = append(dir.Files, &repb.FileNode{Name: entry.Name(), Digest: file.Digest, IsExecutable: file.IsExecutable})
			}
		}
		return dir, nil
	}
	var err error
	tree.Root, err = walk(name)
	return tree, err
}
