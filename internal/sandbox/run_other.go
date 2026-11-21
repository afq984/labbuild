//go:build !linux

package sandbox

import (
	"context"
	"errors"
	"fmt"
)

// Run requires Linux namespaces.
func Run(context.Context, Spec) (Result, error) {
	return Result{}, fmt.Errorf("Bubblewrap requires Linux: %w", errors.ErrUnsupported)
}
