package server

import (
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
)

func TestGetCapabilities(t *testing.T) {
	env := newTestEnv(t)
	got, err := env.capabilities.GetCapabilities(t.Context(), &repb.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatal(err)
	}

	cache := got.GetCacheCapabilities()
	if fns := cache.GetDigestFunctions(); len(fns) != 1 || fns[0] != repb.DigestFunction_SHA256 {
		t.Errorf("digest functions = %v, want [SHA256]", fns)
	}
	if cache.GetActionCacheUpdateCapabilities().GetUpdateEnabled() {
		t.Error("action cache updates are advertised as enabled")
	}
	if got := cache.GetMaxBatchTotalSizeBytes(); got != 4<<20 {
		t.Errorf("max batch total size = %d, want %d", got, 4<<20)
	}
	if got := cache.GetSymlinkAbsolutePathStrategy(); got != repb.SymlinkAbsolutePathStrategy_DISALLOWED {
		t.Errorf("symlink strategy = %v, want DISALLOWED", got)
	}
	if compressors := cache.GetSupportedCompressors(); len(compressors) != 1 || compressors[0] != repb.Compressor_ZSTD {
		t.Errorf("supported compressors = %v, want [ZSTD]", compressors)
	}
	if compressors := cache.GetSupportedBatchUpdateCompressors(); len(compressors) != 0 {
		t.Errorf("supported batch update compressors = %v, want none", compressors)
	}
	if got.GetExecutionCapabilities().GetExecEnabled() {
		t.Error("execution is advertised as enabled without an executor")
	}
	if low := got.GetLowApiVersion(); low.GetMajor() != 2 || low.GetMinor() != 0 {
		t.Errorf("low API version = %v, want 2.0", low)
	}
	if high := got.GetHighApiVersion(); high.GetMajor() != 2 || high.GetMinor() != 13 {
		t.Errorf("high API version = %v, want 2.13", high)
	}
}

func TestGetCapabilitiesRejectsInstanceName(t *testing.T) {
	env := newTestEnv(t)
	_, err := env.capabilities.GetCapabilities(t.Context(), &repb.GetCapabilitiesRequest{InstanceName: "main"})
	wantCode(t, err, codes.InvalidArgument)
}

func TestGetCapabilitiesWithExecutor(t *testing.T) {
	env := newTestEnv(t, withExecutor(&fakeExecutor{}))
	got, err := env.capabilities.GetCapabilities(t.Context(), &repb.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !got.GetExecutionCapabilities().GetExecEnabled() {
		t.Error("execution is not advertised as enabled")
	}
}
