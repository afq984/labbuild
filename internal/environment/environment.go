// Package environment describes execution environments: everything a worker
// contributes to an action besides the action's own inputs, such as the root
// filesystem the action runs on.
//
// An action selects its environment through its platform properties, which
// are part of the action digest. Only the standard OSFamily and ISA
// properties select an environment, and both select the host environment.
// Bazel's resources:* properties are accepted too, but select nothing.
//
// Each environment has a fingerprint that changes whenever its contents
// change, and action cache entries record the fingerprint they were produced
// under (rule 3 in docs/design/cache-integrity.md).
package environment

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/cpu"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
)

// HostName is the name of the host environment.
const HostName = "host"

// An Environment is a named execution environment and the fingerprint of its
// current contents.
type Environment struct {
	// Name identifies the environment in action cache entries.
	Name string

	// Fingerprint changes whenever anything the environment contributes to
	// an execution changes.
	Fingerprint string
}

// Set holds the environments a server offers. It is safe for concurrent
// use.
type Set struct {
	mu   sync.RWMutex
	host Environment
}

// NewSet returns a Set holding only the host environment, with the given
// fingerprint (see HostFingerprint).
//
// The host environment runs actions on directories of the host's own root
// filesystem. The host can change at any time, for example through a package
// upgrade, so the owner of the Set must keep its fingerprint current with
// SetHostFingerprint.
func NewSet(hostFingerprint string) *Set {
	return &Set{host: Environment{Name: HostName, Fingerprint: hostFingerprint}}
}

// SetHostFingerprint replaces the fingerprint of the host environment.
// Executions that already started keep the fingerprint they resolved.
func (s *Set) SetHostFingerprint(fingerprint string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.host.Fingerprint = fingerprint
}

// Resolve returns the environment that platform selects. The host runs every
// action, so every accepted platform selects the host environment; Resolve
// only checks that the host satisfies what the platform asks for.
//
// Two standard properties are accepted (see platform.md in the Remote
// Execution API):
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
	if err := checkPlatform(platform.GetProperties()); err != nil {
		return Environment{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.host, nil
}

func checkPlatform(props []*repb.Platform_Property) error {
	var osFamily []string
	for _, p := range props {
		switch p.GetName() {
		case "OSFamily":
			osFamily = append(osFamily, p.GetValue())
		case "ISA":
			if !slices.Contains(hostISAs(), p.GetValue()) {
				return fmt.Errorf("ISA %q is not supported by this host (supported: %s)", p.GetValue(), strings.Join(hostISAs(), ", "))
			}
		default:
			if strings.HasPrefix(p.GetName(), "resources:") {
				continue
			}
			return fmt.Errorf("unsupported platform property %q: labbuild accepts only OSFamily, ISA and resources:*", p.GetName())
		}
	}
	switch {
	case len(osFamily) > 1:
		return fmt.Errorf("platform has %d OSFamily properties, want at most one", len(osFamily))
	case len(osFamily) == 1 && !strings.EqualFold(osFamily[0], runtime.GOOS):
		return fmt.Errorf("OSFamily %q does not match this host (%s)", osFamily[0], runtime.GOOS)
	}
	return nil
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
	if name == s.host.Name {
		return s.host.Fingerprint, true
	}
	return "", false
}
