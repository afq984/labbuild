package sandbox_test

// These tests need a delegated cgroup and skip without one. See package
// cgrouptest for how to provide one; run them with "go test -p 1".

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/afq984/labbuild/internal/cgroup"
	"github.com/afq984/labbuild/internal/cgroup/cgrouptest"
	"github.com/afq984/labbuild/internal/sandbox"
)

func newGroup(t *testing.T, limits cgroup.Limits) *cgroup.Group {
	t.Helper()
	g, err := cgrouptest.Root(t).NewGroup(limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	return g
}

// processesWithArg lists the processes on the host whose command line
// contains arg as an argument.
func processesWithArg(t *testing.T, arg string) []string {
	t.Helper()
	cmdlines, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, name := range cmdlines {
		data, err := os.ReadFile(name)
		if err == nil && bytes.Contains(data, []byte("\x00"+arg+"\x00")) {
			dirs = append(dirs, filepath.Dir(name))
		}
	}
	return dirs
}

func TestCgroupHoldsEveryProcess(t *testing.T) {
	g := newGroup(t, cgroup.Limits{Memory: 1 << 30, Pids: 100})
	spec := hostSpec(t, "sh", "-c", "sleep 31337 & sleep 31337 & sleep 31337; true")
	spec.Env = []string{"PATH=/bin:/usr/bin"}
	spec.Cgroup = g.File()
	spec.Timeout = 0

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { _, err := sandbox.Run(ctx, spec); done <- err }()

	// Wait until the action runs its three sleeps, then look at where each
	// process is, from outside the sandbox.
	var sleeps []string
	for len(sleeps) < 3 {
		select {
		case err := <-done:
			t.Fatalf("Run returned early: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
		sleeps = processesWithArg(t, "31337")
	}
	want := strings.TrimPrefix(g.File().Name(), "/sys/fs/cgroup")
	for _, proc := range sleeps {
		got, err := os.ReadFile(filepath.Join(proc, "cgroup"))
		if err != nil {
			continue // Exited since we found it.
		}
		if strings.TrimSpace(string(got)) != "0::"+want {
			t.Errorf("%s is in %q, want %q", proc, strings.TrimSpace(string(got)), want)
		}
	}
	// Bubblewrap itself, its init and the shell are in it too.
	procs, err := os.ReadFile(filepath.Join(g.File().Name(), "cgroup.procs"))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(strings.Fields(string(procs))); n < 6 {
		t.Errorf("the cgroup has %d processes, want at least 6 (2 Bubblewrap, shell, 3 sleeps)", n)
	}
	cancel()
	if err := <-done; err == nil {
		t.Error("Run succeeded after its context was cancelled")
	}
}

func TestCgroupLimitsProcesses(t *testing.T) {
	g := newGroup(t, cgroup.Limits{Memory: 1 << 30, Pids: 20})
	spec := hostSpec(t, "sh", "-c", "for i in $(seq 100); do sleep 30 & done; true")
	spec.Env = []string{"PATH=/bin:/usr/bin"}
	spec.Cgroup = g.File()
	// Depending on the shell, a failed fork ends the script or is retried
	// for a long time. Either way the limit was hit.
	spec.Timeout = 2 * time.Second
	if _, err := sandbox.Run(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	events, err := os.ReadFile(filepath.Join(g.File().Name(), "pids.events"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(events)) == "max 0" {
		t.Error("pids.events says the limit was never hit")
	}
}
