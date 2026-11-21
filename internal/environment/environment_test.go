package environment

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/cpu"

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

func platform(nameValues ...string) *repb.Platform {
	p := &repb.Platform{}
	for i := 0; i < len(nameValues); i += 2 {
		p.Properties = append(p.Properties, &repb.Platform_Property{Name: nameValues[i], Value: nameValues[i+1]})
	}
	return p
}

func TestResolveOSFamily(t *testing.T) {
	other := "windows"
	if runtime.GOOS == other {
		other = "linux"
	}
	tests := []struct {
		name     string
		platform *repb.Platform
		wantErr  string
	}{
		{"host OS", platform("OSFamily", runtime.GOOS), ""},
		{"capitalized", platform("OSFamily", strings.ToUpper(runtime.GOOS[:1])+runtime.GOOS[1:]), ""},
		{"other OS", platform("OSFamily", other), "does not match"},
		{"twice", platform("OSFamily", runtime.GOOS, "OSFamily", runtime.GOOS), "at most one"},
	}
	s := NewSet("host:a")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, err := s.Resolve(tt.platform)
			checkResolve(t, env, err, tt.wantErr)
		})
	}
}

func checkResolve(t *testing.T, env Environment, err error, wantErr string) {
	t.Helper()
	if wantErr == "" {
		if err != nil || env.Name != HostName {
			t.Errorf("Resolve = %q, %v; want the host environment", env.Name, err)
		}
	} else if err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Errorf("Resolve error = %v, want it to contain %q", err, wantErr)
	}
}

func TestResolveISA(t *testing.T) {
	// Expected support, derived from the CPU features directly.
	amd64, arm64 := runtime.GOARCH == "amd64", runtime.GOARCH == "arm64"
	candidates := map[string]bool{
		"x86-64":      amd64,
		"x86-avx":     amd64 && cpu.X86.HasAVX,
		"x86-avx2":    amd64 && cpu.X86.HasAVX2,
		"x86-avx-512": amd64 && cpu.X86.HasAVX512F,
		"arm-a64":     arm64,
		"armv8":       arm64,
		"arm-neon":    arm64 && cpu.ARM64.HasASIMD,
		"arm-sve":     arm64 && cpu.ARM64.HasSVE,
	}
	s := NewSet("host:a")
	var all []string
	for isa, supported := range candidates {
		t.Run(isa, func(t *testing.T) {
			env, err := s.Resolve(platform("ISA", isa))
			if supported {
				checkResolve(t, env, err, "")
			} else {
				checkResolve(t, env, err, "not supported by this host")
			}
		})
		if supported {
			all = append(all, "ISA", isa)
		}
	}

	env, err := s.Resolve(platform(all...))
	checkResolve(t, env, err, "")

	_, err = s.Resolve(platform("ISA", "no-such-isa"))
	if err == nil || !strings.Contains(err.Error(), "supported: "+strings.Join(hostISAs(), ", ")) {
		t.Errorf("error = %v, want it to list the supported values", err)
	}
}

func TestResolveRejectsOtherProperties(t *testing.T) {
	_, err := NewSet("host:a").Resolve(platform("OSFamily", runtime.GOOS, "container-image", "docker://x"))
	want := `unsupported platform property "container-image": labbuild accepts only OSFamily, ISA and resources:*`
	if err == nil || err.Error() != want {
		t.Errorf("error = %v, want %q", err, want)
	}
}

func TestResolveLeavesResourcesToTheExecutor(t *testing.T) {
	s := NewSet("host:a")
	env, err := s.Resolve(platform("resources:memory", "128", "resources:cpu", "1", "resources:other", "x"))
	checkResolve(t, env, err, "")

	// The prefix does not make other unknown names pass.
	for _, name := range []string{"resources", "Resources:cpu", "x-resources:cpu"} {
		_, err := s.Resolve(platform(name, "1"))
		if err == nil || !strings.Contains(err.Error(), "unsupported platform property") {
			t.Errorf("Resolve(%q) error = %v, want unsupported property", name, err)
		}
	}
}
