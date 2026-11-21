package worker

import (
	"fmt"
	"strconv"
	"strings"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
)

// resourcesPrefix starts the names of the platform properties with which
// Bazel requests resources for an action.
const resourcesPrefix = "resources:"

// checkResources rejects actions that request more resources than the worker
// can give, so that an action never runs without what it asked for.
//
// Accepted requests do not change anything else: the action runs in one slot
// with the usual per-action limits, whatever it asked for. Letting
// resources:cpu take several slots can come later.
func (w *Worker) checkResources(action *repb.Action) error {
	seen := map[string]bool{}
	for _, p := range action.GetPlatform().GetProperties() {
		name := p.GetName()
		if !strings.HasPrefix(name, resourcesPrefix) {
			continue
		}
		if seen[name] {
			return invalidAction(fmt.Errorf("platform property %q is set more than once", name))
		}
		seen[name] = true
		var err error
		switch name {
		case "resources:cpu":
			err = w.checkCPU(p.GetValue())
		case "resources:memory":
			err = w.checkMemory(p.GetValue())
		default:
			err = fmt.Errorf("unknown resource; labbuild knows resources:cpu and resources:memory")
		}
		if err != nil {
			return invalidAction(fmt.Errorf("platform property %q: %w", name, err))
		}
	}
	return nil
}

func (w *Worker) checkCPU(value string) error {
	n, err := parsePositive(value)
	if err != nil {
		return err
	}
	if n > uint64(w.cfg.Jobs) {
		return fmt.Errorf("%d CPUs requested, but this server runs at most %d actions at once (--jobs)", n, w.cfg.Jobs)
	}
	return nil
}

// checkMemory checks a request in MiB against the per-action memory limit.
// Without resource limits there is no per-action limit to compare with.
func (w *Worker) checkMemory(value string) error {
	mib, err := parsePositive(value)
	if err != nil {
		return err
	}
	if w.cfg.Cgroups != nil && mib > uint64(w.cfg.ActionMemory>>20) {
		return fmt.Errorf("%d MiB requested, but the memory limit per action is %s (--action-memory)", mib, formatSize(w.cfg.ActionMemory))
	}
	return nil
}

// parsePositive parses a decimal integer of at least 1, without sign or
// spaces.
func parsePositive(value string) (uint64, error) {
	n, err := strconv.ParseUint(value, 10, 63)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("value %q is not a positive integer", value)
	}
	return n, nil
}
