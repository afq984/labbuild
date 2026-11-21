package digest

import (
	"strings"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
)

const emptyHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func TestOfBytes(t *testing.T) {
	if Empty.Hash() != emptyHash || Empty.Size() != 0 {
		t.Errorf("Empty = %v, want %s/0", Empty, emptyHash)
	}
	d := OfBytes([]byte("hello"))
	want := "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824/5"
	if d.String() != want {
		t.Errorf("OfBytes(hello) = %v, want %s", d, want)
	}
}

func TestNew(t *testing.T) {
	tests := []struct {
		name    string
		hash    string
		size    int64
		wantErr bool
	}{
		{"valid", emptyHash, 0, false},
		{"too short", emptyHash[1:], 0, true},
		{"too long", emptyHash + "0", 0, true},
		{"uppercase", strings.ToUpper(emptyHash), 0, true},
		{"not hex", "g" + emptyHash[1:], 0, true},
		{"negative size", emptyHash, -1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.hash, tt.size)
			if (err != nil) != tt.wantErr {
				t.Errorf("New(%q, %d) error = %v, wantErr %v", tt.hash, tt.size, err, tt.wantErr)
			}
		})
	}
}

func TestFromProto(t *testing.T) {
	if _, err := FromProto(nil); err == nil {
		t.Error("FromProto(nil) succeeded, want error")
	}
	d, err := FromProto(&repb.Digest{Hash: emptyHash, SizeBytes: 0})
	if err != nil {
		t.Fatalf("FromProto: %v", err)
	}
	if d != Empty {
		t.Errorf("FromProto = %v, want %v", d, Empty)
	}
	p := d.Proto()
	if p.GetHash() != emptyHash || p.GetSizeBytes() != 0 {
		t.Errorf("Proto() = %v, want %s/0", p, emptyHash)
	}
}

func TestHasher(t *testing.T) {
	h := NewHasher()
	h.Write([]byte("hel"))
	h.Write([]byte("lo"))
	if got, want := h.Digest(), OfBytes([]byte("hello")); got != want {
		t.Errorf("Hasher.Digest() = %v, want %v", got, want)
	}
}
