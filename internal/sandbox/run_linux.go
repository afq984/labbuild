package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const workPath = "/work"

// Run executes one action and waits for the PID namespace to empty before
// returning. Action timeouts are results. Caller cancellations and sandbox
// setup failures are errors.
func Run(ctx context.Context, spec Spec) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	args, err := bwrapArgs(spec)
	if err != nil {
		return Result{}, err
	}
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return Result{}, fmt.Errorf("find Bubblewrap on PATH: %w", err)
	}
	status, statusWriter, err := os.Pipe()
	if err != nil {
		return Result{}, fmt.Errorf("open Bubblewrap status pipe: %w", err)
	}
	defer status.Close()
	defer statusWriter.Close()
	actionCtx := ctx
	if spec.Timeout > 0 {
		var cancel context.CancelFunc
		actionCtx, cancel = context.WithTimeout(ctx, spec.Timeout)
		defer cancel()
	}
	cmd := exec.Command(bwrap, args...)
	cmd.Env = []string{}
	if spec.Stdout != nil {
		cmd.Stdout = spec.Stdout
	}
	var diagnostic stderrPrefix
	cmd.Stderr = &diagnostic
	if spec.Stderr != nil {
		cmd.Stderr = io.MultiWriter(&diagnostic, spec.Stderr)
	}
	cmd.ExtraFiles = []*os.File{statusWriter}
	if spec.Cgroup != nil {
		// CLONE_INTO_CGROUP puts Bubblewrap in the cgroup from its first
		// instruction, so none of its descendants can be outside it.
		// Bubblewrap's new cgroup namespace is rooted at this cgroup.
		cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(spec.Cgroup.Fd())}
	}
	if err := cmd.Start(); err != nil {
		return Result{}, fmt.Errorf("start Bubblewrap: %w", err)
	}
	statusWriter.Close()

	decoder := json.NewDecoder(status)
	initFD, err := namespaceInit(decoder, cmd.Process.Pid)
	if err != nil {
		cmd.Process.Kill()
		return Result{}, fmt.Errorf("start Bubblewrap sandbox: %w", errors.Join(err, cmd.Wait()))
	}
	if initFD >= 0 {
		defer unix.Close(initFD)
	}
	canceled := make(chan error, 1)
	stop := context.AfterFunc(actionCtx, func() {
		canceled <- killNamespace(cmd, initFD)
	})

	// Read the exit report before cmd.Wait, whose stderr copy can still be
	// waiting on a detached child. Once the command exits, kill the namespace
	// init and wait on its pidfd until the kernel has reaped all descendants.
	var exit struct {
		Code *int `json:"exit-code"`
	}
	statusErr := decoder.Decode(&exit)
	interrupted := !stop()
	var killErr error
	if interrupted {
		killErr = <-canceled
	} else {
		killErr = killNamespace(cmd, initFD)
	}
	cleanupErr := waitNamespace(initFD)
	waitErr := cmd.Wait()
	if err := errors.Join(killErr, cleanupErr); err != nil {
		return Result{}, err
	}
	if interrupted {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return Result{ExitCode: 128 + int(unix.SIGKILL), TimedOut: true}, nil
	}
	if statusErr != nil {
		// A failed exec has no exit record, just like a late setup error.
		// Bubblewrap identifies its exec failures with an execvp diagnostic.
		if errors.Is(statusErr, io.EOF) && diagnostic.isExecError() && cmd.ProcessState.ExitCode() > 0 {
			return Result{ExitCode: cmd.ProcessState.ExitCode()}, nil
		}
		return Result{}, fmt.Errorf("Bubblewrap did not report an action exit: %w", errors.Join(statusErr, waitErr))
	}
	if exit.Code == nil {
		return Result{}, errors.New("Bubblewrap reported no action exit code")
	}
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) {
		return Result{}, fmt.Errorf("wait for Bubblewrap: %w", waitErr)
	}
	return Result{ExitCode: *exit.Code}, nil
}

func bwrapArgs(spec Spec) ([]string, error) {
	if len(spec.Args) == 0 || spec.Args[0] == "" {
		return nil, errors.New("missing sandbox command")
	}
	if spec.Timeout < 0 {
		return nil, errors.New("sandbox timeout must not be negative")
	}
	if path.IsAbs(spec.Dir) || strings.ContainsRune(spec.Dir, 0) {
		return nil, fmt.Errorf("invalid sandbox working directory %q", spec.Dir)
	}
	for part := range strings.SplitSeq(spec.Dir, "/") {
		if part == ".." {
			return nil, fmt.Errorf("invalid sandbox working directory %q: contains ..", spec.Dir)
		}
	}
	args := []string{
		"--unshare-all",     // Isolate mounts, processes, IPC, UTS, cgroups and networking.
		"--unshare-user",    // Require a user namespace even when Bubblewrap would skip it.
		"--die-with-parent", // Tie the sandbox to the lifetime of its launcher.
		"--new-session",     // Detach from the worker's terminal session.
		"--cap-drop", "ALL", // Drop capabilities even if the worker is privileged.
		"--json-status-fd", "3", // Discover PID 1 and distinguish setup errors from action exits.
		"--clearenv", // Start with an empty command environment.
	}
	for _, variable := range spec.Env {
		key, value, ok := strings.Cut(variable, "=")
		if !ok || key == "" || strings.ContainsRune(variable, 0) {
			return nil, errors.New("sandbox environment entries must be key=value pairs without NUL bytes")
		}
		args = append(args, "--setenv", key, value) // Supply each action variable explicitly.
	}
	if spec.Root == HostRoot {
		var err error
		args, err = hostMounts(args)
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		args, err = rootMounts(args, spec.Root)
		if err != nil {
			return nil, fmt.Errorf("sandbox root: %w", err)
		}
	}
	work, err := hostDirectory(spec.WorkDir)
	if err != nil {
		return nil, fmt.Errorf("sandbox work directory: %w", err)
	}
	args = append(args,
		"--dev", "/dev", // Supply a minimal device filesystem.
		"--proc", "/proc", // Expose processes in the action's PID namespace.
		"--perms", "01777", // Make the private temporary directory writable.
		"--tmpfs", "/tmp", // Discard temporary files with the sandbox.
		"--bind", work, workPath, // Give the action write access to its build directory.
		"--remount-ro", "/", // Seal the root after creating the writable mounts above.
		"--chdir", path.Join(workPath, spec.Dir), // Use a stable working directory inside the sandbox.
		"--", // Stop parsing flags so all command arguments are passed through.
	)
	return append(args, spec.Args...), nil
}

