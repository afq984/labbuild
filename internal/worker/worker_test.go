package worker_test

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/afq984/labbuild/internal/cas"
	"github.com/afq984/labbuild/internal/cgroup"
	"github.com/afq984/labbuild/internal/digest"
	"github.com/afq984/labbuild/internal/environment"
	"github.com/afq984/labbuild/internal/execution"
	"github.com/afq984/labbuild/internal/sandbox"
	"github.com/afq984/labbuild/internal/worker"
)

// skipWithoutSandbox skips the test unless Bubblewrap can create the
// namespaces that the sandbox needs.
func skipWithoutSandbox(t *testing.T) {
	t.Helper()
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skipf("Bubblewrap unavailable: %v", err)
	}
	probe := exec.CommandContext(t.Context(), bwrap, "--unshare-all", "--unshare-user",
		"--ro-bind-try", "/usr", "/usr", "--ro-bind-try", "/bin", "/bin",
		"--ro-bind-try", "/lib", "/lib", "--ro-bind-try", "/lib64", "/lib64",
		"--", "/bin/true")
	if output, err := probe.CombinedOutput(); err != nil {
		t.Skipf("Bubblewrap namespaces unavailable: %v (%s)", err, strings.TrimSpace(string(output)))
	}
}

// hostEnvironment runs actions on the host, like the default environment of
// a server.
var hostEnvironment = environment.Environment{Name: environment.HostName, Root: sandbox.HostRoot}

type testEnv struct {
	t         *testing.T
	store     *cas.DiskStore
	buildRoot string
	worker    *worker.Worker
}

