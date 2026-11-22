package sandbox_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/afq984/labbuild/internal/sandbox"
)

func hostSpec(t *testing.T, args ...string) sandbox.Spec {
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
		message := strings.TrimSpace(string(output))
		if strings.Contains(message, "unprivileged user namespace") ||
			strings.Contains(message, "non-privileged user namespace") ||
			strings.Contains(message, "Creating new namespace failed") ||
			strings.Contains(message, "No permissions to create a new namespace") {
			t.Skipf("Bubblewrap namespaces unavailable: %s", message)
		}
		t.Fatalf("probe Bubblewrap: %v (%s)", err, message)
	}
	return sandbox.Spec{
		Args:    args,
		Root:    sandbox.HostRoot,
		WorkDir: t.TempDir(),
		Stdout:  createLog(t),
		Stderr:  createLog(t),
		Timeout: 5 * time.Second,
	}
}

func createLog(t *testing.T) *os.File {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "output-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	return file
}

func readFile(t *testing.T, name string) string {
	t.Helper()
	contents, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}

func run(t *testing.T, spec sandbox.Spec, want sandbox.Result) {
	t.Helper()
	got, err := sandbox.Run(t.Context(), spec)
	if err != nil || got != want {
		t.Fatalf("Run = (%+v, %v), want (%+v, nil); stderr: %s",
			got, err, want, readFile(t, spec.Stderr.Name()))
	}
}

func TestCommandStatus(t *testing.T) {
	for _, test := range []struct {
		name   string
		script string
		code   int
	}{
		{"exit", "printf stdout; printf stderr >&2; exit 17", 17},
		{"exit 127", "exit 127", 127},
		{"signal", "kill -TERM $$", 143},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := hostSpec(t, "sh", "-c", test.script)
			spec.Env = []string{"PATH=/bin:/usr/bin"}
			run(t, spec, sandbox.Result{ExitCode: test.code})
			if test.name == "exit" {
				if got := readFile(t, spec.Stdout.Name()); got != "stdout" {
					t.Errorf("stdout = %q", got)
				}
				if got := readFile(t, spec.Stderr.Name()); got != "stderr" {
					t.Errorf("stderr = %q", got)
				}
			}
		})
	}
}

