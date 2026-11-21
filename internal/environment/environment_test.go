package environment

import (
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
)

func TestResolve(t *testing.T) {
	s := NewSet()
	for _, p := range []*repb.Platform{nil, {}} {
		env, err := s.Resolve(p)
		if err != nil {
			t.Fatalf("Resolve(%v): %v", p, err)
		}
		if env.Name != HostName {
			t.Errorf("Resolve(%v) = %q, want %q", p, env.Name, HostName)
		}
		if fp, ok := s.Fingerprint(env.Name); !ok || fp != env.Fingerprint {
			t.Errorf("Fingerprint(%q) = %q, %v; want %q, true", env.Name, fp, ok, env.Fingerprint)
		}
	}

	p := &repb.Platform{Properties: []*repb.Platform_Property{{Name: "OSFamily", Value: "Linux"}}}
	if _, err := s.Resolve(p); err == nil {
		t.Error("Resolve accepted an unknown platform property")
	}
}

func TestHostFingerprintChangesPerSet(t *testing.T) {
	a, _ := NewSet().Fingerprint(HostName)
	b, _ := NewSet().Fingerprint(HostName)
	if a == b {
		t.Errorf("two Sets share the host fingerprint %q", a)
	}
}

func TestFingerprintUnknown(t *testing.T) {
	if _, ok := NewSet().Fingerprint("no-such-environment"); ok {
		t.Error("Fingerprint reported an unknown environment")
	}
}
