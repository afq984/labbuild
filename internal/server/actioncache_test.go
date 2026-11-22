package server

import (
	"bytes"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"github.com/afq984/labbuild/internal/actioncache"
	"github.com/afq984/labbuild/internal/digest"
	"github.com/afq984/labbuild/internal/environment"
)

// putResult records result as the cached result of a new action without
// platform properties and returns the action digest.
func (e *testEnv) putResult(t *testing.T, name string, result *repb.ActionResult) digest.Digest {
	t.Helper()
	action := e.newAction(t, name)
	e.putResultFor(t, action, result)
	return action
}

// putResultFor records result as the cached result of the action, in the
// current default environment.
func (e *testEnv) putResultFor(t *testing.T, action digest.Digest, result *repb.ActionResult) {
	t.Helper()
	env, _ := e.environments.Resolve(nil)
	e.putEntry(t, action, &actioncache.Entry{Result: result, Environment: env})
}

func (e *testEnv) putEntry(t *testing.T, action digest.Digest, entry *actioncache.Entry) {
	t.Helper()
	if err := e.results.Put(t.Context(), action, entry); err != nil {
		t.Fatal(err)
	}
}

// rootFingerprint is the fingerprint of every root filesystem in the tests,
// so that only their names tell them apart.
const rootFingerprint = "rootfs:test"

// addRoots adds root filesystem environments with the given names.
func (e *testEnv) addRoots(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		if err := e.environments.AddRoot(name, "/roots/"+name, rootFingerprint); err != nil {
			t.Fatal(err)
		}
	}
}

func (e *testEnv) setDefault(t *testing.T, name string) {
	t.Helper()
	if err := e.environments.SetDefault(name); err != nil {
		t.Fatal(err)
	}
}

func withContainerImage(name string) func(*repb.Action) {
	return func(a *repb.Action) {
		a.Platform = &repb.Platform{Properties: []*repb.Platform_Property{{Name: "container-image", Value: name}}}
	}
}

func (e *testEnv) getResult(t *testing.T, action digest.Digest, mutate ...func(*repb.GetActionResultRequest)) (*repb.ActionResult, error) {
	req := &repb.GetActionResultRequest{ActionDigest: action.Proto()}
	for _, m := range mutate {
		m(req)
	}
	return e.actionCache.GetActionResult(t.Context(), req)
}

// completeResult is a result whose blobs are all in the CAS: an output file,
// stdout, stderr and an output directory with a subdirectory.
type completeResult struct {
	result                    *repb.ActionResult
	file, stdout, stderr      digest.Digest
	tree, rootFile, childFile digest.Digest
}

func newCompleteResult(t *testing.T, env *testEnv) completeResult {
	t.Helper()
	c := completeResult{
		file:      env.put(t, []byte("output file")),
		stdout:    env.put(t, []byte("standard output")),
		stderr:    env.put(t, []byte("standard error")),
		rootFile:  env.put(t, []byte("file in the root")),
		childFile: env.put(t, []byte("file in a subdirectory")),
	}
	child := &repb.Directory{Files: []*repb.FileNode{{Name: "child", Digest: c.childFile.Proto()}}}
	childDigest := env.putMessage(t, child)
	root := &repb.Directory{
		Files:       []*repb.FileNode{{Name: "root", Digest: c.rootFile.Proto()}},
		Directories: []*repb.DirectoryNode{{Name: "sub", Digest: childDigest.Proto()}},
	}
	c.tree = env.putMessage(t, &repb.Tree{Root: root, Children: []*repb.Directory{child}})
	c.result = &repb.ActionResult{
		OutputFiles:       []*repb.OutputFile{{Path: "out/file", Digest: c.file.Proto()}},
		OutputDirectories: []*repb.OutputDirectory{{Path: "out/dir", TreeDigest: c.tree.Proto()}},
		StdoutDigest:      c.stdout.Proto(),
		StderrDigest:      c.stderr.Proto(),
		ExitCode:          0,
	}
	return c
}

func TestGetActionResult(t *testing.T) {
	env := newTestEnv(t)
	c := newCompleteResult(t, env)
	action := env.putResult(t, "complete", c.result)

	got, err := env.getResult(t, action)
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got, c.result) {
		t.Errorf("result = %v, want %v", got, c.result)
	}
}

func TestGetActionResultWithEmptyBlobs(t *testing.T) {
	// The empty blob is always in the CAS, even if nobody uploaded it.
	env := newTestEnv(t)
	action := env.putResult(t, "empty", &repb.ActionResult{
		OutputFiles:  []*repb.OutputFile{{Path: "empty", Digest: digest.Empty.Proto()}},
		StdoutDigest: digest.Empty.Proto(),
	})
	if _, err := env.getResult(t, action); err != nil {
		t.Fatal(err)
	}
}

func TestGetActionResultNotCached(t *testing.T) {
	env := newTestEnv(t)
	_, err := env.getResult(t, digest.OfBytes([]byte("unknown action")))
	wantCode(t, err, codes.NotFound)
}