// newEnv returns a worker with a fresh CAS and build root. Options adjust its
// configuration.
func newEnv(t *testing.T, options ...func(*worker.Config)) *testEnv {
	t.Helper()
	skipWithoutSandbox(t)
	dir := t.TempDir()
	store, err := cas.NewDiskStore(filepath.Join(dir, "cas"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	buildRoot := filepath.Join(dir, "build")
	cfg := worker.Config{
		Name:           "test-worker",
		Blobs:          store,
		BuildRoot:      buildRoot,
		Jobs:           2,
		DefaultTimeout: 20 * time.Second,
		MaxTimeout:     time.Minute,
	}
	for _, option := range options {
		option(&cfg)
	}
	w, err := worker.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return &testEnv{t: t, store: store, buildRoot: buildRoot, worker: w}
}

func (e *testEnv) putBytes(data []byte) *repb.Digest {
	e.t.Helper()
	d := digest.OfBytes(data)
	if err := e.store.Put(e.t.Context(), d, strings.NewReader(string(data))); err != nil {
		e.t.Fatal(err)
	}
	return d.Proto()
}

func (e *testEnv) putMessage(m proto.Message) *repb.Digest {
	e.t.Helper()
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.putBytes(data)
}

func (e *testEnv) read(d *repb.Digest) string {
	e.t.Helper()
	dg, err := digest.FromProto(d)
	if err != nil {
		e.t.Fatal(err)
	}
	r, err := e.store.Open(e.t.Context(), dg)
	if err != nil {
		e.t.Fatal(err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		e.t.Fatal(err)
	}
	return string(data)
}

// sh returns a command that runs script with /bin/sh.
func sh(script string) *repb.Command {
	return &repb.Command{Arguments: []string{"/bin/sh", "-c", script}}
}

// execute runs command on the input root, which may be nil.
func (e *testEnv) execute(command *repb.Command, root *repb.Directory, timeout time.Duration) (execution.Outcome, error) {
	e.t.Helper()
	if root == nil {
		root = &repb.Directory{}
	}
	action := &repb.Action{
		CommandDigest:   e.putMessage(command),
		InputRootDigest: e.putMessage(root),
	}
	if timeout != 0 {
		action.Timeout = durationpb.New(timeout)
	}
	return e.worker.Execute(e.t.Context(), execution.Request{
		Action:      action,
		Environment: hostEnvironment,
	})
}

// succeed is execute for actions that must run to completion.
func (e *testEnv) succeed(command *repb.Command, root *repb.Directory) *repb.ActionResult {
	e.t.Helper()
	outcome, err := e.execute(command, root, 0)
	if err != nil {
		e.t.Fatalf("Execute: %v", err)
	}
	if outcome.TimedOut || outcome.Result.GetExitCode() != 0 {
		e.t.Fatalf("Execute: exit code %d, timed out %v, stderr %q",
			outcome.Result.GetExitCode(), outcome.TimedOut, e.read(outcome.Result.GetStderrDigest()))
	}
	return outcome.Result
}

func (e *testEnv) wantBuildRootEmpty() {
	e.t.Helper()
	entries, err := os.ReadDir(e.buildRoot)
	if err != nil {
		e.t.Fatal(err)
	}
	if len(entries) > 0 {
		e.t.Errorf("build root still holds %d entries, e.g. %s", len(entries), entries[0].Name())
	}
}

func TestStdoutStderrAndExitCode(t *testing.T) {
	e := newEnv(t)
	outcome, err := e.execute(sh("echo out; echo err >&2; exit 3"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	result := outcome.Result
	if result.GetExitCode() != 3 || outcome.TimedOut {
		t.Errorf("exit code %d, timed out %v, want 3, false", result.GetExitCode(), outcome.TimedOut)
	}
	if got := e.read(result.GetStdoutDigest()); got != "out\n" {
		t.Errorf("stdout = %q", got)
	}
	if got := e.read(result.GetStderrDigest()); got != "err\n" {
		t.Errorf("stderr = %q", got)
	}
	meta := result.GetExecutionMetadata()
	if meta.GetWorker() != "test-worker" || meta.GetWorkerCompletedTimestamp() == nil || meta.GetExecutionStartTimestamp() == nil {
		t.Errorf("incomplete metadata: %v", meta)
	}
	e.wantBuildRootEmpty()
}

func TestOutputFileAndDirectory(t *testing.T) {
	e := newEnv(t)
	command := sh(`
		echo hello > out/file.txt
		echo '#!/bin/sh' > out/tool && chmod +x out/tool
		mkdir -p tree/sub
		echo a > tree/a
		echo b > tree/sub/b
		ln -s a tree/link
	`)
	command.OutputPaths = []string{"out/file.txt", "out/missing", "out/tool", "tree"}
	result := e.succeed(command, nil)

	files := map[string]*repb.OutputFile{}
	for _, f := range result.GetOutputFiles() {
		files[f.GetPath()] = f
	}
	if len(files) != 2 || e.read(files["out/file.txt"].GetDigest()) != "hello\n" || files["out/file.txt"].GetIsExecutable() {
		t.Errorf("output files = %v", result.GetOutputFiles())
	}
	if !files["out/tool"].GetIsExecutable() {
		t.Error("out/tool is not executable")
	}

	if len(result.GetOutputDirectories()) != 1 || result.GetOutputDirectories()[0].GetPath() != "tree" {
		t.Fatalf("output directories = %v", result.GetOutputDirectories())
	}
	tree := &repb.Tree{}
	readMessage(t, e, result.GetOutputDirectories()[0].GetTreeDigest(), tree)
	root := tree.GetRoot()
	if len(root.GetFiles()) != 1 || root.GetFiles()[0].GetName() != "a" || e.read(root.GetFiles()[0].GetDigest()) != "a\n" {
		t.Errorf("tree root files = %v", root.GetFiles())
	}
	if len(root.GetSymlinks()) != 1 || root.GetSymlinks()[0].GetName() != "link" || root.GetSymlinks()[0].GetTarget() != "a" {
		t.Errorf("tree root symlinks = %v", root.GetSymlinks())
	}
	if len(root.GetDirectories()) != 1 || len(tree.GetChildren()) != 1 {
		t.Fatalf("tree has directories %v, children %v", root.GetDirectories(), tree.GetChildren())
	}
	sub := tree.GetChildren()[0]
	if len(sub.GetFiles()) != 1 || sub.GetFiles()[0].GetName() != "b" || e.read(sub.GetFiles()[0].GetDigest()) != "b\n" {
		t.Errorf("subdirectory files = %v", sub.GetFiles())
	}
	e.wantBuildRootEmpty()
}

func readMessage(t *testing.T, e *testEnv, d *repb.Digest, m proto.Message) {
	t.Helper()
	if err := proto.Unmarshal([]byte(e.read(d)), m); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyOutputFields(t *testing.T) {
	e := newEnv(t)
	command := sh("mkdir -p dir && echo x > dir/x && echo y > y && ln -s y link")
	command.OutputFiles = []string{"y", "link"}
	command.OutputDirectories = []string{"dir"}
	result := e.succeed(command, nil)
	if len(result.GetOutputFiles()) != 1 || result.GetOutputFiles()[0].GetPath() != "y" {
		t.Errorf("output files = %v", result.GetOutputFiles())
	}
	if len(result.GetOutputDirectories()) != 1 || result.GetOutputDirectories()[0].GetPath() != "dir" {
		t.Errorf("output directories = %v", result.GetOutputDirectories())
	}
	if len(result.GetOutputFileSymlinks()) != 1 || result.GetOutputFileSymlinks()[0].GetPath() != "link" {
		t.Errorf("output file symlinks = %v", result.GetOutputFileSymlinks())
	}
}

func TestOutputsAreRelativeToWorkingDirectory(t *testing.T) {
	e := newEnv(t)
	command := sh("pwd > out")
	command.WorkingDirectory = "sub/dir"
	command.OutputPaths = []string{"out"}
	// The output's parent, which is the working directory, is not in the
	// input root and has to be created.
	result := e.succeed(command, nil)
	if len(result.GetOutputFiles()) != 1 || e.read(result.GetOutputFiles()[0].GetDigest()) != "/work/sub/dir\n" {
		t.Errorf("output files = %v", result.GetOutputFiles())
	}
}

func TestOutputsAreNotPrecreated(t *testing.T) {
	e := newEnv(t)
	// mkdir without -p fails if the worker created the directory already.
	command := sh("mkdir out/dir && touch out/file")
	command.OutputPaths = []string{"out/dir", "out/file"}
	result := e.succeed(command, nil)
	if len(result.GetOutputDirectories()) != 1 || len(result.GetOutputFiles()) != 1 {
		t.Errorf("result = %v", result)
	}
}

func TestAbsoluteOutputSymlinkIsRejected(t *testing.T) {
	e := newEnv(t)
	for _, test := range []struct {
		name   string
		script string
		output string
	}{
		{"output itself", "ln -s /etc/passwd link", "link"},
		{"inside an output directory", "mkdir d && ln -s /etc/passwd d/inner", "d"},
		{"deep inside an output directory", "mkdir -p d/e && ln -s /etc d/e/inner", "d"},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := sh(test.script)
			command.OutputPaths = []string{test.output}
			_, err := e.execute(command, nil, 0)
			if !errors.Is(err, execution.ErrInvalidOutput) {
				t.Errorf("Execute error = %v, want ErrInvalidOutput", err)
			}
		})
	}
	e.wantBuildRootEmpty()
}

func TestRelativeOutputSymlinkIsRecordedAsGiven(t *testing.T) {
	e := newEnv(t)
	command := sh("ln -s ../../etc/passwd link && mkdir d && ln -s ../../../etc/passwd d/inner && ln -s ../../../etc d/up")
	command.OutputPaths = []string{"link", "d"}
	result := e.succeed(command, nil)
	if len(result.GetOutputFiles()) != 0 {
		t.Errorf("output files = %v, want none", result.GetOutputFiles())
	}
	if links := result.GetOutputSymlinks(); len(links) != 1 || links[0].GetPath() != "link" || links[0].GetTarget() != "../../etc/passwd" {
		t.Errorf("output symlinks = %v", links)
	}
	tree := &repb.Tree{}
	readMessage(t, e, result.GetOutputDirectories()[0].GetTreeDigest(), tree)
	if len(tree.GetRoot().GetFiles()) != 0 || len(tree.GetRoot().GetSymlinks()) != 2 {
		t.Errorf("tree root = %v", tree.GetRoot())
	}
}

func TestOutputBehindEscapingSymlinkIsRejected(t *testing.T) {
	e := newEnv(t)
	// The worker created up as the parent of the output; replace it.
	command := sh("rmdir up && ln -s /etc up")
	command.OutputPaths = []string{"up/passwd"}
	_, err := e.execute(command, nil, 0)
	if !errors.Is(err, execution.ErrInvalidOutput) {
		t.Errorf("Execute error = %v, want ErrInvalidOutput", err)
	}
}

func TestLegacyOutputTypeMismatchIsRejected(t *testing.T) {
	e := newEnv(t)
	for _, test := range []struct {
		name    string
		command func() *repb.Command
	}{
		{"directory in output_files", func() *repb.Command {
			c := sh("mkdir d")
			c.OutputFiles = []string{"d"}
			return c
		}},
		{"file in output_directories", func() *repb.Command {
			c := sh("touch f")
			c.OutputDirectories = []string{"f"}
			return c
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := e.execute(test.command(), nil, 0)
			if !errors.Is(err, execution.ErrInvalidOutput) {
				t.Errorf("Execute error = %v, want ErrInvalidOutput", err)
			}
		})
	}
}

func TestOutputPathsAcceptAnyType(t *testing.T) {
	e := newEnv(t)
	// output_paths does not say what an output is, so nothing mismatches.
	command := sh("mkdir d && touch f")
	command.OutputPaths = []string{"d", "f"}
	result := e.succeed(command, nil)
	if len(result.GetOutputDirectories()) != 1 || len(result.GetOutputFiles()) != 1 {
		t.Errorf("result = %v", result)
	}
}

func TestLegacyFIFOIsNotAnOutput(t *testing.T) {
	e := newEnv(t)
	command := sh("mkfifo a b")
	command.OutputFiles = []string{"a"}
	command.OutputDirectories = []string{"b"}
	result := e.succeed(command, nil)
	if len(result.GetOutputFiles()) != 0 || len(result.GetOutputDirectories()) != 0 {
		t.Errorf("result = %v, want no outputs", result)
	}
}

func TestUnreadableOutputIsRejected(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads files whatever their mode")
	}
	e := newEnv(t)
	for _, test := range []struct {
		name   string
		script string
		output string
	}{
		{"file", "echo x > f && chmod 0 f", "f"},
		{"directory", "mkdir d && touch d/f && chmod 0 d", "d"},
		{"file in a directory", "mkdir d && touch d/f && chmod 0 d/f", "d"},
		{"behind an unreadable directory", "mkdir -p d && touch d/f && chmod 0 d", "d/f"},
	} {
		t.Run(test.name, func(t *testing.T) {
			command := sh(test.script)
			command.OutputPaths = []string{test.output}
			_, err := e.execute(command, nil, 0)
			if !errors.Is(err, execution.ErrInvalidOutput) {
				t.Errorf("Execute error = %v, want ErrInvalidOutput", err)
			}
		})
	}
	e.wantBuildRootEmpty()
}

func TestInvalidPathsAreRejected(t *testing.T) {
	e := newEnv(t)
	for _, test := range []struct {
		name    string
		command *repb.Command
	}{
		{"output with ..", &repb.Command{OutputPaths: []string{"a/../b"}}},
		{"output escaping", &repb.Command{OutputPaths: []string{"../b"}}},
		{"absolute output", &repb.Command{OutputPaths: []string{"/b"}}},
		{"output with empty component", &repb.Command{OutputPaths: []string{"a//b"}}},
		{"trailing slash", &repb.Command{OutputPaths: []string{"a/"}}},
		{"empty output", &repb.Command{OutputPaths: []string{""}}},
		{"legacy file with ..", &repb.Command{OutputFiles: []string{"../b"}}},
		{"legacy directory with ..", &repb.Command{OutputDirectories: []string{"a/../.."}}},
		{"working directory with ..", &repb.Command{WorkingDirectory: "../x"}},
		{"absolute working directory", &repb.Command{WorkingDirectory: "/x"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.command.Arguments = []string{"/bin/true"}
			if _, err := e.execute(test.command, nil, 0); !errors.Is(err, execution.ErrInvalidAction) {
				t.Errorf("Execute error = %v, want ErrInvalidAction", err)
			}
		})
	}
	e.wantBuildRootEmpty()
}

func TestPlatformMismatchIsRejected(t *testing.T) {
	e := newEnv(t)
	command := &repb.Command{
		Arguments: []string{"/bin/true"},
		Platform:  &repb.Platform{Properties: []*repb.Platform_Property{{Name: "os", Value: "linux"}}},
	}
	if _, err := e.execute(command, nil, 0); !errors.Is(err, execution.ErrInvalidAction) {
		t.Errorf("Execute error = %v, want ErrInvalidAction", err)
	}
}

func TestCommandWithoutArgumentsIsRejected(t *testing.T) {
	e := newEnv(t)
	if _, err := e.execute(&repb.Command{}, nil, 0); !errors.Is(err, execution.ErrInvalidAction) {
		t.Errorf("Execute error = %v, want ErrInvalidAction", err)
	}
}

func TestInputs(t *testing.T) {
	e := newEnv(t)
	script := e.putBytes([]byte("#!/bin/sh\necho ran\n"))
	data := e.putBytes([]byte("data\n"))
	sub := &repb.Directory{
		Files:    []*repb.FileNode{{Name: "data", Digest: data}},
		Symlinks: []*repb.SymlinkNode{{Name: "up", Target: "../data"}},
	}
	root := &repb.Directory{
		Files: []*repb.FileNode{
			{Name: "data", Digest: data},
			{Name: "tool.sh", Digest: script, IsExecutable: true},
		},
		Directories: []*repb.DirectoryNode{{Name: "sub", Digest: e.putMessage(sub)}},
	}
	command := sh(`./tool.sh > out && cat sub/up >> out && [ ! -x data ] && [ -L sub/up ]`)
	command.OutputPaths = []string{"out"}
	result := e.succeed(command, root)
	if got := e.read(result.GetOutputFiles()[0].GetDigest()); got != "ran\ndata\n" {
		t.Errorf("out = %q", got)
	}
}

func TestInvalidInputsAreRejected(t *testing.T) {
	e := newEnv(t)
	data := e.putBytes([]byte("data"))
	for _, test := range []struct {
		name string
		root *repb.Directory
	}{
		{"file with slash", &repb.Directory{Files: []*repb.FileNode{{Name: "a/b", Digest: data}}}},
		{"file named ..", &repb.Directory{Files: []*repb.FileNode{{Name: "..", Digest: data}}}},
		{"empty name", &repb.Directory{Files: []*repb.FileNode{{Name: "", Digest: data}}}},
		{"directory named ..", &repb.Directory{Directories: []*repb.DirectoryNode{{Name: "..", Digest: e.putMessage(&repb.Directory{})}}}},
		{"symlink named .", &repb.Directory{Symlinks: []*repb.SymlinkNode{{Name: ".", Target: "x"}}}},
		{"absolute symlink", &repb.Directory{Symlinks: []*repb.SymlinkNode{{Name: "l", Target: "/etc/passwd"}}}},
		{"symlink with NUL", &repb.Directory{Symlinks: []*repb.SymlinkNode{{Name: "l", Target: "a\x00b"}}}},
		{"empty symlink target", &repb.Directory{Symlinks: []*repb.SymlinkNode{{Name: "l"}}}},
		{"file digest is bad", &repb.Directory{Files: []*repb.FileNode{{Name: "f", Digest: &repb.Digest{Hash: "xyz"}}}}},
		{"duplicate files", &repb.Directory{Files: []*repb.FileNode{{Name: "a", Digest: data}, {Name: "a", Digest: data}}}},
		{"file and directory share a name", &repb.Directory{
			Files:       []*repb.FileNode{{Name: "a", Digest: data}},
			Directories: []*repb.DirectoryNode{{Name: "a", Digest: e.putMessage(&repb.Directory{})}},
		}},
		{"directory and symlink share a name", &repb.Directory{
			Directories: []*repb.DirectoryNode{{Name: "a", Digest: e.putMessage(&repb.Directory{})}},
			Symlinks:    []*repb.SymlinkNode{{Name: "a", Target: "x"}},
		}},
		{"duplicate names in a subdirectory", &repb.Directory{Directories: []*repb.DirectoryNode{{
			Name:   "sub",
			Digest: e.putMessage(&repb.Directory{Symlinks: []*repb.SymlinkNode{{Name: "a", Target: "x"}, {Name: "a", Target: "y"}}}),
		}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := e.execute(&repb.Command{Arguments: []string{"/bin/true"}}, test.root, 0)
			if !errors.Is(err, execution.ErrInvalidAction) {
				t.Errorf("Execute error = %v, want ErrInvalidAction", err)
			}
		})
	}
	e.wantBuildRootEmpty()
}

func TestMalformedMessagesAreRejected(t *testing.T) {
	e := newEnv(t)
	garbage := e.putBytes([]byte{0xff, 0xff, 0xff})
	tooLarge := &repb.Digest{Hash: digest.OfBytes(nil).Hash(), SizeBytes: 1 << 30}
	command := e.putMessage(&repb.Command{Arguments: []string{"/bin/true"}})
	root := e.putMessage(&repb.Directory{})
	for _, test := range []struct {
		name   string
		action *repb.Action
	}{
		{"undecodable directory", &repb.Action{CommandDigest: command, InputRootDigest: garbage}},
		{"undecodable command", &repb.Action{CommandDigest: garbage, InputRootDigest: root}},
		{"directory too large", &repb.Action{CommandDigest: command, InputRootDigest: tooLarge}},
		{"command too large", &repb.Action{CommandDigest: tooLarge, InputRootDigest: root}},
		{"bad command digest", &repb.Action{CommandDigest: &repb.Digest{Hash: "xyz"}, InputRootDigest: root}},
		{"no input root digest", &repb.Action{CommandDigest: command}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := e.worker.Execute(t.Context(), execution.Request{
				Action:      test.action,
				Environment: hostEnvironment,
			})
			if !errors.Is(err, execution.ErrInvalidAction) {
				t.Errorf("Execute error = %v, want ErrInvalidAction", err)
			}
		})
	}
}

func TestActionCannotChangeInputBlobs(t *testing.T) {
	e := newEnv(t)
	content := []byte("precious\n")
	d := e.putBytes(content)
	root := &repb.Directory{Files: []*repb.FileNode{{Name: "input", Digest: d}}}
	e.succeed(sh("chmod u+w input && echo tampered > input && chmod u+w . && rm input && echo again > input"), root)
	if got := e.read(d); got != string(content) {
		t.Errorf("blob now holds %q", got)
	}
	// The blob is still usable for the next action.
	command := sh("cat input > out")
	command.OutputPaths = []string{"out"}
	result := e.succeed(command, root)
	if got := e.read(result.GetOutputFiles()[0].GetDigest()); got != string(content) {
		t.Errorf("second action read %q", got)
	}
}

func TestInputOverwriteInPlaceDoesNotChangeBlob(t *testing.T) {
	e := newEnv(t)
	d := e.putBytes([]byte("precious\n"))
	root := &repb.Directory{Files: []*repb.FileNode{{Name: "input", Digest: d}}}
	// Truncating and writing, rather than replacing, is what would reach a
	// hard-linked blob.
	e.succeed(sh("chmod u+w input && echo tampered > input && cat input > out"), root)
	if got := e.read(d); got != "precious\n" {
		t.Errorf("blob now holds %q", got)
	}
}

func TestMissingBlobsAreAllListed(t *testing.T) {
	e := newEnv(t)
	present := e.putBytes([]byte("present"))
	absent1 := digest.OfBytes([]byte("absent one"))
	absent2 := digest.OfBytes([]byte("absent two"))
	absent3 := digest.OfBytes([]byte("absent three"))
	missingDir := &repb.Directory{Files: []*repb.FileNode{{Name: "deep", Digest: absent3.Proto()}}}
	missingDirDigest := digest.OfBytes([]byte("never stored directory"))
	root := &repb.Directory{
		Files: []*repb.FileNode{
			{Name: "present", Digest: present},
			{Name: "one", Digest: absent1.Proto()},
			{Name: "two", Digest: absent2.Proto()},
		},
		Directories: []*repb.DirectoryNode{
			{Name: "sub", Digest: e.putMessage(missingDir)},
			{Name: "gone", Digest: missingDirDigest.Proto()},
		},
	}
	_, err := e.execute(&repb.Command{Arguments: []string{"/bin/true"}}, root, 0)
	var missing *execution.MissingBlobsError
	if !errors.As(err, &missing) {
		t.Fatalf("Execute error = %v, want MissingBlobsError", err)
	}
	got := map[digest.Digest]bool{}
	for _, d := range missing.Digests {
		got[d] = true
	}
	if len(missing.Digests) != 4 || !got[absent1] || !got[absent2] || !got[absent3] || !got[missingDirDigest] {
		t.Errorf("missing = %v", missing.Digests)
	}
	e.wantBuildRootEmpty()
}

func TestMissingCommand(t *testing.T) {
	e := newEnv(t)
	command := digest.OfBytes([]byte("no such command"))
	_, err := e.worker.Execute(t.Context(), execution.Request{
		Action:      &repb.Action{CommandDigest: command.Proto(), InputRootDigest: e.putMessage(&repb.Directory{})},
		Environment: hostEnvironment,
	})
	var missing *execution.MissingBlobsError
	if !errors.As(err, &missing) || len(missing.Digests) != 1 || missing.Digests[0] != command {
		t.Errorf("Execute error = %v", err)
	}
}

func TestTimeout(t *testing.T) {
	e := newEnv(t)
	command := sh("echo started; echo partial > out; sleep 60")
	command.OutputPaths = []string{"out"}
	outcome, err := e.execute(command, nil, 500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.TimedOut {
		t.Error("TimedOut = false")
	}
	if got := e.read(outcome.Result.GetStdoutDigest()); got != "started\n" {
		t.Errorf("stdout = %q", got)
	}
	if len(outcome.Result.GetOutputFiles()) != 1 {
		t.Errorf("output files = %v", outcome.Result.GetOutputFiles())
	}
	e.wantBuildRootEmpty()
}

func TestTimeoutIsChecked(t *testing.T) {
	e := newEnv(t) // The maximum timeout is a minute.
	for _, timeout := range []time.Duration{time.Minute + time.Second, -time.Second} {
		_, err := e.execute(&repb.Command{Arguments: []string{"/bin/true"}}, nil, timeout)
		if !errors.Is(err, execution.ErrInvalidAction) {
			t.Errorf("Execute with timeout %v: error = %v, want ErrInvalidAction", timeout, err)
		}
	}
	e.wantBuildRootEmpty()
	// The maximum itself is fine.
	if _, err := e.execute(&repb.Command{Arguments: []string{"/bin/true"}}, nil, time.Minute); err != nil {
		t.Errorf("Execute with the maximum timeout: %v", err)
	}
}

func TestFIFOOutputDoesNotBlock(t *testing.T) {
	e := newEnv(t)
	command := sh("mkfifo fifo && mkdir d && mkfifo d/inner && echo ok > d/file")
	command.OutputPaths = []string{"fifo", "d"}
	done := make(chan *repb.ActionResult, 1)
	go func() { done <- e.succeed(command, nil) }()
	select {
	case result := <-done:
		if len(result.GetOutputFiles()) != 0 {
			t.Errorf("output files = %v", result.GetOutputFiles())
		}
		tree := &repb.Tree{}
		readMessage(t, e, result.GetOutputDirectories()[0].GetTreeDigest(), tree)
		if files := tree.GetRoot().GetFiles(); len(files) != 1 || files[0].GetName() != "file" {
			t.Errorf("tree files = %v", files)
		}
	case <-time.After(time.Minute):
		t.Fatal("collecting outputs hangs on a FIFO")
	}
}

func TestUnreadableDirectoryIsCleanedUp(t *testing.T) {
	e := newEnv(t)
	e.succeed(sh("mkdir -p a/b && touch a/b/f && chmod 0 a/b && chmod 0 a"), nil)
	e.wantBuildRootEmpty()
}

func TestTmpIsPrivateAndWorkIsMounted(t *testing.T) {
	e := newEnv(t)
	command := sh("echo x > /tmp/file && cat /tmp/file > out && pwd >> out")
	command.OutputPaths = []string{"out"}
	result := e.succeed(command, nil)
	if got := e.read(result.GetOutputFiles()[0].GetDigest()); got != "x\n/work\n" {
		t.Errorf("out = %q", got)
	}
}

func TestEnvironmentVariables(t *testing.T) {
	e := newEnv(t)
	command := sh(`echo "$GREETING" > out; echo "${HOME-unset}" >> out`)
	command.EnvironmentVariables = []*repb.Command_EnvironmentVariable{{Name: "GREETING", Value: "hi"}}
	command.OutputPaths = []string{"out"}
	result := e.succeed(command, nil)
	if got := e.read(result.GetOutputFiles()[0].GetDigest()); got != "hi\nunset\n" {
		t.Errorf("out = %q", got)
	}
}

func TestRunsOnTheEnvironmentsRoot(t *testing.T) {
	e := newEnv(t)
	// The host has /bin/true, an empty root filesystem does not.
	outcome, err := e.worker.Execute(t.Context(), execution.Request{
		Action: &repb.Action{
			CommandDigest:   e.putMessage(&repb.Command{Arguments: []string{"/bin/true"}}),
			InputRootDigest: e.putMessage(&repb.Directory{}),
		},
		Environment: environment.Environment{Name: "empty", Root: sandbox.Root(t.TempDir())},
	})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Result.GetExitCode() == 0 {
		t.Error("/bin/true ran in an empty root filesystem")
	}
	if stderr := e.read(outcome.Result.GetStderrDigest()); !strings.Contains(stderr, "/bin/true") {
		t.Errorf("stderr = %q, want a diagnostic about /bin/true", stderr)
	}
}

func TestNewRemovesAbandonedBuildDirectories(t *testing.T) {
	dir := t.TempDir()
	store, err := cas.NewDiskStore(filepath.Join(dir, "cas"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	buildRoot := filepath.Join(dir, "build")
	leftover := filepath.Join(buildRoot, "action-1", "work", "locked")
	if err := os.MkdirAll(leftover, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(leftover, 0); err != nil {
		t.Fatal(err)
	}
	_, err = worker.New(worker.Config{Blobs: store, BuildRoot: buildRoot, Jobs: 1, DefaultTimeout: time.Second, MaxTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(buildRoot); len(entries) != 0 {
		t.Errorf("build root holds %d entries", len(entries))
	}
}

// executeWithPlatform runs a trivial command in an action with the given
// platform properties, given as name and value pairs.
func (e *testEnv) executeWithPlatform(nameValues ...string) (execution.Outcome, error) {
	e.t.Helper()
	platform := &repb.Platform{}
	for i := 0; i < len(nameValues); i += 2 {
		platform.Properties = append(platform.Properties, &repb.Platform_Property{Name: nameValues[i], Value: nameValues[i+1]})
	}
	return e.worker.Execute(e.t.Context(), execution.Request{
		Action: &repb.Action{
			CommandDigest:   e.putMessage(&repb.Command{Arguments: []string{"/bin/true"}}),
			InputRootDigest: e.putMessage(&repb.Directory{}),
			Platform:        platform,
		},
		Environment: hostEnvironment,
	})
}

func TestResourceRequestsWithinLimitsRun(t *testing.T) {
	e := newEnv(t) // Two jobs, no resource limits.
	// Without limits there is nothing to compare memory with.
	outcome, err := e.executeWithPlatform("resources:cpu", "2", "resources:memory", "1000000")
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Result.GetExitCode() != 0 {
		t.Errorf("exit code = %d, want 0", outcome.Result.GetExitCode())
	}
}

func TestInvalidResourceRequestsAreRejected(t *testing.T) {
	// Only the request is checked, so the cgroup root is never used.
	e := newEnv(t, func(cfg *worker.Config) {
		cfg.Cgroups = &cgroup.Root{}
		cfg.ActionMemory = 64 << 20
		cfg.ActionPids = 1000
	})
	tests := []struct {
		name       string
		properties []string
		want       string
	}{
		{"cpu above jobs", []string{"resources:cpu", "3"}, "--jobs"},
		{"memory above the limit", []string{"resources:memory", "65"}, "--action-memory"},
		{"cpu zero", []string{"resources:cpu", "0"}, "not a positive integer"},
		{"cpu negative", []string{"resources:cpu", "-1"}, "not a positive integer"},
		{"cpu signed", []string{"resources:cpu", "+1"}, "not a positive integer"},
		{"cpu fractional", []string{"resources:cpu", "1.5"}, "not a positive integer"},
		{"memory empty", []string{"resources:memory", ""}, "not a positive integer"},
		{"memory with unit", []string{"resources:memory", "64MiB"}, "not a positive integer"},
		{"memory overflow", []string{"resources:memory", "99999999999999999999"}, "not a positive integer"},
		{"cpu twice", []string{"resources:cpu", "1", "resources:cpu", "1"}, "more than once"},
		{"memory twice", []string{"resources:memory", "1", "resources:memory", "1"}, "more than once"},
		{"unknown resource", []string{"resources:gpu", "1"}, "resources:gpu"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := e.executeWithPlatform(tt.properties...)
			if !errors.Is(err, execution.ErrInvalidAction) || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Execute error = %v, want an invalid action mentioning %q", err, tt.want)
			}
		})
	}
	e.wantBuildRootEmpty()
}
