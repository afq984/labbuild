package environment

import (
	"fmt"
	"sync"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
)

func TestResolve(t *testing.T) {
	s := NewSet("host:a")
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

func TestSetHostFingerprint(t *testing.T) {
	s := NewSet("host:a")
	s.SetHostFingerprint("host:b")
	env, err := s.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	if env.Fingerprint != "host:b" {
		t.Errorf("Resolve fingerprint = %q, want host:b", env.Fingerprint)
	}
	if fp, _ := s.Fingerprint(HostName); fp != "host:b" {
		t.Errorf("Fingerprint = %q, want host:b", fp)
	}
}

// TestSetConcurrentUse is meant for the race detector.
func TestSetConcurrentUse(t *testing.T) {
	s := NewSet("host:0")
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for range 100 {
				s.SetHostFingerprint(fmt.Sprintf("host:%d", i))
			}
		})
		wg.Go(func() {
			for range 100 {
				if _, err := s.Resolve(nil); err != nil {
					t.Error(err)
				}
				s.Fingerprint(HostName)
			}
		})
	}
	wg.Wait()
}

func TestFingerprintUnknown(t *testing.T) {
	if _, ok := NewSet("host:a").Fingerprint("no-such-environment"); ok {
		t.Error("Fingerprint reported an unknown environment")
	}
}
