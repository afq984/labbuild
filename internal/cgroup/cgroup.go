// Package cgroup gives each action its own cgroup v2 with memory and process
// limits, below one cgroup that limits all actions together.
//
// It relies only on the kernel's delegation interface: the cgroup that Open
// receives must be a cgroup2 directory whose cgroup.procs and
// cgroup.subtree_control the process may write, and whose cgroup.controllers
// lists memory and pids. systemd with Delegate=yes is one way to get such a
// cgroup; nothing here talks to systemd.
package cgroup

import "errors"

// ErrNotDelegated is wrapped by the errors Open returns when the cgroup it was
// given cannot be managed: it is not a cgroup2 directory, lacks the memory or
// pids controller, is not writable, or holds processes that are not ours.
var ErrNotDelegated = errors.New("cgroup is not delegated")

// Limits bound what the processes of one action may use together.
type Limits struct {
	// Memory is the limit in bytes. Swap is never allowed, so it is a hard
	// limit on the memory the action holds.
	Memory int64

	// Pids is the maximum number of processes and threads.
	Pids int64
}

// Stats describes what an action used, as of the moment its cgroup was closed.
type Stats struct {
	// PeakMemory is the highest memory use in bytes.
	PeakMemory uint64

	// OOMKills counts the action's processes that the OOM killer killed,
	// whichever limit ran out.
	OOMKills uint64

	// LimitOOMs counts the times the action's own memory limit ran out. It
	// is zero if the action was killed only because the memory shared by
	// all actions, or the host's, ran out.
	LimitOOMs uint64
}
