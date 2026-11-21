//go:build !linux

package cgroup

import (
	"errors"
	"fmt"
	"os"
)

// Root is the cgroup that holds all action cgroups. It requires Linux.
type Root struct{}

// Group is the cgroup of one action. It requires Linux.
type Group struct{}

// Open requires Linux cgroups.
func Open(string, int64) (*Root, error) {
	return nil, fmt.Errorf("cgroups require Linux: %w", errors.ErrUnsupported)
}

// NewGroup requires Linux cgroups.
func (*Root) NewGroup(Limits) (*Group, error) {
	return nil, fmt.Errorf("cgroups require Linux: %w", errors.ErrUnsupported)
}

// Dir requires Linux cgroups.
func (*Root) Dir() string { return "" }

// File requires Linux cgroups.
func (*Group) File() *os.File { return nil }

// Close requires Linux cgroups.
func (*Group) Close() (Stats, error) {
	return Stats{}, fmt.Errorf("cgroups require Linux: %w", errors.ErrUnsupported)
}
