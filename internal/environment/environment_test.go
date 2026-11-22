package environment

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/cpu"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/afq984/labbuild/internal/sandbox"
)

func TestResolve(t *testing.T) {
	s := NewSet("host:a")
	for _, p := range []*repb.Platform{nil, {}} {
		env, err := s.Resolve(p)
		if err != nil {
			t.Fatalf("Resolve(%v): %v", p, err)
		}
		if env.Name != HostName || env.Root != sandbox.HostRoot {
			t.Errorf("Resolve(%v) = %+v, want the host environment on %q", p, env, sandbox.HostRoot)
		}
		if fp, ok := s.Fingerprint(env.Name); !ok || fp != env.Fingerprint {
			t.Errorf("Fingerprint(%q) = %q, %v; want %q, true", env.Name, fp, ok, env.Fingerprint)
		}
	}
}

func TestSetFingerprint(t *testing.T) {
	s := NewSet("host:a")
	if err := s.AddRoot("debian", "/roots/debian", "rootfs:a"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{HostName, "debian"} {
		if err := s.SetFingerprint(name, "changed"); err != nil {
			t.Fatal(err)
		}
		if fp, _ := s.Fingerprint(name); fp != "changed" {
			t.Errorf("Fingerprint(%q) = %q, want changed", name, fp)
		}
	}
	env, err := s.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	if env.Fingerprint != "changed" {
		t.Errorf("Resolve fingerprint = %q, want changed", env.Fingerprint)
	}
	if err := s.SetFingerprint("no-such-environment", "x"); err == nil {
		t.Error("SetFingerprint accepted an unknown environment")
	}
}

// TestSetConcurrentUse is meant for the race detector.
func TestSetConcurrentUse(t *testing.T) {
	s := NewSet("host:0")
	if err := s.AddRoot("debian", "/roots/debian", "rootfs:0"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for range 100 {
				s.SetFingerprint(HostName, fmt.Sprintf("host:%d", i))
				s.SetFingerprint("debian", fmt.Sprintf("rootfs:%d", i))
			}
		})
		wg.Go(func() {
			for range 100 {
				if _, err := s.Resolve(nil); err != nil {
					t.Error(err)
				}
				if _, err := s.Resolve(platform("container-image", "debian")); err != nil {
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
	_, err := NewSet("host:a").Resolve(platform("OSFamily", runtime.GOOS, "dockerNetwork", "standard"))
	want := `unsupported platform property "dockerNetwork": labbuild accepts only OSFamily, ISA, container-image and resources:*`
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

// setWithRoots returns a Set with the host and root filesystem environments
// named a and b.
func setWithRoots(t *testing.T) *Set {
	t.Helper()
	s := NewSet("host:fp")
	for _, name := range []string{"b", "a"} {
		if err := s.AddRoot(name, "/roots/"+name, "rootfs:"+name); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestResolveRootByName(t *testing.T) {
	s := setWithRoots(t)
	for _, name := range []string{"a", "b"} {
		env, err := s.Resolve(platform("container-image", name, "OSFamily", runtime.GOOS))
		want := Environment{Name: name, Fingerprint: "rootfs:" + name, Root: sandbox.Root("/roots/" + name)}
		if err != nil || env != want {
			t.Errorf("Resolve(container-image=%s) = %+v, %v; want %+v", name, env, err, want)
		}
	}
	env, err := s.Resolve(nil)
	if err != nil || env.Name != HostName {
		t.Errorf("Resolve without container-image = %+v, %v; want the host", env, err)
	}
}

func TestResolveUnknownRoot(t *testing.T) {
	tests := []struct {
		name    string
		set     *Set
		image   string
		wantErr string
	}{
		{"unknown", setWithRoots(t), "c", `platform property container-image: no root filesystem named "c" (this server has "a", "b")`},
		{"not exactly the name", setWithRoots(t), "A", `no root filesystem named "A"`},
		{"the host", setWithRoots(t), HostName, `no root filesystem named "host"`},
		{"empty", setWithRoots(t), "", `no root filesystem named ""`},
		{"no roots", NewSet("host:fp"), "a", `no root filesystem named "a": this server has none`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.set.Resolve(platform("container-image", tt.image))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Resolve error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestResolveContainerImageTwice(t *testing.T) {
	for _, images := range [][]string{{"a", "a"}, {"a", "b"}} {
		_, err := setWithRoots(t).Resolve(platform("container-image", images[0], "container-image", images[1]))
		if err == nil || !strings.Contains(err.Error(), "2 container-image properties, want at most one") {
			t.Errorf("Resolve(container-image=%s, container-image=%s) error = %v, want at most one", images[0], images[1], err)
		}
	}
}

func TestDefault(t *testing.T) {
	s := setWithRoots(t)
	if err := s.SetDefault("a"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []*repb.Platform{nil, platform("OSFamily", runtime.GOOS)} {
		if env, err := s.Resolve(p); err != nil || env.Name != "a" {
			t.Errorf("Resolve(%v) = %+v, %v; want the default, a", p, env, err)
		}
	}
	if env, err := s.Resolve(platform("container-image", "b")); err != nil || env.Name != "b" {
		t.Errorf("Resolve(container-image=b) = %+v, %v; want b", env, err)
	}
	if _, err := s.Resolve(platform("container-image", HostName)); err == nil {
		t.Error("an action selected the host")
	}

	for _, name := range []string{"c", HostName, ""} {
		if err := s.SetDefault(name); err == nil || !strings.Contains(err.Error(), "no root filesystem named") {
			t.Errorf("SetDefault(%q) error = %v, want no such root filesystem", name, err)
		}
	}
	if env, _ := s.Resolve(nil); env.Name != "a" {
		t.Errorf("a rejected SetDefault changed the default to %q", env.Name)
	}
}

func TestAddRootRejects(t *testing.T) {
	s := setWithRoots(t)
	tests := []struct {
		name, root, dir, wantErr string
	}{
		{"no name", "", "/roots/x", "needs a name"},
		{"the host's name", HostName, "/roots/x", "reserved for the host"},
		{"relative directory", "x", "roots/x", "not an absolute path"},
		{"HostRoot as directory", "x", string(sandbox.HostRoot), "not an absolute path"},
		{"duplicate", "a", "/roots/other", `already a root filesystem named "a"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := s.AddRoot(tt.root, tt.dir, "rootfs:x"); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("AddRoot(%q, %q) error = %v, want it to contain %q", tt.root, tt.dir, err, tt.wantErr)
			}
		})
	}
	if env, _ := s.Resolve(platform("container-image", "a")); env.Root != "/roots/a" {
		t.Errorf("a rejected AddRoot replaced a: %+v", env)
	}
}
