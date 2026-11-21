// Package sandbox runs build actions in isolated Bubblewrap sandboxes.
// Resource limits will be enforced by cgroups.
package sandbox

import (
	"os"
	"time"
)

// Root identifies an unpacked root filesystem or the development host root.
// An unpacked root must contain /dev, /proc, /tmp, and /work as directories.
type Root string

// HostRoot exposes a fixed set of read-only system directories for development.
const HostRoot Root = "host"

// Spec describes a single command. WorkDir must be a private action directory.
type Spec struct {
	Args []string // Executable and arguments, resolved inside the sandbox.
	// Env supplies the complete environment as key=value pairs. Bubblewrap
	// sets PWD to the sandbox working directory, overriding any supplied PWD.
	Env            []string
	Root           Root   // Read-only root mounted at /.
	WorkDir        string // Host directory mounted read-write at /work.
	Dir            string // Working directory relative to /work.
	Stdout, Stderr *os.File
	Timeout        time.Duration // Zero means no action timeout.
}

// Result describes an action exit or an action terminated by its timeout.
// If the executable cannot be started, Bubblewrap supplies the nonzero exit
// code and writes the diagnostic to Spec.Stderr.
type Result struct {
	ExitCode int // A signal is represented as 128 + its signal number.
	TimedOut bool
}
