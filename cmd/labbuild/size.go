package main

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
)

// A size is a number of bytes. As a flag it reads "16G", "512M", "64K" (binary
// units: 1G is 2^30 bytes) or a plain number of bytes.
type size int64

// parseSize parses text such as "16G" or "1048576". Zero is not a size.
func parseSize(text string) (size, error) {
	number, unit := text, int64(1)
	for suffix, factor := range map[string]int64{"K": 1 << 10, "M": 1 << 20, "G": 1 << 30, "T": 1 << 40} {
		if trimmed, ok := strings.CutSuffix(text, suffix); ok {
			number, unit = trimmed, factor
		}
	}
	n, err := strconv.ParseInt(number, 10, 64)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid size %q: want a positive number of bytes, or a number with the suffix K, M, G or T", text)
	}
	if n > math.MaxInt64/unit {
		return 0, fmt.Errorf("size %q is too large", text)
	}
	return size(n * unit), nil
}

func (s *size) String() string {
	if s == nil || *s == 0 {
		return ""
	}
	return strconv.FormatInt(int64(*s), 10)
}

func (s *size) Set(text string) error {
	parsed, err := parseSize(text)
	if err != nil {
		return err
	}
	*s = parsed
	return nil
}

// physicalMemory returns the machine's memory in bytes.
func physicalMemory() (int64, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	for line := range strings.Lines(string(data)) {
		if rest, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			kilobytes, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("parse MemTotal: %w", err)
			}
			return kilobytes << 10, nil
		}
	}
	return 0, errors.New("no MemTotal in /proc/meminfo")
}