func TestLaunchError(t *testing.T) {
	for _, command := range []string{"does-not-exist", "not-executable"} {
		t.Run(command, func(t *testing.T) {
			spec := hostSpec(t, "/work/"+command)
			if err := os.WriteFile(filepath.Join(spec.WorkDir, "not-executable"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := sandbox.Run(t.Context(), spec)
			stderr := readFile(t, spec.Stderr.Name())
			if err != nil || got.ExitCode <= 0 || got.TimedOut || !strings.Contains(stderr, spec.Args[0]) {
				t.Fatalf("Run = (%+v, %v), want a nonzero result with a Bubblewrap diagnostic; stderr: %q",
					got, err, stderr)
			}
		})
	}
}

func TestSetupError(t *testing.T) {
	spec := hostSpec(t, "/bin/true")
	spec.Dir = "does-not-exist"
	if result, err := sandbox.Run(t.Context(), spec); err == nil {
		t.Fatalf("Run = (%+v, nil), want a setup error for missing working directory", result)
	}
}

func TestEnvironment(t *testing.T) {
	t.Setenv("LABBUILD_TEST_INHERITED", "should be absent")
	for _, test := range []struct {
		name string
		dir  string
		env  []string
		want []string
	}{
		{"empty", "", nil, []string{"PWD=/work"}},
		{"provided", "subdir", []string{"PATH=/usr/bin", "EMPTY=", "VALUE=one=two"},
			[]string{"EMPTY=", "PATH=/usr/bin", "PWD=/work/subdir", "VALUE=one=two"}},
		{"custom PWD", "subdir", []string{"PWD=provided by the caller"}, []string{"PWD=/work/subdir"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := hostSpec(t, "env")
			spec.Env = test.env
			spec.Dir = test.dir
			if spec.Dir != "" {
				if err := os.Mkdir(filepath.Join(spec.WorkDir, spec.Dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			run(t, spec, sandbox.Result{})
			got := strings.Split(strings.TrimSuffix(readFile(t, spec.Stdout.Name()), "\n"), "\n")
			slices.Sort(got)
			if !slices.Equal(got, test.want) {
				t.Errorf("environment = %q, want %q", got, test.want)
			}
		})
	}
}

func TestFilesystem(t *testing.T) {
	hidden := t.TempDir()
	spec := hostSpec(t, "sh", "-ec", `
		test "$(pwd)" = /work/subdir
		printf output > output
		printf temp > /tmp/action-file
		if touch /labbuild-test-root-file 2>/dev/null; then exit 1; fi
		for p in /home /root /var /srv /mnt /run "$1"; do test ! -e "$p"; done
	`, "sh", hidden)
	spec.Dir = "subdir"
	if err := os.Mkdir(filepath.Join(spec.WorkDir, spec.Dir), 0o755); err != nil {
		t.Fatal(err)
	}
	run(t, spec, sandbox.Result{})
	if got := readFile(t, filepath.Join(spec.WorkDir, spec.Dir, "output")); got != "output" {
		t.Errorf("work directory output = %q", got)
	}
	spec.Args = []string{"sh", "-c", "test ! -e /tmp/action-file"}
	run(t, spec, sandbox.Result{})
}

func TestNoNetwork(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := fmt.Sprint(listener.Addr().(*net.TCPAddr).Port)
	spec := hostSpec(t, "bash", "-ec", `
		test "$(awk -F: 'NR > 2 {gsub(/ /, "", $1); print $1}' /proc/net/dev)" = lo
		if (: > /dev/tcp/127.0.0.1/"$1") 2>/dev/null; then exit 1; fi
	`, "bash", port)
	run(t, spec, sandbox.Result{})
}

func detachedProcess(t *testing.T, tail string) (sandbox.Spec, string) {
	t.Helper()
	marker := "labbuild-detached-" + filepath.Base(filepath.Dir(t.TempDir()))
	spec := hostSpec(t, "sh", "-ec", `
		mkfifo ready
		setsid bash -c 'printf "ready\n" > ready; exec -a "$1" sleep 300' bash "$1" &
		read -r line < ready
		printf '%s\n' "$line"
		`+tail, "sh", marker)
	return spec, marker
}

func requireGone(t *testing.T, marker string) {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name()[0] < '0' || entry.Name()[0] > '9' {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for arg := range strings.SplitSeq(string(cmdline), "\x00") {
			if arg == marker {
				t.Errorf("detached process %s survived Run", entry.Name())
			}
		}
	}
}

func TestDetachedProcessTeardown(t *testing.T) {
	t.Run("exit", func(t *testing.T) {
		spec, marker := detachedProcess(t, "exit 29")
		run(t, spec, sandbox.Result{ExitCode: 29})
		if got := readFile(t, spec.Stdout.Name()); got != "ready\n" {
			t.Fatalf("detached process readiness = %q", got)
		}
		requireGone(t, marker)
	})
	t.Run("timeout", func(t *testing.T) {
		spec, marker := detachedProcess(t, "wait")
		spec.Timeout = 2 * time.Second
		run(t, spec, sandbox.Result{ExitCode: 137, TimedOut: true})
		if got := readFile(t, spec.Stdout.Name()); got != "ready\n" {
			t.Fatalf("detached process readiness = %q", got)
		}
		requireGone(t, marker)
	})
	t.Run("cancellation", func(t *testing.T) {
		spec, marker := detachedProcess(t, "wait")
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		spec.Stdout = writer
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := sandbox.Run(ctx, spec)
			writer.Close()
			done <- err
		}()
		line, readErr := bufio.NewReader(reader).ReadString('\n')
		cancel()
		if err := <-done; readErr != nil || line != "ready\n" || !errors.Is(err, context.Canceled) {
			t.Fatalf("readiness = (%q, %v), Run error = %v", line, readErr, err)
		}
		requireGone(t, marker)
	})
}

func TestInvalidDir(t *testing.T) {
	for _, dir := range []string{"/", "/work/subdir", "..", "a/../b", "a/..", "a/\x00b"} {
		spec := sandbox.Spec{Args: []string{"true"}, Dir: dir, Root: sandbox.HostRoot, WorkDir: t.TempDir()}
		if result, err := sandbox.Run(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "invalid sandbox working directory") {
			t.Errorf("Run with Dir %q = (%+v, %v), want invalid working directory error", dir, result, err)
		}
	}
}

// buildProbe builds testdata/probe as a static executable at path, so that
// it runs in a root filesystem without a dynamic loader or libc.
func buildProbe(t *testing.T, path string) {
	t.Helper()
	gocmd, err := exec.LookPath("go")
	if err != nil {
		t.Skipf("cannot build the probe: %v", err)
	}
	build := exec.CommandContext(t.Context(), gocmd, "build", "-o", path, "./testdata/probe")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the probe: %v\n%s", err, output)
	}
}

func mkdirs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRootFilesystem(t *testing.T) {
	// A root like an exported image: no /work, a /tmp with something in
	// it, and a merged /usr.
	root := t.TempDir()
	mkdirs(t, filepath.Join(root, "usr", "bin"), filepath.Join(root, "etc"), filepath.Join(root, "tmp"))
	buildProbe(t, filepath.Join(root, "usr", "bin", "probe"))
	if err := os.Symlink("usr/bin", filepath.Join(root, "bin")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "etc", "marker"), "from the root")
	writeFile(t, filepath.Join(root, "top-level-file"), "top")
	writeFile(t, filepath.Join(root, "tmp", "left-behind"), "")

	spec := hostSpec(t, "/bin/probe",
		"/", "/bin", "/usr/bin", "/lib", "/etc", "/etc/marker", "/top-level-file", "/tmp",
		"create:/etc/new", "create:/new", "create:/tmp/new", "create:/work/output")
	spec.Root = sandbox.Root(root)
	run(t, spec, sandbox.Result{})

	// The host's directories are not there, only the root's entries and
	// the sandbox's own.
	want := `/: dir bin dev etc proc tmp top-level-file usr work
/bin: symlink usr/bin
/usr/bin: dir probe
/lib: absent
/etc: dir marker
/etc/marker: file "from the root"
/top-level-file: file "top"
/tmp: dir
/etc/new: not created
/new: not created
/tmp/new: created
/work/output: created
`
	if got := readFile(t, spec.Stdout.Name()); got != want {
		t.Errorf("the action saw:\n%s\nwant:\n%s", got, want)
	}
	if _, err := os.Stat(filepath.Join(spec.WorkDir, "output")); err != nil {
		t.Errorf("the action's output is not in the work directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "new")); err == nil {
		t.Error("the action wrote to the root filesystem")
	}
}

func TestInvalidRoot(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	writeFile(t, file, "")
	for _, root := range []string{filepath.Join(t.TempDir(), "absent"), file} {
		spec := sandbox.Spec{Args: []string{"true"}, Root: sandbox.Root(root), WorkDir: t.TempDir()}
		if _, err := sandbox.Run(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "sandbox root") {
			t.Errorf("Run with root %s: error = %v, want a sandbox root error", root, err)
		}
	}
}
