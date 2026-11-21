package main

import (
	"strings"
	"testing"
)

func TestParseSize(t *testing.T) {
	for _, test := range []struct {
		text string
		want size
	}{
		{"1", 1},
		{"1048576", 1 << 20},
		{"64K", 64 << 10},
		{"512M", 512 << 20},
		{"16G", 16 << 30},
		{"2T", 2 << 40},
	} {
		got, err := parseSize(test.text)
		if err != nil || got != test.want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", test.text, got, err, test.want)
		}
	}
}

func TestParseSizeRejects(t *testing.T) {
	for _, text := range []string{"", "0", "0G", "-1", "-1G", "G", "1.5G", "1g", "1GB", "1 G", " 1", "0x10", "10000000000T", "9223372036854775808"} {
		if got, err := parseSize(text); err == nil {
			t.Errorf("parseSize(%q) = %d, want an error", text, got)
		}
	}
}

func TestMemoryFlags(t *testing.T) {
	var stderr strings.Builder
	cfg, _, ok := parseServeFlags([]string{
		"--data-dir", "d", "--token-file", "t", "--action-memory", "16G", "--total-action-memory", "512M",
	}, &stderr)
	if !ok || cfg.actionMemory != 16<<30 || cfg.totalActionMemory != 512<<20 {
		t.Errorf("parsed (%d, %d, %v), want 16G and 512M; stderr: %s", cfg.actionMemory, cfg.totalActionMemory, ok, stderr.String())
	}
	if _, _, ok := parseServeFlags([]string{"--data-dir", "d", "--token-file", "t", "--action-memory", "lots"}, &stderr); ok {
		t.Error("accepted --action-memory=lots")
	}
}
