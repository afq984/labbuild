package worker_test

// These tests need a delegated cgroup and skip without one. See package
// cgrouptest for how to provide one; run them with "go test -p 1".

import (
	"testing"

	"github.com/afq984/labbuild/internal/cgroup"
	"github.com/afq984/labbuild/internal/cgroup/cgrouptest"
	"github.com/afq984/labbuild/internal/worker"
)

// limited returns an environment whose actions get 64 MiB of memory.
func limited(t *testing.T) *testEnv {
	t.Helper()
	root := cgrouptest.Root(t)
	return newEnv(t, func(cfg *worker.Config) {
		cfg.Cgroups = root
		cfg.ActionMemory = 64 << 20
		cfg.ActionPids = 1000
	})
}

func TestActionRunsWithLimits(t *testing.T) {
	e := limited(t)
	outcome, err := e.execute(sh("echo ok"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Result.GetExitCode() != 0 || outcome.Message != "" {
		t.Errorf("exit code %d, message %q, want 0 and none", outcome.Result.GetExitCode(), outcome.Message)
	}
}

func TestMemoryLimitKillsTheAction(t *testing.T) {
	e := limited(t)
	// tail buffers a line without a newline, so it holds all 300 MiB. That
	// the action is killed rather than swapped out shows swap is off.
	outcome, err := e.execute(sh("head -c 300M /dev/zero | tail"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Result.GetExitCode() == 0 || outcome.TimedOut {
		t.Errorf("exit code %d, timed out %v, want a kill", outcome.Result.GetExitCode(), outcome.TimedOut)
	}
	want := "the action exceeded its memory limit of 64 MiB and was killed"
	if outcome.Message != want {
		t.Errorf("message = %q, want %q", outcome.Message, want)
	}
	e.wantBuildRootEmpty()
}

func TestSharedMemoryLimitKillsAnAction(t *testing.T) {
	root := cgrouptest.Root(t)
	// Lower the limit for all actions together below the action's own,
	// and restore it afterwards.
	if _, err := cgroup.Open(root.Dir(), 64<<20); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := cgroup.Open(root.Dir(), cgrouptest.TotalMemory); err != nil {
			t.Error(err)
		}
	})
	e := newEnv(t, func(cfg *worker.Config) {
		cfg.Cgroups = root
		cfg.ActionMemory = 1 << 30
		cfg.ActionPids = 1000
	})
	outcome, err := e.execute(sh("head -c 300M /dev/zero | tail"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := "the action was killed because the memory shared by all running actions ran out"
	if outcome.Result.GetExitCode() == 0 || outcome.Message != want {
		t.Errorf("exit code %d, message %q, want a kill and %q", outcome.Result.GetExitCode(), outcome.Message, want)
	}
}

func TestResourceRequestsWithinLimitsRunWithLimits(t *testing.T) {
	e := limited(t) // 64 MiB per action.
	if _, err := e.executeWithPlatform("resources:memory", "64", "resources:cpu", "1"); err != nil {
		t.Fatal(err)
	}
}
