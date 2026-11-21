package worker

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// A buildDir is the private directory of one action. The input root and the
// outputs live in work, which the sandbox mounts at /work. Stdout and stderr
// are outside work so that the action cannot replace them.
type buildDir struct {
	path           string
	work           string
	stdout, stderr *os.File
}

func newBuildDir(root string) (*buildDir, error) {
	path, err := os.MkdirTemp(root, "action-")
	if err != nil {
		return nil, fmt.Errorf("create build directory: %w", err)
	}
	b := &buildDir{path: path, work: filepath.Join(path, "work")}
	if err := b.open(); err != nil {
		b.remove()
		return nil, err
	}
	return b, nil
}

func (b *buildDir) open() (err error) {
	if err := os.Mkdir(b.work, 0o755); err != nil {
		return fmt.Errorf("create work directory: %w", err)
	}
	if b.stdout, err = os.Create(filepath.Join(b.path, "stdout")); err != nil {
		return fmt.Errorf("create stdout file: %w", err)
	}
	if b.stderr, err = os.Create(filepath.Join(b.path, "stderr")); err != nil {
		return fmt.Errorf("create stderr file: %w", err)
	}
	return nil
}

// remove deletes the build directory. Failing to is not an error the client
// can do anything about, and the next start of the worker retries.
func (b *buildDir) remove() {
	for _, f := range []*os.File{b.stdout, b.stderr} {
		if f != nil {
			f.Close()
		}
	}
	removeAll(b.path)
}

// removeAll removes path even if the action made some of its directories
// unreadable or unwritable.
func removeAll(path string) error {
	if err := os.RemoveAll(path); err == nil {
		return nil
	}
	filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			// WalkDir lists a directory after calling us for it, so this
			// also makes it readable.
			os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(path)
}

// checkName checks that name is a single path component that cannot step
// outside its directory.
func checkName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("invalid name %q", name)
	}
	return nil
}

// checkRelativePath checks a slash-separated path that must stay inside the
// directory it is relative to. An empty path is allowed only if allowEmpty.
func checkRelativePath(path string, allowEmpty bool) error {
	if path == "" && allowEmpty {
		return nil
	}
	for name := range strings.SplitSeq(path, "/") {
		if err := checkName(name); err != nil {
			return fmt.Errorf("invalid path %q: %w", path, err)
		}
	}
	return nil
}
