package environment

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/afq984/labbuild/internal/sandbox"
)

// HostFingerprint describes the host environment as it is now: what an
// action running on sandbox.HostRoot can observe of the host. It changes when
// the sandbox, Bubblewrap, the kernel, the CPU or anything below
// sandbox.HostDirs changes, for example after a package update, and not when
// the server restarts.
//
// It covers file metadata, not file content. Hashing the content of the
// roughly half a million files below /usr would take minutes, whereas
// reading their metadata takes a couple of seconds. The metadata is enough
// because a file's change time (ctime) cannot be set by unprivileged
// programs: any write, rename or permission change updates it, even when the
// modification time is put back.
func HostFingerprint(ctx context.Context) (string, error) {
	header, err := fingerprintHeader()
	if err != nil {
		return "", err
	}
	fp, err := fingerprintTrees(ctx, header, sandbox.HostDirs)
	if err != nil {
		return "", err
	}
	return "host:" + fp, nil
}

// RootFingerprint describes the root filesystem environment on dir as it is
// now: what an action running on sandbox.Root(dir) can observe. Like
// HostFingerprint, and for the same reasons, it covers the sandbox,
// Bubblewrap, the kernel, the CPU, and the metadata of everything below dir.
//
// Below dir, the walk describes symlinks rather than following them, like
// the sandbox. dir itself must not be a symlink, because the sandbox would
// follow that one.
func RootFingerprint(ctx context.Context, dir string) (string, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("inspect root filesystem: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("root filesystem %s is not a directory", dir)
	}
	header, err := fingerprintHeader()
	if err != nil {
		return "", err
	}
	fp, err := fingerprintTrees(ctx, header, []string{dir})
	if err != nil {
		return "", err
	}
	return "rootfs:" + fp, nil
}

// fingerprintHeader describes what every environment shares: the sandbox,
// Bubblewrap, the OS and architecture, the kernel and the CPU.
func fingerprintHeader() ([]string, error) {
	bwrap, err := sandbox.BubblewrapVersion()
	if err != nil {
		return nil, err
	}
	var uts unix.Utsname
	if err := unix.Uname(&uts); err != nil {
		return nil, fmt.Errorf("read the kernel release: %w", err)
	}
	cpuinfo, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return nil, fmt.Errorf("read the CPU description: %w", err)
	}
	return []string{
		sandbox.Version,
		bwrap,
		runtime.GOOS,
		runtime.GOARCH,
		unix.ByteSliceToString(uts.Release[:]),
		cpuIdentity(string(cpuinfo)),
	}, nil
}

// cpuFields are the /proc/cpuinfo fields that identify a CPU model and its
// features, on x86 and on arm64. Actions can read them, and compilers emit
// code for the CPU they run on (-march=native), so a different CPU can
// change an output. Fields that change at run time or with firmware updates,
// such as "cpu MHz" and "microcode", are left out on purpose.
var cpuFields = []string{
	"vendor_id", "cpu family", "model", "model name", "stepping", "flags",
	"CPU implementer", "CPU architecture", "CPU variant", "CPU part",
	"CPU revision", "Features",
}

// cpuIdentity returns the cpuFields that the first processor entry of
// cpuinfo, the content of /proc/cpuinfo, has, as "name: value" lines in the
// order of cpuFields. Processors of one machine can differ (big.LITTLE), but
// the first one is enough to notice a move to another machine in practice.
func cpuIdentity(cpuinfo string) string {
	// Processor entries are separated by blank lines.
	first, _, _ := strings.Cut(strings.TrimLeft(cpuinfo, "\n"), "\n\n")
	values := make(map[string]string)
	for line := range strings.SplitSeq(first, "\n") {
		if name, value, ok := strings.Cut(line, ":"); ok {
			values[strings.TrimSpace(name)] = strings.TrimSpace(value)
		}
	}
	var out strings.Builder
	for _, name := range cpuFields {
		if value, ok := values[name]; ok {
			fmt.Fprintf(&out, "%s: %s\n", name, value)
		}
	}
	return out.String()
}

// fingerprintTrees returns the hex SHA-256 of header and the metadata of
// everything below roots. Roots are separate parameters so that tests can
// use their own directories.
//
// The description is streamed into the hash. Every field is length-prefixed
// or fixed-size, so no file name, which may hold any byte but NUL and /, can
// make two different trees produce the same description.
func fingerprintTrees(ctx context.Context, header, roots []string) (string, error) {
	h := &describer{Hash: sha256.New()}
	for _, s := range header {
		h.str(s)
	}
	for _, root := range roots {
		if err := describeRoot(ctx, h, root); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Kinds of root, and the marker for a directory that cannot be read.
const (
	rootAbsent  = "absent"
	rootSymlink = "symlink"
	rootTree    = "tree"
	unreadable  = "unreadable"
)

// describeRoot adds root to h: its absence, its symlink target, or the
// entries below it. A symlink is described, not followed, because the sandbox
// recreates it as a symlink.
func describeRoot(ctx context.Context, h *describer, root string) error {
	h.str(root)
	info, err := os.Lstat(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		h.str(rootAbsent)
		return nil
	case err != nil:
		return fmt.Errorf("inspect %s: %w", root, err)
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(root)
		if err != nil {
			return fmt.Errorf("read symlink %s: %w", root, err)
		}
		h.str(rootSymlink)
		h.str(target)
		return nil
	}

	h.str(rootTree)
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// The walk reports a directory it cannot list after it
			// reported the directory itself. Actions run as the same
			// user and cannot list it either, so a marker is all
			// there is to record.
			if d != nil && d.IsDir() && errors.Is(err, fs.ErrPermission) {
				h.str(unreadable)
				return fs.SkipDir
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return describeEntry(h, root, path, d)
	})
}

// describeEntry adds one file, directory or symlink to h. An entry that
// disappeared since the walk listed it is an error: the tree was changing
// while it was read, so what was read describes no state of the host.
func describeEntry(h *describer, root, path string, d fs.DirEntry) error {
	info, err := d.Info()
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("inspect %s: no file status", path)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return err
	}
	mode := info.Mode()
	target := ""
	if mode&fs.ModeSymlink != 0 {
		if target, err = os.Readlink(path); err != nil {
			return err
		}
	}

	h.str(rel)
	h.number(uint64(mode.Type()))
	h.number(uint64(mode & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)))
	h.number(uint64(info.Size()))
	h.number(uint64(info.ModTime().UnixNano()))
	h.number(uint64(st.Ctim.Nano()))
	h.str(target)
	return nil
}

// A describer writes the canonical description into a hash.
type describer struct {
	hash.Hash
}

// str writes s with its length, so that adjacent fields cannot run together.
func (d *describer) str(s string) {
	d.number(uint64(len(s)))
	d.Write([]byte(s)) // Hash writes never fail.
}

func (d *describer) number(n uint64) {
	d.Write(binary.BigEndian.AppendUint64(nil, n))
}
