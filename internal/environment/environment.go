// Package environment describes execution environments: everything a worker
// contributes to an action besides the action's own inputs, such as the root
// filesystem the action runs on.
//
// The host environment runs actions on the host's own system directories. A
// root filesystem environment runs them on a directory that the operator
// prepared and named, for example by exporting a container image.
//
// An action selects its environment through its platform properties, which
// are part of the action digest. The container-image property names a root
// filesystem environment. An action without it runs in the default
// environment: the host, unless the operator made a root filesystem the
// default. The standard OSFamily and ISA properties select nothing; they are
// checked against the host, because every environment runs on the host's
// kernel and CPU. Bazel's resources:* properties are accepted too, but select
// nothing.
//
// Each environment has a fingerprint that changes whenever its contents
// change, and action cache entries record the fingerprint they were produced
// under (rule 3 in docs/design/cache-integrity.md).
package environment

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/cpu"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/afq984/labbuild/internal/sandbox"
)

// HostName is the name of the host environment.
const HostName = "host"

// containerImage is the platform property that names a root filesystem
// environment. Bazel users already set it to choose where actions run, and
// some executors likewise treat it as a label of what their workers run.
const containerImage = "container-image"

// An Environment is a named execution environment, the fingerprint of its
// current contents, and what a worker needs to run actions in it.
type Environment struct {
	// Name identifies the environment in action cache entries.
	Name string

	// Fingerprint changes whenever anything the environment contributes to
	// an execution changes.
	Fingerprint string

	// Root is the root filesystem that the environment runs actions on.
	Root sandbox.Root
}

// Set holds the environments a server offers. It is safe for concurrent
// use.
type Set struct {
	mu sync.RWMutex
	// environments holds the host and the root filesystem environments,
	// by name.
	environments map[string]Environment
	// defaultName names the environment of actions that do not set
	// container-image.
	defaultName string
}

// NewSet returns a Set holding only the host environment, with the given
// fingerprint (see HostFingerprint). The host is the default environment.
//
// The host environment runs actions on directories of the host's own root
// filesystem. The host can change at any time, for example through a package
// upgrade, so the owner of the Set must keep its fingerprint current with
// SetFingerprint.
func NewSet(hostFingerprint string) *Set {
	host := Environment{Name: HostName, Fingerprint: hostFingerprint, Root: sandbox.HostRoot}
	return &Set{environments: map[string]Environment{HostName: host}, defaultName: HostName}
}

