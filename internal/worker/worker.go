// Package worker runs actions on the local host. It implements
// execution.Executor: it builds a fresh directory for each action,
// materialises the input root there, runs the command in a sandbox, and
// uploads what the command produced.
//
// The package is where rules 4 and 5 of docs/design/cache-integrity.md are
// enforced: inputs are copies of CAS blobs, never links, and outputs are read
// only after the action is gone, without following symlinks out of the build
// directory.
package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/afq984/labbuild/internal/cas"
	"github.com/afq984/labbuild/internal/cgroup"
	"github.com/afq984/labbuild/internal/digest"
	"github.com/afq984/labbuild/internal/environment"
	"github.com/afq984/labbuild/internal/execution"
	"github.com/afq984/labbuild/internal/sandbox"
)

// Config says how a Worker runs actions.
type Config struct {
	// Name identifies the worker in the metadata of its results.
	Name string

	// Blobs is the CAS that inputs come from and outputs go to.
	Blobs *cas.DiskStore

	// BuildRoot is the directory that holds the build directories. It must
	// be on the same filesystem as the CAS, so that input files can be
	// reflinked. New removes everything in it, so it must not be shared.
	BuildRoot string

	// Jobs is the number of actions that may run at once.
	Jobs int

	// DefaultTimeout applies to actions that do not set a timeout, and
	// actions that ask for more than MaxTimeout are rejected.
	DefaultTimeout, MaxTimeout time.Duration

	// Cgroups, if set, gives each action its own cgroup, limited to
	// ActionMemory bytes of memory and ActionPids processes and threads.
	// Without it, actions run without resource limits. The limits are
	// not part of the action's identity: an action that hits one fails,
	// and failed results are never cached (rule 6).
	Cgroups      *cgroup.Root
	ActionMemory int64
	ActionPids   int64

	// Logger receives debug messages. Nil discards them.
	Logger *slog.Logger
}

// A Worker is an execution.Executor that runs actions in local sandboxes.
type Worker struct {
	cfg   Config
	slots chan struct{}
}

var _ execution.Executor = (*Worker)(nil)