func TestGetActionResultIncomplete(t *testing.T) {
	absent := digest.OfBytes([]byte("not in the CAS"))
	tests := []struct {
		name string
		// mutate makes one blob of the complete result unavailable and
		// returns the result to cache.
		mutate func(t *testing.T, env *testEnv, c completeResult) *repb.ActionResult
	}{
		{"output file", func(t *testing.T, env *testEnv, c completeResult) *repb.ActionResult {
			c.result.OutputFiles = append(c.result.OutputFiles, &repb.OutputFile{Path: "gone", Digest: absent.Proto()})
			return c.result
		}},
		{"stdout", func(t *testing.T, env *testEnv, c completeResult) *repb.ActionResult {
			c.result.StdoutDigest = absent.Proto()
			return c.result
		}},
		{"stderr", func(t *testing.T, env *testEnv, c completeResult) *repb.ActionResult {
			c.result.StderrDigest = absent.Proto()
			return c.result
		}},
		{"tree blob", func(t *testing.T, env *testEnv, c completeResult) *repb.ActionResult {
			c.result.OutputDirectories[0].TreeDigest = absent.Proto()
			return c.result
		}},
		{"file in the root of a tree", func(t *testing.T, env *testEnv, c completeResult) *repb.ActionResult {
			tree := &repb.Tree{Root: &repb.Directory{Files: []*repb.FileNode{{Name: "gone", Digest: absent.Proto()}}}}
			c.result.OutputDirectories[0].TreeDigest = env.putMessage(t, tree).Proto()
			return c.result
		}},
		{"file in a subdirectory of a tree", func(t *testing.T, env *testEnv, c completeResult) *repb.ActionResult {
			tree := &repb.Tree{
				Root:     &repb.Directory{},
				Children: []*repb.Directory{{Files: []*repb.FileNode{{Name: "gone", Digest: absent.Proto()}}}},
			}
			c.result.OutputDirectories[0].TreeDigest = env.putMessage(t, tree).Proto()
			return c.result
		}},
		{"root directory digest", func(t *testing.T, env *testEnv, c completeResult) *repb.ActionResult {
			c.result.OutputDirectories[0].RootDirectoryDigest = absent.Proto()
			return c.result
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t)
			c := newCompleteResult(t, env)
			action := env.putResult(t, tt.name, tt.mutate(t, env, c))
			_, err := env.getResult(t, action)
			wantCode(t, err, codes.NotFound)
		})
	}
}

func TestGetActionResultInternalErrors(t *testing.T) {
	tests := []struct {
		name   string
		result func(t *testing.T, env *testEnv) *repb.ActionResult
	}{
		{"invalid digest", func(t *testing.T, env *testEnv) *repb.ActionResult {
			return &repb.ActionResult{OutputFiles: []*repb.OutputFile{{Path: "f", Digest: &repb.Digest{Hash: "bad"}}}}
		}},
		{"output file without digest", func(t *testing.T, env *testEnv) *repb.ActionResult {
			return &repb.ActionResult{OutputFiles: []*repb.OutputFile{{Path: "f"}}}
		}},
		{"output directory without tree", func(t *testing.T, env *testEnv) *repb.ActionResult {
			return &repb.ActionResult{OutputDirectories: []*repb.OutputDirectory{{Path: "d"}}}
		}},
		{"tree that is not a tree", func(t *testing.T, env *testEnv) *repb.ActionResult {
			d := env.put(t, []byte{0xff, 0xff, 0xff})
			return &repb.ActionResult{OutputDirectories: []*repb.OutputDirectory{{Path: "d", TreeDigest: d.Proto()}}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t)
			action := env.putResult(t, tt.name, tt.result(t, env))
			_, err := env.getResult(t, action)
			wantCode(t, err, codes.Internal)
		})
	}
}

func TestGetActionResultInline(t *testing.T) {
	env := newTestEnv(t)
	c := newCompleteResult(t, env)
	// Stored raw output must not leak to clients that did not ask for it.
	c.result.StdoutRaw = []byte("stale")
	action := env.putResult(t, "inline", c.result)

	tests := []struct {
		name           string
		stdout, stderr bool
		wantOut        string
		wantErr        string
	}{
		{"neither", false, false, "", ""},
		{"stdout", true, false, "standard output", ""},
		{"stderr", false, true, "", "standard error"},
		{"both", true, true, "standard output", "standard error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := env.getResult(t, action, func(r *repb.GetActionResultRequest) {
				r.InlineStdout, r.InlineStderr = tt.stdout, tt.stderr
			})
			if err != nil {
				t.Fatal(err)
			}
			if string(got.GetStdoutRaw()) != tt.wantOut || string(got.GetStderrRaw()) != tt.wantErr {
				t.Errorf("raw output = %q, %q; want %q, %q", got.GetStdoutRaw(), got.GetStderrRaw(), tt.wantOut, tt.wantErr)
			}
			if got.GetStdoutDigest().GetHash() != c.stdout.Hash() {
				t.Error("stdout digest was dropped")
			}
		})
	}
}