// AddRoot adds a root filesystem environment, which runs actions on dir: the
// absolute path of a directory that holds an unpacked root filesystem (see
// sandbox.Root). Actions select it by setting container-image to name.
//
// The fingerprint describes dir as it is now (see RootFingerprint). The
// directory can change like the host can, so the owner of the Set must keep
// the fingerprint current with SetFingerprint.
func (s *Set) AddRoot(name, dir, fingerprint string) error {
	switch {
	case name == "":
		return errors.New("a root filesystem needs a name")
	case name == HostName:
		return fmt.Errorf("the name %q is reserved for the host environment", HostName)
	case !filepath.IsAbs(dir):
		return fmt.Errorf("root filesystem %q: %q is not an absolute path", name, dir)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.environments[name]; ok {
		return fmt.Errorf("there is already a root filesystem named %q", name)
	}
	s.environments[name] = Environment{Name: name, Fingerprint: fingerprint, Root: sandbox.Root(dir)}
	return nil
}

// SetDefault makes the root filesystem environment with the given name the
// default: actions that do not set container-image run there instead of on
// the host. No action selects the host any more.
func (s *Set) SetDefault(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.root(name); !ok {
		return s.unknownRoot(name)
	}
	s.defaultName = name
	return nil
}

// SetFingerprint replaces the fingerprint of the environment with the given
// name. Executions that already started keep the fingerprint they resolved.
func (s *Set) SetFingerprint(name, fingerprint string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	env, ok := s.environments[name]
	if !ok {
		return fmt.Errorf("no environment named %q", name)
	}
	env.Fingerprint = fingerprint
	s.environments[name] = env
	return nil
}

// Resolve returns the environment that platform selects.
//
// One property selects an environment: container-image, at most once, whose
// value must be the name of a root filesystem environment exactly. Without
// it, platform selects the default environment.
//
// Two standard properties are accepted (see platform.md in the Remote
// Execution API), and checked against the host whatever the environment,
// because all of them run on the host's kernel and CPU:
//
//   - OSFamily, at most once, naming the host's operating system. The
//     comparison ignores case because clients commonly write "Linux".
//   - ISA, any number of times, each naming an instruction set the host's CPU
//     supports, such as "x86-avx2".
//
// Properties whose names start with "resources:" are requests for resources,
// as Bazel sends them, not for a different environment. They select nothing,
// and Resolve leaves checking and honouring them to the executor.
//
// Anything else is rejected rather than ignored, because an action that asks
// for something labbuild does not provide must not run without it. Properties
// are part of the action digest as the client wrote them, so accepting
// different spellings cannot merge cache entries.
func (s *Set) Resolve(platform *repb.Platform) (Environment, error) {
	image, hasImage, err := checkPlatform(platform.GetProperties())
	if err != nil {
		return Environment{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !hasImage {
		return s.environments[s.defaultName], nil
	}
	env, ok := s.root(image)
	if !ok {
		return Environment{}, fmt.Errorf("platform property %s: %w", containerImage, s.unknownRoot(image))
	}
	return env, nil
}

// root returns the root filesystem environment with the given name. The
// caller holds s.mu.
func (s *Set) root(name string) (Environment, bool) {
	env, ok := s.environments[name]
	return env, ok && name != HostName
}

// unknownRoot returns the error for a root filesystem name that s does not
// have, listing the names it has. The caller holds s.mu.
func (s *Set) unknownRoot(name string) error {
	var names []string
	for _, n := range slices.Sorted(maps.Keys(s.environments)) {
		if n != HostName {
			names = append(names, fmt.Sprintf("%q", n))
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("no root filesystem named %q: this server has none", name)
	}
	return fmt.Errorf("no root filesystem named %q (this server has %s)", name, strings.Join(names, ", "))
}

// checkPlatform checks the properties against the host and returns the
// value of container-image, if they have it.
func checkPlatform(props []*repb.Platform_Property) (image string, hasImage bool, err error) {
	var osFamily, images []string
	for _, p := range props {
		switch p.GetName() {
		case "OSFamily":
			osFamily = append(osFamily, p.GetValue())
		case "ISA":
			if !slices.Contains(hostISAs(), p.GetValue()) {
				return "", false, fmt.Errorf("ISA %q is not supported by this host (supported: %s)", p.GetValue(), strings.Join(hostISAs(), ", "))
			}
		case containerImage:
			images = append(images, p.GetValue())
		default:
			if strings.HasPrefix(p.GetName(), "resources:") {
				continue
			}
			return "", false, fmt.Errorf("unsupported platform property %q: labbuild accepts only OSFamily, ISA, %s and resources:*", p.GetName(), containerImage)
		}
	}
	switch {
	case len(osFamily) > 1:
		return "", false, fmt.Errorf("platform has %d OSFamily properties, want at most one", len(osFamily))
	case len(osFamily) == 1 && !strings.EqualFold(osFamily[0], runtime.GOOS):
		return "", false, fmt.Errorf("OSFamily %q does not match this host (%s)", osFamily[0], runtime.GOOS)
	case len(images) > 1:
		return "", false, fmt.Errorf("platform has %d %s properties, want at most one", len(images), containerImage)
	case len(images) == 1:
		return images[0], true, nil
	}
	return "", false, nil
}

// An isa is an instruction set name from the standard ISA property and
// whether the host supports it.
type isa struct {
	name      string
	supported bool
}

// hostISAs returns the ISA values the host supports. Only the host's own
// architecture has any.
func hostISAs() []string {
	var all []isa
	switch runtime.GOARCH {
	case "amd64":
		all = []isa{
			{"x86-64", true},
			{"x86-avx", cpu.X86.HasAVX},
			{"x86-avx2", cpu.X86.HasAVX2},
			{"x86-avx-512", cpu.X86.HasAVX512F},
		}
	case "arm64":
		all = []isa{
			{"arm-a64", true},
			{"armv8", true},
			{"arm-neon", cpu.ARM64.HasASIMD},
			{"arm-sve", cpu.ARM64.HasSVE},
		}
	}
	var names []string
	for _, i := range all {
		if i.supported {
			names = append(names, i.name)
		}
	}
	return names
}

// Fingerprint returns the current fingerprint of the environment with the
// given name, or false if there is no such environment.
func (s *Set) Fingerprint(name string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	env, ok := s.environments[name]
	return env.Fingerprint, ok
}
