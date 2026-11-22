package environment

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/afq984/labbuild/internal/sandbox"
)

// fingerprintOf fingerprints roots with a fixed header.
func fingerprintOf(t *testing.T, roots ...string) string {
	t.Helper()
	fp, err := fingerprintTrees(t.Context(), []string{"header"}, roots)
	if err != nil {
		t.Fatal(err)
	}
	return fp
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFingerprintTreesChanges(t *testing.T) {
	tests := map[string]func(t *testing.T, root string){
		"new file": func(t *testing.T, root string) {
			write(t, filepath.Join(root, "new"), "x")
		},
		"write to a file": func(t *testing.T, root string) {
			write(t, filepath.Join(root, "dir", "file"), "other content")
		},
		"write of the same size": func(t *testing.T, root string) {
			write(t, filepath.Join(root, "dir", "file"), "CONTENT")
		},
		"chmod": func(t *testing.T, root string) {
			if err := os.Chmod(filepath.Join(root, "dir", "file"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"rename": func(t *testing.T, root string) {
			if err := os.Rename(filepath.Join(root, "dir", "file"), filepath.Join(root, "dir", "renamed")); err != nil {
				t.Fatal(err)
			}
		},
		"symlink target": func(t *testing.T, root string) {
			link := filepath.Join(root, "link")
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("elsewhere", link); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(root, "dir", "file"), "content")
			if err := os.Symlink("target", filepath.Join(root, "link")); err != nil {
				t.Fatal(err)
			}

			before := fingerprintOf(t, root)
			if again := fingerprintOf(t, root); again != before {
				t.Fatal("the fingerprint of an unchanged tree changed")
			}
			change(t, root)
			if after := fingerprintOf(t, root); after == before {
				t.Error("the fingerprint did not change")
			}
		})
	}
}

func TestFingerprintTreesRoots(t *testing.T) {
	base := t.TempDir()
	present := filepath.Join(base, "present")
	absent := filepath.Join(base, "absent")
	link := filepath.Join(base, "link")

	if err := os.Symlink("usr/bin", link); err != nil {
		t.Fatal(err)
	}
	asLink := fingerprintOf(t, absent, link)

	if err := os.Mkdir(present, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := fingerprintOf(t, present, link); got == fingerprintOf(t, absent, link) {
		t.Error("a root directory appearing did not change the fingerprint")
	}

	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if got := fingerprintOf(t, absent, link); got == asLink {
		t.Error("a root symlink disappearing did not change the fingerprint")
	}
}

func TestFingerprintTreesHeader(t *testing.T) {
	root := t.TempDir()
	a, err := fingerprintTrees(t.Context(), []string{"1"}, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	b, err := fingerprintTrees(t.Context(), []string{"2"}, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Error("the header does not affect the fingerprint")
	}
}

func TestFingerprintTreesNamesAreUnambiguous(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	write(t, filepath.Join(a, "x\ny"), "")
	write(t, filepath.Join(b, "x"), "")
	write(t, filepath.Join(b, "y"), "")
	if fingerprintOf(t, a) == fingerprintOf(t, b) {
		t.Error("different trees have the same fingerprint")
	}
}

func TestFingerprintTreesUnreadableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read every directory")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(locked, "file"), "")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })

	if _, err := fingerprintTrees(t.Context(), nil, []string{root}); err != nil {
		t.Errorf("an unreadable directory failed the walk: %v", err)
	}
}

func TestHostFingerprint(t *testing.T) {
	if testing.Short() {
		t.Skip("walks the host's system directories")
	}
	fp, err := HostFingerprint(t.Context())
	if err != nil {
		t.Skipf("cannot fingerprint this host: %v", err) // For example, without Bubblewrap.
	}
	if len(fp) != len("host:")+64 || fp[:5] != "host:" {
		t.Errorf("fingerprint = %q, want host: and 64 hex digits", fp)
	}
}

// rootFingerprint returns RootFingerprint(dir), or skips the test if
// Bubblewrap, which every fingerprint describes, is missing.
func rootFingerprint(t *testing.T, dir string) string {
	t.Helper()
	if _, err := sandbox.BubblewrapVersion(); err != nil {
		t.Skip(err)
	}
	fp, err := RootFingerprint(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return fp
}

func TestRootFingerprint(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	write(t, filepath.Join(a, "file"), "a")
	write(t, filepath.Join(b, "file"), "b")

	fp := rootFingerprint(t, a)
	if len(fp) != len("rootfs:")+64 || !strings.HasPrefix(fp, "rootfs:") {
		t.Errorf("fingerprint = %q, want rootfs: and 64 hex digits", fp)
	}
	if again := rootFingerprint(t, a); again != fp {
		t.Error("the fingerprint of an unchanged root changed")
	}
	if rootFingerprint(t, b) == fp {
		t.Error("two roots have the same fingerprint")
	}
	write(t, filepath.Join(a, "file"), "A")
	if rootFingerprint(t, a) == fp {
		t.Error("changing a file in the root did not change its fingerprint")
	}
}

func TestRootFingerprintNeedsADirectory(t *testing.T) {
	base := t.TempDir()
	link := filepath.Join(base, "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "file")
	write(t, file, "")
	for _, dir := range []string{link, file, filepath.Join(base, "absent")} {
		if _, err := RootFingerprint(t.Context(), dir); err == nil {
			t.Errorf("RootFingerprint(%s) succeeded, want an error", dir)
		}
	}
}

func TestCPUIdentity(t *testing.T) {
	tests := []struct {
		name, cpuinfo, want string
	}{
		{
			name: "x86",
			cpuinfo: `processor	: 0
vendor_id	: ExampleVendor
cpu family	: 6
model		: 99
model name	: Example CPU @ 1.00GHz
stepping	: 3
microcode	: 0x1234
cpu MHz		: 1234.567
cache size	: 1024 KB
flags		: fpu sse2 avx2
bogomips	: 2000.00

processor	: 1
vendor_id	: OtherVendor
cpu family	: 7
`,
			want: "vendor_id: ExampleVendor\ncpu family: 6\nmodel: 99\nmodel name: Example CPU @ 1.00GHz\nstepping: 3\nflags: fpu sse2 avx2\n",
		},
		{
			name: "arm64",
			cpuinfo: `processor	: 0
BogoMIPS	: 50.00
Features	: fp asimd evtstrm
CPU implementer	: 0x41
CPU architecture: 8
CPU variant	: 0x3
CPU part	: 0xd0c
CPU revision	: 1

processor	: 1
CPU part	: 0xd05
`,
			want: "CPU implementer: 0x41\nCPU architecture: 8\nCPU variant: 0x3\nCPU part: 0xd0c\nCPU revision: 1\nFeatures: fp asimd evtstrm\n",
		},
		{name: "no fields", cpuinfo: "processor\t: 0\nbogomips\t: 1\n", want: ""},
		{name: "empty", cpuinfo: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cpuIdentity(tt.cpuinfo); got != tt.want {
				t.Errorf("cpuIdentity = %q, want %q", got, tt.want)
			}
		})
	}
}
