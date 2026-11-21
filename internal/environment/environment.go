// Package environment describes execution environments: everything a worker
// contributes to an action besides the action's own inputs, such as the root
// filesystem the action runs on.
//
// An action selects its environment through its platform properties, which
// are part of the action digest. Each environment has a fingerprint that
// changes whenever its contents change, and action cache entries record the
// fingerprint they were produced under (rule 3 in
// docs/design/cache-integrity.md).
package environment

import (
	"fmt"
	"sync"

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

// Resolve returns the environment that platform selects. For now only the
// empty platform is accepted, and it selects the host environment. Unknown
// platform properties are rejected rather than ignored, because an action
// that asks for something labbuild does not provide must not run without it.
func (s *Set) Resolve(platform *repb.Platform) (Environment, error) {
	if props := platform.GetProperties(); len(props) > 0 {
		return Environment{}, fmt.Errorf("unsupported platform property %q: labbuild does not support platform properties yet", props[0].GetName())
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.host, nil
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
