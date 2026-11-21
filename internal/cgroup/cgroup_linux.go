package cgroup

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

const (
	cgroupMount = "/sys/fs/cgroup"

	// The cgroup that Open manages looks like this:
	//
	//	root/              the delegated cgroup; has no processes of its own
	//	root/server/       where labbuild itself and the root's other processes live
	//	root/actions/      memory.max limits all actions together
	//	root/actions/N/    one per running action
	serverName  = "server"
	actionsName = "actions"

	// waitLimit bounds how long we wait for killed processes to disappear.
	waitLimit = 10 * time.Second
)

// Root is the delegated cgroup subtree that holds all action cgroups. It is
// safe for concurrent use.
type Root struct {
	dir     string // The delegated cgroup.
	actions string // Directory of the cgroup that holds the action cgroups.
	next    atomic.Uint64
}

// Dir returns the directory of the delegated cgroup.
func (r *Root) Dir() string { return r.dir }

// Open prepares the cgroup dir for running actions: it limits all actions
// together to totalMemory bytes and removes action cgroups that an earlier
// process left behind. An empty dir means the cgroup this process is in.
//
// Open takes over the cgroup. If this process is inside it, every process in
// it moves to a "server" child. A dir that this process is not in must
// already be empty.
func Open(dir string, totalMemory int64) (*Root, error) {
	if totalMemory <= 0 {
		return nil, fmt.Errorf("total memory limit is %d, want at least 1", totalMemory)
	}
	if dir == "" {
		var err error
		if dir, err = ownCgroup(); err != nil {
			return nil, err
		}
	}
	if err := checkDelegated(dir); err != nil {
		return nil, fmt.Errorf("cgroup %s: %w", dir, err)
	}
	if err := makeRootProcessFree(dir); err != nil {
		return nil, err
	}
	actions := filepath.Join(dir, actionsName)
	if err := mkdir(actions); err != nil {
		return nil, err
	}
	if err := removeChildren(actions); err != nil {
		return nil, fmt.Errorf("remove actions left behind by an earlier process: %w", err)
	}
	// The actions cgroup passes both controllers on to the action cgroups.
	// Its own memory.max is the total; swap would make that limit soft.
	for file, value := range map[string]string{
		"cgroup.subtree_control": "+memory +pids",
		"memory.swap.max":        "0",
		"memory.max":             strconv.FormatInt(totalMemory, 10),
	} {
		if err := write(actions, file, value); err != nil {
			return nil, err
		}
	}
	return &Root{dir: dir, actions: actions}, nil
}

// ownCgroup returns the directory of the cgroup this process is in.
func ownCgroup() (string, error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", fmt.Errorf("find our cgroup: %w", err)
	}
	for line := range strings.Lines(string(data)) {
		if path, ok := strings.CutPrefix(line, "0::"); ok { // The cgroup v2 entry.
			return filepath.Join(cgroupMount, strings.TrimSpace(path)), nil
		}
	}
	return "", fmt.Errorf("find our cgroup: no cgroup v2 entry in /proc/self/cgroup: %w", ErrNotDelegated)
}

// checkDelegated reports why dir cannot be managed, if it cannot.
func checkDelegated(dir string) error {
	var fsInfo unix.Statfs_t
	if err := unix.Statfs(dir, &fsInfo); err != nil {
		return fmt.Errorf("inspect: %w", err)
	}
	if int64(fsInfo.Type) != unix.CGROUP2_SUPER_MAGIC {
		return fmt.Errorf("%w: not a cgroup2 directory", ErrNotDelegated)
	}
	controllers, err := os.ReadFile(filepath.Join(dir, "cgroup.controllers"))
	if err != nil {
		return err
	}
	for _, want := range []string{"memory", "pids"} {
		if !strings.Contains(" "+strings.TrimSpace(string(controllers))+" ", " "+want+" ") {
			return fmt.Errorf("%w: the %s controller is not available (have %q)", ErrNotDelegated, want, strings.TrimSpace(string(controllers)))
		}
	}
	for _, name := range []string{".", "cgroup.procs", "cgroup.subtree_control"} {
		if err := unix.Access(filepath.Join(dir, name), unix.W_OK); err != nil {
			return fmt.Errorf("%w: cannot write %s: %w", ErrNotDelegated, name, err)
		}
	}
	return nil
}

// makeRootProcessFree empties dir of processes and enables the controllers
// for its children.
//
// The kernel's "no internal process" rule: a cgroup that passes controllers
// on to its children, by listing them in cgroup.subtree_control, cannot have
// processes of its own. So the processes in dir, this one included, move to a
// leaf first. Processes can fork in the meantime, and then enabling the
// controllers fails with EBUSY, so repeat until it works.
func makeRootProcessFree(dir string) error {
	pids, err := readPids(dir)
	if err != nil {
		return err
	}
	inside := false
	for _, pid := range pids {
		inside = inside || pid == strconv.Itoa(os.Getpid())
	}
	if !inside && len(pids) > 0 {
		return fmt.Errorf("cgroup %s: %w: it holds processes that are not ours", dir, ErrNotDelegated)
	}
	server := filepath.Join(dir, serverName)
	if inside {
		if err := mkdir(server); err != nil {
			return err
		}
	}
	for range 1000 {
		if inside {
			if err := moveProcesses(dir, server); err != nil {
				return err
			}
		}
		err := write(dir, "cgroup.subtree_control", "+memory +pids")
		if !errors.Is(err, unix.EBUSY) {
			return err
		}
	}
	return fmt.Errorf("cgroup %s: processes keep appearing in it", dir)
}

