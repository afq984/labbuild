//go:build !linux

package environment

import (
	"context"
	"errors"
	"fmt"
)

// HostFingerprint requires Linux, like the sandbox it describes.
func HostFingerprint(context.Context) (string, error) {
	return "", fmt.Errorf("fingerprint the host: %w", errors.ErrUnsupported)
}

// RootFingerprint requires Linux, like the sandbox it describes.
func RootFingerprint(context.Context, string) (string, error) {
	return "", fmt.Errorf("fingerprint a root filesystem: %w", errors.ErrUnsupported)
}