func TestGetActionResultInlineSizeLimit(t *testing.T) {
	env := newTestEnv(t)
	big := env.put(t, bytes.Repeat([]byte("x"), maxInlineOutputSize+1))
	fits := env.put(t, bytes.Repeat([]byte("y"), maxInlineOutputSize))
	action := env.putResult(t, "big", &repb.ActionResult{StdoutDigest: big.Proto(), StderrDigest: fits.Proto()})

	got, err := env.getResult(t, action, func(r *repb.GetActionResultRequest) { r.InlineStdout, r.InlineStderr = true, true })
	if err != nil {
		t.Fatal(err)
	}
	if len(got.GetStdoutRaw()) != 0 {
		t.Errorf("stdout of %d bytes was inlined, over the limit", len(got.GetStdoutRaw()))
	}
	if len(got.GetStderrRaw()) != maxInlineOutputSize {
		t.Errorf("stderr of %d bytes inlined, want %d", len(got.GetStderrRaw()), maxInlineOutputSize)
	}
}

func TestGetActionResultRejectsBadRequests(t *testing.T) {
	env := newTestEnv(t)
	action := env.putResult(t, "any", &repb.ActionResult{})
	tests := map[string]func(*repb.GetActionResultRequest){
		"instance name":   func(r *repb.GetActionResultRequest) { r.InstanceName = "main" },
		"digest function": func(r *repb.GetActionResultRequest) { r.DigestFunction = repb.DigestFunction_SHA512 },
		"bad digest":      func(r *repb.GetActionResultRequest) { r.ActionDigest = &repb.Digest{Hash: "bad"} },
		"no digest":       func(r *repb.GetActionResultRequest) { r.ActionDigest = nil },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := env.getResult(t, action, mutate)
			wantCode(t, err, codes.InvalidArgument)
		})
	}
}

func TestUpdateActionResultIsDenied(t *testing.T) {
	env := newTestEnv(t)
	action := digest.OfBytes([]byte("action"))
	result := &repb.ActionResult{ExitCode: 0, StdoutRaw: []byte("hi")}

	for _, instance := range []string{"", "main"} {
		_, err := env.actionCache.UpdateActionResult(t.Context(), &repb.UpdateActionResultRequest{
			InstanceName: instance,
			ActionDigest: action.Proto(),
			ActionResult: result,
		})
		wantCode(t, err, codes.PermissionDenied)
	}
	if _, err := env.results.Get(t.Context(), action); err == nil {
		t.Error("a denied update was stored")
	}
}

func TestGetActionResultEnvironmentMismatch(t *testing.T) {
	tests := map[string]struct {
		platform func(*repb.Action)
		env      environment.Environment
	}{
		"changed fingerprint": {nil, environment.Environment{Name: environment.HostName, Fingerprint: "an older fingerprint"}},
		"unknown environment": {nil, environment.Environment{Name: "removed", Fingerprint: "any"}},
		"no environment":      {nil, environment.Environment{}},
		"other environment":   {nil, environment.Environment{Name: "a", Fingerprint: rootFingerprint}},
		"removed root":        {withContainerImage("removed"), environment.Environment{Name: "removed", Fingerprint: "any"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t)
			e.addRoots(t, "a")
			c := newCompleteResult(t, e)
			var mutate []func(*repb.Action)
			if tt.platform != nil {
				mutate = append(mutate, tt.platform)
			}
			action := e.newAction(t, "stale "+name, mutate...)
			e.putEntry(t, action, &actioncache.Entry{Result: c.result, Environment: tt.env})
			_, err := e.getResult(t, action)
			wantCode(t, err, codes.NotFound)
		})
	}
}

func TestGetActionResultWithoutAction(t *testing.T) {
	// The entry is fine, but there is no Action to tell which environment
	// the action selects now.
	e := newTestEnv(t)
	c := newCompleteResult(t, e)
	action := digest.OfBytes([]byte("an action that is not in the CAS"))
	e.putResultFor(t, action, c.result)
	_, err := e.getResult(t, action)
	wantCode(t, err, codes.NotFound)
}

func TestGetActionResultFollowsTheDefault(t *testing.T) {
	e := newTestEnv(t)
	e.addRoots(t, "a", "b")
	e.setDefault(t, "a")
	c := newCompleteResult(t, e)
	action := e.putResult(t, "no properties", c.result)
	named := e.newAction(t, "names a", withContainerImage("a"))
	e.putResultFor(t, named, c.result)

	if _, err := e.getResult(t, action); err != nil {
		t.Fatalf("with an unchanged default: %v", err)
	}

	e.setDefault(t, "b")
	_, err := e.getResult(t, action)
	wantCode(t, err, codes.NotFound)
	if _, err := e.getResult(t, named); err != nil {
		t.Errorf("an action that names its environment missed after the default changed: %v", err)
	}

	e.setDefault(t, "a")
	if _, err := e.getResult(t, action); err != nil {
		t.Errorf("after changing the default back: %v", err)
	}
}