// moveProcesses moves every process of cgroup from to cgroup to. A process
// can exit before we move it; that is fine.
func moveProcesses(from, to string) error {
	pids, err := readPids(from)
	if err != nil {
		return err
	}
	for _, pid := range pids {
		if err := write(to, "cgroup.procs", pid); err != nil && !errors.Is(err, unix.ESRCH) {
			return fmt.Errorf("move process %s out of %s: %w", pid, from, err)
		}
	}
	return nil
}

func readPids(dir string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(data)), nil
}

// removeChildren removes every cgroup directly below dir, killing what is in
// them.
func removeChildren(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			if err := removeGroup(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// removeGroup kills every process in the cgroup dir, waits until it is empty,
// and removes it.
func removeGroup(dir string) error {
	if err := kill(dir); err != nil {
		return err
	}
	if err := waitEmpty(dir); err != nil {
		return err
	}
	return rmdir(dir)
}

// kill sends SIGKILL to every process in the cgroup dir. Unlike signalling
// the processes one by one, it also catches the ones that are forking while
// it runs.
func kill(dir string) error {
	return write(dir, "cgroup.kill", "1")
}

func rmdir(dir string) error {
	if err := unix.Rmdir(dir); err != nil {
		return fmt.Errorf("remove cgroup: %w", &fs.PathError{Op: "rmdir", Path: dir, Err: err})
	}
	return nil
}

// A Group is the cgroup of one action.
type Group struct {
	dir  string
	file *os.File
}

// NewGroup creates the cgroup of one action. Close it when the action is
// over.
func (r *Root) NewGroup(limits Limits) (*Group, error) {
	if limits.Memory <= 0 || limits.Pids <= 0 {
		return nil, fmt.Errorf("limits are %+v, want both at least 1", limits)
	}
	dir := filepath.Join(r.actions, "action-"+strconv.FormatUint(r.next.Add(1), 10))
	if err := unix.Mkdir(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create cgroup: %w", &fs.PathError{Op: "mkdir", Path: dir, Err: err})
	}
	for file, value := range map[string]string{
		"memory.max":       strconv.FormatInt(limits.Memory, 10),
		"memory.swap.max":  "0", // The host may have lots of swap, and a limit that swaps is no limit.
		"memory.oom.group": "1", // A partly killed action would be a corrupt one: kill it whole.
		"pids.max":         strconv.FormatInt(limits.Pids, 10),
	} {
		if err := write(dir, file, value); err != nil {
			unix.Rmdir(dir)
			return nil, err
		}
	}
	file, err := os.Open(dir)
	if err != nil {
		unix.Rmdir(dir)
		return nil, fmt.Errorf("open cgroup: %w", err)
	}
	return &Group{dir: dir, file: file}, nil
}

// File returns an open descriptor of the cgroup directory, for starting a
// process directly inside it (clone3 with CLONE_INTO_CGROUP). It is valid
// until Close.
func (g *Group) File() *os.File { return g.file }

// Close kills every process left in the cgroup, waits until it is empty,
// reports what the action used, and removes the cgroup.
func (g *Group) Close() (Stats, error) {
	g.file.Close()
	if err := kill(g.dir); err != nil {
		return Stats{}, err
	}
	// Read the statistics only once the processes are gone, so that they
	// are final. They disappear with the directory, so read them before
	// removing it.
	if err := waitEmpty(g.dir); err != nil {
		return Stats{}, err
	}
	var stats Stats
	var err error
	if stats.OOMKills, err = eventValue(g.dir, "memory.events", "oom_kill"); err != nil {
		return Stats{}, err
	}
	// "oom" counts the OOM events of this cgroup's own limit. An OOM in an
	// ancestor, such as the actions cgroup, is counted there instead.
	if stats.LimitOOMs, err = eventValue(g.dir, "memory.events", "oom"); err != nil {
		return Stats{}, err
	}
	peak, err := os.ReadFile(filepath.Join(g.dir, "memory.peak"))
	if err != nil {
		return Stats{}, err
	}
	if stats.PeakMemory, err = strconv.ParseUint(strings.TrimSpace(string(peak)), 10, 64); err != nil {
		return Stats{}, fmt.Errorf("parse memory.peak: %w", err)
	}
	return stats, rmdir(g.dir)
}

// waitEmpty waits until the cgroup dir has no processes. A cgroup can only be
// removed with rmdir once it has none, and the kill is asynchronous, so
// wait for cgroup.events to say "populated 0".
func waitEmpty(dir string) error {
	deadline := time.Now().Add(waitLimit)
	for delay := time.Millisecond; ; delay = min(2*delay, 50*time.Millisecond) {
		populated, err := eventValue(dir, "cgroup.events", "populated")
		if err != nil || populated == 0 {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("cgroup %s still has processes %v after being killed", dir, waitLimit)
		}
		time.Sleep(delay)
	}
}

// eventValue returns the value of key in the flat keyed file dir/name, such
// as "populated 0" in cgroup.events.
func eventValue(dir, name, key string) (uint64, error) {
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if k, v, ok := strings.Cut(scanner.Text(), " "); ok && k == key {
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("parse %s in %s: %w", key, f.Name(), err)
			}
			return n, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("no %s in %s", key, f.Name())
}

func write(dir, name, value string) error {
	return os.WriteFile(filepath.Join(dir, name), []byte(value), 0)
}

func mkdir(dir string) error {
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create cgroup: %w", err)
	}
	return nil
}
