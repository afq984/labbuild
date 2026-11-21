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
	"crypto/rand"
	"fmt"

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

// Set holds the environments a server offers.
type Set struct {
	host Environment
}

// NewSet returns a Set holding only the host environment.
//
// The host environment runs actions on directories of the host's own root
// filesystem. It is meant for development: the host can change at any time,
// for example through a package upgrade, and labbuild cannot tell. Its
// fingerprint is therefore chosen at random for each Set, so that cached
// results never outlive the server process that produced them.
func NewSet() *Set {
	return &Set{host: Environment{Name: HostName, Fingerprint: "random:" + rand.Text()}}
}

// Resolve returns the environment that platform selects. For now only the
// empty platform is accepted, and it selects the host environment. Unknown
// platform properties are rejected rather than ignored, because an action
// that asks for something labbuild does not provide must not run without it.
func (s *Set) Resolve(platform *repb.Platform) (Environment, error) {
	if props := platform.GetProperties(); len(props) > 0 {
		return Environment{}, fmt.Errorf("unsupported platform property %q: labbuild does not support platform properties yet", props[0].GetName())
	}
	return s.host, nil
}

// Fingerprint returns the current fingerprint of the environment with the
// given name, or false if there is no such environment.
func (s *Set) Fingerprint(name string) (string, bool) {
	if name == s.host.Name {
		return s.host.Fingerprint, true
	}
	return "", false
}