// New returns a Worker. It creates the build root and removes the build
// directories that an earlier process left behind.
func New(cfg Config) (*Worker, error) {
	switch {
	case cfg.Blobs == nil:
		return nil, errors.New("worker: no CAS")
	case cfg.BuildRoot == "":
		return nil, errors.New("worker: no build root")
	case cfg.Jobs < 1:
		return nil, fmt.Errorf("worker: jobs is %d, want at least 1", cfg.Jobs)
	case cfg.DefaultTimeout <= 0 || cfg.MaxTimeout < cfg.DefaultTimeout:
		return nil, errors.New("worker: want 0 < default timeout <= max timeout")
	case cfg.Cgroups != nil && (cfg.ActionMemory < 1 || cfg.ActionPids < 1):
		return nil, errors.New("worker: cgroups need a memory limit and a pids limit of at least 1")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if err := os.MkdirAll(cfg.BuildRoot, 0o755); err != nil {
		return nil, fmt.Errorf("create build root: %w", err)
	}
	entries, err := os.ReadDir(cfg.BuildRoot)
	if err != nil {
		return nil, fmt.Errorf("list build root: %w", err)
	}
	for _, entry := range entries {
		if err := removeAll(filepath.Join(cfg.BuildRoot, entry.Name())); err != nil {
			return nil, fmt.Errorf("remove abandoned build directory: %w", err)
		}
	}
	return &Worker{cfg: cfg, slots: make(chan struct{}, cfg.Jobs)}, nil
}

// Execute runs one action. It returns an error only if the action could not
// be run; whatever the action did, including failing, is in the Outcome.
func (w *Worker) Execute(ctx context.Context, req execution.Request) (execution.Outcome, error) {
	// Check before queueing: a request that can never run should not wait
	// for a slot.
	timeout, err := w.timeout(req.Action)
	if err != nil {
		return execution.Outcome{}, err
	}
	if err := w.checkResources(req.Action); err != nil {
		return execution.Outcome{}, err
	}
	queued := time.Now()
	select {
	case w.slots <- struct{}{}:
		defer func() { <-w.slots }()
	case <-ctx.Done():
		return execution.Outcome{}, ctx.Err()
	}
	meta := &repb.ExecutedActionMetadata{
		Worker:               w.cfg.Name,
		QueuedTimestamp:      timestamppb.New(queued),
		WorkerStartTimestamp: timestamppb.Now(),
	}

	command, err := w.readCommand(ctx, req.Action)
	if err != nil {
		return execution.Outcome{}, err
	}
	if err := checkCommand(command, req.Action); err != nil {
		return execution.Outcome{}, err
	}
	outputs, err := newOutputSpec(command)
	if err != nil {
		return execution.Outcome{}, err
	}
	if req.Environment.Name != environment.HostName {
		return execution.Outcome{}, fmt.Errorf("unsupported environment %q: only %q exists for now", req.Environment.Name, environment.HostName)
	}

	build, err := newBuildDir(w.cfg.BuildRoot)
	if err != nil {
		return execution.Outcome{}, err
	}
	defer build.remove()

	meta.InputFetchStartTimestamp = timestamppb.Now()
	if err := w.materialize(ctx, req.Action.GetInputRootDigest(), build.work); err != nil {
		return execution.Outcome{}, err
	}
	if err := outputs.createParents(build.work); err != nil {
		return execution.Outcome{}, err
	}
	meta.InputFetchCompletedTimestamp = timestamppb.Now()

	meta.ExecutionStartTimestamp = timestamppb.Now()
	run, message, err := w.runSandbox(ctx, sandbox.Spec{
		Args:    command.GetArguments(),
		Env:     environ(command),
		Root:    sandbox.HostRoot,
		WorkDir: build.work,
		Dir:     command.GetWorkingDirectory(),
		Stdout:  build.stdout,
		Stderr:  build.stderr,
		Timeout: timeout,
	})
	if err != nil {
		return execution.Outcome{}, fmt.Errorf("run the action: %w", err)
	}
	meta.ExecutionCompletedTimestamp = timestamppb.Now()

	// Run returns only when every process of the action is gone, so the
	// build directory no longer changes under us.
	result := &repb.ActionResult{ExitCode: int32(run.ExitCode), ExecutionMetadata: meta}
	if err := w.collectOutputs(ctx, build.work, outputs, result); err != nil {
		return execution.Outcome{}, err
	}
	if result.StdoutDigest, err = w.upload(ctx, build.stdout); err != nil {
		return execution.Outcome{}, fmt.Errorf("upload stdout: %w", err)
	}
	if result.StderrDigest, err = w.upload(ctx, build.stderr); err != nil {
		return execution.Outcome{}, fmt.Errorf("upload stderr: %w", err)
	}
	meta.WorkerCompletedTimestamp = timestamppb.Now()
	return execution.Outcome{Result: result, TimedOut: run.TimedOut, Message: message}, nil
}

// runSandbox runs the spec in a cgroup of its own, if the worker has cgroups.
// The message is non-empty if the action was killed for using too much
// memory.
func (w *Worker) runSandbox(ctx context.Context, spec sandbox.Spec) (result sandbox.Result, message string, err error) {
	if w.cfg.Cgroups == nil {
		result, err = sandbox.Run(ctx, spec)
		return result, "", err
	}
	group, err := w.cfg.Cgroups.NewGroup(cgroup.Limits{Memory: w.cfg.ActionMemory, Pids: w.cfg.ActionPids})
	if err != nil {
		return sandbox.Result{}, "", fmt.Errorf("create the action's cgroup: %w", err)
	}
	spec.Cgroup = group.File()
	result, runErr := sandbox.Run(ctx, spec)
	// Close even if the run failed: it kills whatever is left and removes
	// the cgroup.
	stats, closeErr := group.Close()
	if closeErr != nil {
		return sandbox.Result{}, "", errors.Join(runErr, closeErr)
	}
	w.cfg.Logger.Debug("action finished", "peak_memory", stats.PeakMemory, "oom_kills", stats.OOMKills)
	if stats.OOMKills == 0 {
		return result, "", runErr
	}
	// The OOM killer kills the whole cgroup, Bubblewrap included, so the
	// sandbox may have no exit status to report. That is the action's
	// doing, not a worker error, unless the caller gave up on it.
	if runErr != nil {
		if ctx.Err() != nil {
			return sandbox.Result{}, "", runErr
		}
		result = sandbox.Result{ExitCode: 128 + int(unix.SIGKILL)}
	}
	if stats.LimitOOMs > 0 {
		message = fmt.Sprintf("the action exceeded its memory limit of %s and was killed", formatSize(w.cfg.ActionMemory))
	} else {
		message = "the action was killed because the memory shared by all running actions ran out"
	}
	return result, message, nil
}

// formatSize writes n bytes in the largest binary unit that divides it,
// for example "16 GiB".
func formatSize(n int64) string {
	for _, unit := range []struct {
		name string
		size int64
	}{{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}} {
		if n%unit.size == 0 {
			return fmt.Sprintf("%d %s", n/unit.size, unit.name)
		}
	}
	return fmt.Sprintf("%d bytes", n)
}

func (w *Worker) readCommand(ctx context.Context, action *repb.Action) (*repb.Command, error) {
	d, err := digest.FromProto(action.GetCommandDigest())
	if err != nil {
		return nil, invalidAction(fmt.Errorf("command digest: %w", err))
	}
	command := &repb.Command{}
	if err := w.readMessage(ctx, d, command); err != nil {
		if errors.Is(err, cas.ErrNotFound) {
			return nil, &execution.MissingBlobsError{Digests: []digest.Digest{d}}
		}
		return nil, fmt.Errorf("read command: %w", err)
	}
	return command, nil
}

// maxMessageSize bounds the messages read into memory. Commands and
// directories are far smaller; the limit only stops a bogus digest from
// asking for gigabytes.
const maxMessageSize = 64 << 20

func (w *Worker) readMessage(ctx context.Context, d digest.Digest, msg proto.Message) error {
	if d.Size() > maxMessageSize {
		return invalidAction(fmt.Errorf("message %v is too large", d))
	}
	r, err := w.cfg.Blobs.Open(ctx, d)
	if err != nil {
		return err
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("read %v: %w", d, err)
	}
	if err := proto.Unmarshal(data, msg); err != nil {
		return invalidAction(fmt.Errorf("decode %v: %w", d, err))
	}
	return nil
}

// checkCommand rejects commands that ask for something other than what the
// action's platform selected, and paths that could leave the build directory.
func checkCommand(command *repb.Command, action *repb.Action) error {
	if p := command.GetPlatform(); len(p.GetProperties()) > 0 && !proto.Equal(p, action.GetPlatform()) {
		return invalidAction(errors.New("the command's platform differs from the action's"))
	}
	if len(command.GetArguments()) == 0 {
		return invalidAction(errors.New("the command has no arguments"))
	}
	if err := checkRelativePath(command.GetWorkingDirectory(), true); err != nil {
		return invalidAction(fmt.Errorf("working directory: %w", err))
	}
	return nil
}

func environ(command *repb.Command) []string {
	var env []string
	for _, v := range command.GetEnvironmentVariables() {
		env = append(env, v.GetName()+"="+v.GetValue())
	}
	return env
}

// timeout returns how long the action may run. An action that asks for more
// than the maximum is rejected instead of capped; the API says: "if the
// client does specify a timeout that is longer than the server's maximum
// timeout, the server MUST reject the request."
func (w *Worker) timeout(action *repb.Action) (time.Duration, error) {
	requested := action.GetTimeout().AsDuration()
	switch {
	case requested < 0:
		return 0, invalidAction(fmt.Errorf("negative timeout %v", requested))
	case requested > w.cfg.MaxTimeout:
		return 0, invalidAction(fmt.Errorf("timeout %v is longer than the maximum of %v", requested, w.cfg.MaxTimeout))
	case requested == 0:
		return w.cfg.DefaultTimeout, nil
	}
	return requested, nil
}

// invalidAction marks err as the fault of the action. Use it only for
// problems that no retry can fix.
func invalidAction(err error) error {
	return fmt.Errorf("%w: %w", execution.ErrInvalidAction, err)
}

// upload stores the contents of f in the CAS, hashing and uploading through
// the same descriptor (rule 5). Put verifies the digest again.
func (w *Worker) upload(ctx context.Context, f *os.File) (*repb.Digest, error) {
	// The sandbox wrote stdout and stderr through this descriptor, so its
	// offset is at the end.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind %s: %w", f.Name(), err)
	}
	hasher := digest.NewHasher()
	if _, err := io.Copy(hasher, f); err != nil {
		return nil, fmt.Errorf("hash %s: %w", f.Name(), err)
	}
	d := hasher.Digest()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("rewind %s: %w", f.Name(), err)
	}
	if err := w.cfg.Blobs.Put(ctx, d, f); err != nil {
		return nil, err
	}
	return d.Proto(), nil
}

// digestOf returns the digest of the serialised message.
func digestOf(msg proto.Message) (digest.Digest, error) {
	data, err := marshal(msg)
	return digest.OfBytes(data), err
}

// uploadMessage stores a serialised message and returns its digest.
func (w *Worker) uploadMessage(ctx context.Context, msg proto.Message) (digest.Digest, error) {
	data, err := marshal(msg)
	if err != nil {
		return digest.Digest{}, err
	}
	d := digest.OfBytes(data)
	return d, w.cfg.Blobs.Put(ctx, d, bytes.NewReader(data))
}

// marshal serialises deterministically, so that equal messages have equal
// digests.
func marshal(msg proto.Message) ([]byte, error) {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("encode message: %w", err)
	}
	return data, nil
}
