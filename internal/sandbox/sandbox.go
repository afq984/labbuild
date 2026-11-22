// Package sandbox runs build actions in isolated Bubblewrap sandboxes.
package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Version identifies what an action can observe of the sandbox itself. Bump
// it whenever that changes: mounts, environment variables, the working
// directory, or namespaces. Environment fingerprints include it, so cached
// results from before the change stop being reused.
const Version = "1"

// BubblewrapVersion returns the version that "bwrap --version" reports.
func BubblewrapVersion() (string, error) {
	out, err := exec.Command("bwrap", "--version").Output()
	if err != nil {
		return "", fmt.Errorf("run bwrap --version: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Root identifies the root filesystem of a sandbox: HostRoot, or the
// directory of an unpacked root filesystem, such as an exported container
// image. The sandbox shows each top-level entry of the directory read-only,
// recreating symlinks as symlinks, except dev, proc, tmp and work: the
// sandbox provides those itself, whether or not the directory has them.
type Root string

// HostRoot exposes the read-only system directories listed in HostDirs, and
// nothing else of the host's file system.
const HostRoot Root = "host"

// HostDirs lists the host directories that HostRoot mounts read-only, in
// mount order. A host directory that is a symlink is mounted as the same
// symlink, and one that does not exist is skipped. The host environment's
// fingerprint covers exactly these paths.
var HostDirs = []string{"/usr", "/bin", "/lib", "/lib64", "/etc"}

// Spec describes a single command. WorkDir must be a private action directory.
type Spec struct {
	Args []string // Executable and arguments, resolved inside the sandbox.
	// Env supplies the complete environment as key=value pairs. Bubblewrap
	// sets PWD to the sandbox working directory, overriding any supplied PWD.
	Env            []string
	Root           Root   // Read-only root filesystem.
	WorkDir        string // Host directory mounted read-write at /work.
	Dir            string // Working directory relative to /work.
	Stdout, Stderr *os.File
	Timeout        time.Duration // Zero means no action timeout.

	// Cgroup, if set, is an open cgroup v2 directory to start the sandbox
	// in, so that every process of the action is in it from the start and
	// its limits apply. The caller owns the descriptor and the cgroup. The
	// action cannot see the cgroup: no cgroupfs is mounted in the sandbox.
	Cgroup *os.File
}

// Result describes an action exit or an action terminated by its timeout.
// If the executable cannot be started, Bubblewrap supplies the nonzero exit
// code and writes the diagnostic to Spec.Stderr.
type Result struct {
	ExitCode int // A signal is represented as 128 + its signal number.
	TimedOut bool
}
