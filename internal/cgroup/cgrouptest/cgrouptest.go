// Package cgrouptest gives tests a delegated cgroup, or skips them.
//
// Open takes over the cgroup it manages and moves every process in it, so
// the tests of several packages in one cgroup would fight over it. Run
// the tests that need one sequentially, inside a delegated cgroup, for
// example (with systemd):
//
//	systemd-run --user --scope -p Delegate=yes --expand-environment=no \
//	    --quiet go test -p 1 ./...
//
// Without a delegated cgroup the tests skip.
package cgrouptest

import (
	"errors"
	"sync"
	"testing"

	"github.com/afq984/labbuild/internal/cgroup"
)

// TotalMemory is the limit for all actions of the Root.
const TotalMemory = 4 << 30

var (
	once sync.Once
	root *cgroup.Root
	err  error
)

// Root returns the cgroup of this test binary's process, opened once for all
// tests. It skips the test if that cgroup is not delegated.
func Root(t testing.TB) *cgroup.Root {
	t.Helper()
	once.Do(func() { root, err = cgroup.Open("", TotalMemory) })
	if errors.Is(err, cgroup.ErrNotDelegated) {
		t.Skipf("no delegated cgroup: %v", err)
	}
	if err != nil {
		t.Fatalf("open cgroup: %v", err)
	}
	return root
}