// sandboxMounts are the top-level directories that the sandbox provides
// itself, whatever its root.
var sandboxMounts = []string{"dev", "proc", "tmp", "work"}

// rootMounts mounts an unpacked root filesystem the way hostMounts mounts
// the host: entry by entry on Bubblewrap's own root, rather than the whole
// directory at /. The directory then needs no mount points for the
// sandbox's own directories, which an exported image may lack.
func rootMounts(args []string, root Root) ([]string, error) {
	dir, err := hostDirectory(string(root))
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if slices.Contains(sandboxMounts, name) {
			continue
		}
		if args, err = mountReadOnly(args, filepath.Join(dir, name), "/"+name); err != nil {
			return nil, err
		}
	}
	return args, nil
}

func hostMounts(args []string) ([]string, error) {
	for _, dir := range HostDirs {
		var err error
		args, err = mountReadOnly(args, dir, dir) // Expose only allowlisted host paths.
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("host sandbox path: %w", err)
		}
	}
	return args, nil
}

// mountReadOnly shows source at target in the sandbox without write access.
// A symlink is recreated rather than followed, so that links such as a
// merged /usr's /bin -> usr/bin resolve inside the sandbox.
func mountReadOnly(args []string, source, target string) ([]string, error) {
	info, err := os.Lstat(source)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return append(args, "--ro-bind", source, target), nil
	}
	link, err := os.Readlink(source)
	if err != nil {
		return nil, err
	}
	return append(args, "--symlink", link, target), nil
}

func hostDirectory(dir string) (string, error) {
	if dir == "" {
		return "", errors.New("missing directory")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q is not a directory", dir)
	}
	return abs, nil
}

func namespaceInit(decoder *json.Decoder, monitor int) (int, error) {
	var status struct {
		PID       int    `json:"child-pid"`
		Namespace uint64 `json:"pid-namespace"`
	}
	if err := decoder.Decode(&status); err != nil {
		return -1, fmt.Errorf("read Bubblewrap namespace status: %w", err)
	}
	if status.PID <= 0 {
		return -1, errors.New("Bubblewrap reported no namespace init PID")
	}
	fd, err := unix.PidfdOpen(status.PID, 0)
	if errors.Is(err, unix.ESRCH) {
		return -1, nil // A short-lived sandbox can finish before we read its status.
	}
	if err != nil {
		return -1, fmt.Errorf("open PID descriptor for namespace init: %w", err)
	}
	// The numeric PID can be reused after a quick exit. Verify it is the
	// monitor's only child, or still in the reported namespace if reparented.
	proc := fmt.Sprintf("/proc/%d", status.PID)
	info, err := os.ReadFile(proc + "/status")
	if errors.Is(err, fs.ErrNotExist) {
		unix.Close(fd)
		return -1, nil
	}
	if err != nil {
		unix.Close(fd)
		return -1, fmt.Errorf("verify namespace init parent: %w", err)
	}
	if !strings.Contains(string(info), "\nPPid:\t"+strconv.Itoa(monitor)+"\n") {
		link, err := os.Readlink(proc + "/ns/pid")
		if err != nil || link != fmt.Sprintf("pid:[%d]", status.Namespace) {
			unix.Close(fd)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return -1, fmt.Errorf("verify namespace init PID namespace: %w", err)
			}
			return -1, nil
		}
	}
	return fd, nil
}

func killNamespace(cmd *exec.Cmd, fd int) error {
	if fd < 0 {
		return nil
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		cmd.Process.Kill() // Fall back to Bubblewrap's parent-death cleanup.
		return fmt.Errorf("kill sandbox namespace init: %w", err)
	}
	return nil
}

func waitNamespace(fd int) error {
	if fd < 0 {
		return nil
	}
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		_, err := unix.Poll(fds, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("wait for sandbox namespace init: %w", err)
		}
		if fds[0].Revents&(unix.POLLIN|unix.POLLHUP) == 0 {
			return fmt.Errorf("unexpected sandbox PID descriptor events: %#x", fds[0].Revents)
		}
		return nil
	}
}

const execErrorPrefix = "bwrap: execvp "

type stderrPrefix struct {
	text [len(execErrorPrefix)]byte
	n    int
}

func (p *stderrPrefix) Write(data []byte) (int, error) {
	p.n += copy(p.text[p.n:], data)
	return len(data), nil
}

func (p *stderrPrefix) isExecError() bool {
	return string(p.text[:p.n]) == execErrorPrefix
}
