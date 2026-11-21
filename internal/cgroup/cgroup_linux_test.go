package cgroup_test

// These tests need a delegated cgroup and skip without one. See package
// cgrouptest for how to provide one; run them with "go test -p 1".

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/afq984/labbuild/internal/cgroup"
	"github.com/afq984/labbuild/internal/cgroup/cgrouptest"
)

func readFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}

// startIn starts a sleeping process directly inside g.
func startIn(t *testing.T, g *cgroup.Group) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(g.File().Fd())}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd
}

func TestGroupLifecycle(t *testing.T) {
	root := cgrouptest.Root(t)
	g, err := root.NewGroup(cgroup.Limits{Memory: 64 << 20, Pids: 100})
	if err != nil {
		t.Fatal(err)
	}
	dir := g.File().Name()
	for file, want := range map[string]string{
		"memory.max":       "67108864",
		"memory.swap.max":  "0",
		"memory.oom.group": "1",
		"pids.max":         "100",
	} {
		if got := readFile(t, filepath.Join(dir, file)); got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
	cmd := startIn(t, g)

	// Closing kills what is left in the group and removes it.
	stats, err := g.Close()
	if err != nil {
		t.Fatal(err)
	}
	if stats.OOMKills != 0 || stats.LimitOOMs != 0 {
		t.Errorf("OOMKills = %d, LimitOOMs = %d, want 0", stats.OOMKills, stats.LimitOOMs)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the group directory still exists: %v", err)
	}
	if err := cmd.Wait(); err == nil || !strings.Contains(err.Error(), "killed") {
		t.Errorf("Wait = %v, want killed", err)
	}
}

func TestOpenRemovesLeftovers(t *testing.T) {
	root := cgrouptest.Root(t)
	left, err := root.NewGroup(cgroup.Limits{Memory: 64 << 20, Pids: 100})
	if err != nil {
		t.Fatal(err)
	}
	leftDir := left.File().Name()
	cmd := startIn(t, left)
	left.File().Close() // The "earlier process" is gone; its cgroup is not.

	// Open the same cgroup again, as a restarted server would.
	actions := filepath.Dir(leftDir)
	if _, err := cgroup.Open(filepath.Dir(actions), cgrouptest.TotalMemory); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(leftDir); !os.IsNotExist(err) {
		t.Errorf("the leftover group still exists: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Error("the process in the leftover group is still running")
	}
	if got := readFile(t, filepath.Join(actions, "memory.max")); got != "4294967296" {
		t.Errorf("total memory.max = %s, want the total limit", got)
	}
}

func TestOpenRejectsOtherDirectories(t *testing.T) {
	cgrouptest.Root(t) // Skip without cgroups.
	for _, dir := range []string{t.TempDir(), "/sys/fs/cgroup", "/"} {
		if _, err := cgroup.Open(dir, 1<<30); err == nil {
			t.Errorf("Open(%q) succeeded, want an error", dir)
		}
	}
}
