package server

import (
	"testing"
	"time"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/afq984/labbuild/internal/digest"
)

func TestOperationsAreForgottenAfterRetention(t *testing.T) {
	var scheduled []func()
	var after []time.Duration
	ops := newOperations()
	ops.afterFunc = func(d time.Duration, f func()) {
		after = append(after, d)
		scheduled = append(scheduled, f)
	}

	running := ops.start(digest.Empty.Proto())
	finished := ops.start(digest.Empty.Proto())
	ops.finish(finished, &repb.ExecuteResponse{})

	if len(scheduled) != 1 || after[0] != 10*time.Minute {
		t.Fatalf("scheduled %v, want one removal after 10 minutes", after)
	}
	for _, op := range []*operation{running, finished} {
		if _, ok := ops.get(op.name); !ok {
			t.Errorf("%s is not known before the retention time", op.name)
		}
	}
	scheduled[0]()
	if _, ok := ops.get(finished.name); ok {
		t.Error("a finished operation is still known after the retention time")
	}
	if _, ok := ops.get(running.name); !ok {
		t.Error("a running operation was forgotten")
	}
}

func TestOperationNamesAreUnique(t *testing.T) {
	ops := newOperations()
	seen := map[string]bool{}
	for range 100 {
		name := ops.start(digest.Empty.Proto()).name
		if seen[name] {
			t.Fatalf("name %q was used twice", name)
		}
		seen[name] = true
	}
}
