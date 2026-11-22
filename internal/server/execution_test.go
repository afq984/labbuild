package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/afq984/labbuild/internal/actioncache"
	"github.com/afq984/labbuild/internal/digest"
	"github.com/afq984/labbuild/internal/environment"
	"github.com/afq984/labbuild/internal/execution"
)

// fakeExecutor is an execution.Executor that returns what its fn says. It
// records the requests it gets.
type fakeExecutor struct {
	fn func(ctx context.Context, req execution.Request) (execution.Outcome, error)

	mu       sync.Mutex
	requests []execution.Request
}

func (f *fakeExecutor) Execute(ctx context.Context, req execution.Request) (execution.Outcome, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()
	if f.fn == nil {
		return execution.Outcome{Result: &repb.ActionResult{}}, nil
	}
	return f.fn(ctx, req)
}

func (f *fakeExecutor) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// returning makes an executor that returns the outcome.
func returning(o execution.Outcome, err error) *fakeExecutor {
	return &fakeExecutor{fn: func(context.Context, execution.Request) (execution.Outcome, error) { return o, err }}
}

func withExecutor(e execution.Executor) configOption {
	return func(c *Config) { c.Executor = e }
}

// newAction stores an action, with its command and input root, in the CAS and
// returns its digest. The action's content differs for every name.
func (e *testEnv) newAction(t *testing.T, name string, mutate ...func(*repb.Action)) digest.Digest {
	t.Helper()
	action := &repb.Action{
		CommandDigest:   e.put(t, []byte("command "+name)).Proto(),
		InputRootDigest: e.putDirectory(t, name).Proto(),
	}
	for _, m := range mutate {
		m(action)
	}
	return e.putMessage(t, action)
}

// execute runs Execute and returns all the operations it streamed.
func (e *testEnv) execute(t *testing.T, action digest.Digest, mutate ...func(*repb.ExecuteRequest)) ([]*longrunningpb.Operation, error) {
	t.Helper()
	req := &repb.ExecuteRequest{ActionDigest: action.Proto()}
	for _, m := range mutate {
		m(req)
	}
	stream, err := e.execution.Execute(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return collect(stream)
}

func collect(stream grpc.ServerStreamingClient[longrunningpb.Operation]) ([]*longrunningpb.Operation, error) {
	var ops []*longrunningpb.Operation
	for {
		op, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return ops, nil
		}
		if err != nil {
			return ops, err
		}
		ops = append(ops, op)
	}
}

// finalResponse returns the ExecuteResponse of the last operation, which must
// be done.
func finalResponse(t *testing.T, ops []*longrunningpb.Operation) *repb.ExecuteResponse {
	t.Helper()
	if len(ops) == 0 {
		t.Fatal("no operations were streamed")
	}
	last := ops[len(ops)-1]
	if !last.GetDone() {
		t.Fatalf("last operation is not done: %v", last)
	}
	resp := &repb.ExecuteResponse{}
	if err := last.GetResponse().UnmarshalTo(resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func metadata(t *testing.T, op *longrunningpb.Operation) *repb.ExecuteOperationMetadata {
	t.Helper()
	m := &repb.ExecuteOperationMetadata{}
	if err := op.GetMetadata().UnmarshalTo(m); err != nil {
		t.Fatal(err)
	}
	return m
}

func wantStatus(t *testing.T, resp *repb.ExecuteResponse, want codes.Code) {
	t.Helper()
	if got := codes.Code(resp.GetStatus().GetCode()); got != want {
		t.Fatalf("response status = %v (%s), want code %v", got, resp.GetStatus().GetMessage(), want)
	}
}

// missingSubjects returns the subjects of the MISSING violations in a gRPC
// error, or fails the test if it has no PreconditionFailure.
func missingSubjects(t *testing.T, err error) []string {
	t.Helper()
	wantCode(t, err, codes.FailedPrecondition)
	return violations(t, status.Convert(err).Proto())
}

func violations(t *testing.T, st *rpcstatus.Status) []string {
	t.Helper()
	var subjects []string
	for _, d := range st.GetDetails() {
		failure := &errdetails.PreconditionFailure{}
		if err := d.UnmarshalTo(failure); err != nil {
			t.Fatal(err)
		}
		for _, v := range failure.GetViolations() {
			if v.GetType() != "MISSING" {
				t.Errorf("violation type = %q, want MISSING", v.GetType())
			}
			subjects = append(subjects, v.GetSubject())
		}
	}
	if len(subjects) == 0 {
		t.Fatal("no PreconditionFailure violations in the error")
	}
	return subjects
}

func (e *testEnv) cached(t *testing.T, action digest.Digest) (*actioncache.Entry, bool) {
	t.Helper()
	entry, err := e.results.Get(t.Context(), action)
	if errors.Is(err, actioncache.ErrNotFound) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return entry, true
}

func TestExecute(t *testing.T) {
	stdout := []byte("hello")
	exec := &fakeExecutor{}
	env := newTestEnv(t, withExecutor(exec))
	exec.fn = func(ctx context.Context, req execution.Request) (execution.Outcome, error) {
		return execution.Outcome{Result: &repb.ActionResult{StdoutDigest: env.put(t, stdout).Proto()}}, nil
	}
	action := env.newAction(t, "run", func(a *repb.Action) {
		a.Platform = &repb.Platform{Properties: []*repb.Platform_Property{{Name: "OSFamily", Value: "linux"}}}
	})

	ops, err := env.execute(t, action)
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 2 {
		t.Fatalf("got %d operations, want a running one and a done one", len(ops))
	}
	first, last := ops[0], ops[1]
	if first.GetDone() || metadata(t, first).GetStage() != repb.ExecutionStage_EXECUTING {
		t.Errorf("first operation = %v, want running in stage EXECUTING", first)
	}
	if got := metadata(t, first).GetActionDigest().GetHash(); got != action.Hash() {
		t.Errorf("metadata action digest = %q, want %q", got, action.Hash())
	}
	if !strings.HasPrefix(first.GetName(), "operations/") || last.GetName() != first.GetName() {
		t.Errorf("operation names = %q, %q; want the same name starting with operations/", first.GetName(), last.GetName())
	}
	resp := finalResponse(t, ops)
	wantStatus(t, resp, codes.OK)
	if resp.GetCachedResult() || resp.GetResult().GetStdoutDigest().GetHash() != digest.OfBytes(stdout).Hash() {
		t.Errorf("response = %v, want an executed result with the stdout digest", resp)
	}

	if exec.calls() != 1 {
		t.Fatalf("executor ran %d times, want 1", exec.calls())
	}
	req := exec.requests[0]
	host, _ := env.environments.Resolve(nil)
	if req.ActionDigest != action || req.Environment != host || req.Action.GetCommandDigest() == nil {
		t.Errorf("executor request = %+v, want the action %v in the host environment", req, action)
	}
}

func TestExecuteCachesCleanResults(t *testing.T) {
	exec := returning(execution.Outcome{Result: &repb.ActionResult{ExitCode: 0, StdoutRaw: []byte("x")}}, nil)
	env := newTestEnv(t, withExecutor(exec))
	action := env.newAction(t, "cache")

	if _, err := env.execute(t, action); err != nil {
		t.Fatal(err)
	}
	entry, ok := env.cached(t, action)
	if !ok {
		t.Fatal("a clean result was not cached")
	}
	host, _ := env.environments.Resolve(nil)
	if entry.Environment != host {
		t.Errorf("cached environment = %+v, want %+v", entry.Environment, host)
	}

	// The next request is served from the cache.
	ops, err := env.execute(t, action)
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 1 {
		t.Errorf("a cache hit streamed %d operations, want only the done one", len(ops))
	}
	if resp := finalResponse(t, ops); !resp.GetCachedResult() {
		t.Error("cache hit is not marked cached_result")
	}
	if exec.calls() != 1 {
		t.Errorf("executor ran %d times, want 1", exec.calls())
	}
}

func TestExecuteSkipCacheLookup(t *testing.T) {
	exec := returning(execution.Outcome{Result: &repb.ActionResult{}}, nil)
	env := newTestEnv(t, withExecutor(exec))
	action := env.newAction(t, "skip")

	if _, err := env.execute(t, action); err != nil {
		t.Fatal(err)
	}
	ops, err := env.execute(t, action, func(r *repb.ExecuteRequest) { r.SkipCacheLookup = true })
	if err != nil {
		t.Fatal(err)
	}
	if resp := finalResponse(t, ops); resp.GetCachedResult() {
		t.Error("a skipped lookup was served from the cache")
	}
	if exec.calls() != 2 {
		t.Errorf("executor ran %d times, want 2", exec.calls())
	}
}

func TestExecuteInlinesOutputOnRequest(t *testing.T) {
	exec := &fakeExecutor{}
	env := newTestEnv(t, withExecutor(exec))
	stdout := env.put(t, []byte("out"))
	exec.fn = func(context.Context, execution.Request) (execution.Outcome, error) {
		return execution.Outcome{Result: &repb.ActionResult{StdoutDigest: stdout.Proto()}}, nil
	}
	action := env.newAction(t, "inline")

	ops, err := env.execute(t, action, func(r *repb.ExecuteRequest) { r.InlineStdout = true })
	if err != nil {
		t.Fatal(err)
	}
	if got := finalResponse(t, ops).GetResult().GetStdoutRaw(); string(got) != "out" {
		t.Errorf("stdout_raw = %q, want out", got)
	}
	cached, _ := env.cached(t, action)
	if len(cached.Result.GetStdoutRaw()) != 0 {
		t.Error("inlined output leaked into the action cache")
	}

	ops, err = env.execute(t, action) // a hit, without the hint
	if err != nil {
		t.Fatal(err)
	}
	if got := finalResponse(t, ops).GetResult().GetStdoutRaw(); len(got) != 0 {
		t.Errorf("stdout_raw = %q, want none without inline_stdout", got)
	}
}

func TestExecuteIgnoresStaleCacheEntry(t *testing.T) {
	exec := returning(execution.Outcome{Result: &repb.ActionResult{ExitCode: 0}}, nil)
	env := newTestEnv(t, withExecutor(exec))
	action := env.newAction(t, "stale")
	stale := &actioncache.Entry{
		Result:      &repb.ActionResult{ExitCode: 0, StdoutRaw: []byte("old")},
		Environment: environment.Environment{Name: environment.HostName, Fingerprint: "older"},
	}
	if err := env.results.Put(t.Context(), action, stale); err != nil {
		t.Fatal(err)
	}

	ops, err := env.execute(t, action)
	if err != nil {
		t.Fatal(err)
	}
	if resp := finalResponse(t, ops); resp.GetCachedResult() {
		t.Error("an entry from another environment fingerprint was a hit")
	}
	if exec.calls() != 1 {
		t.Errorf("executor ran %d times, want 1", exec.calls())
	}
	entry, _ := env.cached(t, action)
	if current, _ := env.environments.Fingerprint(environment.HostName); entry.Environment.Fingerprint != current {
		t.Errorf("the stale entry was not replaced: fingerprint %q", entry.Environment.Fingerprint)
	}
}

func TestExecuteDoesNotCacheWhenEnvironmentChanged(t *testing.T) {
	var env *testEnv
	exec := &fakeExecutor{fn: func(context.Context, execution.Request) (execution.Outcome, error) {
		env.environments.SetFingerprint(environment.HostName, "host:after")
		return execution.Outcome{Result: &repb.ActionResult{ExitCode: 0, ExecutionMetadata: &repb.ExecutedActionMetadata{Worker: "w"}}}, nil
	}}
	env = newTestEnv(t, withExecutor(exec))
	action := env.newAction(t, "changing host")

	ops, err := env.execute(t, action)
	if err != nil {
		t.Fatal(err)
	}
	resp := finalResponse(t, ops)
	if got := resp.GetResult().GetExecutionMetadata().GetWorker(); got != "w" || resp.GetStatus().GetCode() != 0 {
		t.Errorf("response = %v, want the normal result", resp)
	}
	if _, ok := env.cached(t, action); ok {
		t.Error("a result produced while the environment changed was cached")
	}
}

func TestExecuteFollowsTheDefault(t *testing.T) {
	exec := returning(execution.Outcome{Result: &repb.ActionResult{}}, nil)
	env := newTestEnv(t, withExecutor(exec))
	env.addRoots(t, "a", "b")
	env.setDefault(t, "a")
	action := env.newAction(t, "default")

	for _, run := range []struct {
		defaultRoot string
		wantCached  bool
	}{
		{"a", false},
		{"a", true},
		{"b", false},
		{"b", true},
	} {
		env.setDefault(t, run.defaultRoot)
		ops, err := env.execute(t, action)
		if err != nil {
			t.Fatal(err)
		}
		if got := finalResponse(t, ops).GetCachedResult(); got != run.wantCached {
			t.Errorf("with default %s: cached_result = %v, want %v", run.defaultRoot, got, run.wantCached)
		}
	}
	if exec.calls() != 2 {
		t.Fatalf("executor ran %d times, want 2", exec.calls())
	}
	for i, want := range []string{"a", "b"} {
		if got := exec.requests[i].Environment.Name; got != want {
			t.Errorf("execution %d ran in %q, want %q", i, got, want)
		}
	}
}

func TestExecuteIgnoresIncompleteCacheEntry(t *testing.T) {
	exec := returning(execution.Outcome{Result: &repb.ActionResult{}}, nil)
	env := newTestEnv(t, withExecutor(exec))
	action := env.newAction(t, "incomplete")
	gone := digest.OfBytes([]byte("not in the CAS"))
	env.putResultFor(t, action, &repb.ActionResult{StdoutDigest: gone.Proto()})

	ops, err := env.execute(t, action)
	if err != nil {
		t.Fatal(err)
	}
	if resp := finalResponse(t, ops); resp.GetCachedResult() || exec.calls() != 1 {
		t.Errorf("incomplete entry: cached_result = %v, executor ran %d times; want a fresh run", resp.GetCachedResult(), exec.calls())
	}
}

func TestExecuteDoesNotCacheUnclean(t *testing.T) {
	tests := []struct {
		name       string
		action     func(*repb.Action)
		outcome    execution.Outcome
		err        error
		wantStatus codes.Code
		wantExit   int32
	}{
		{"non-zero exit code", nil, execution.Outcome{Result: &repb.ActionResult{ExitCode: 3}}, nil, codes.OK, 3},
		{"do_not_cache", func(a *repb.Action) { a.DoNotCache = true }, execution.Outcome{Result: &repb.ActionResult{}}, nil, codes.OK, 0},
		{"timeout", nil, execution.Outcome{Result: &repb.ActionResult{ExitCode: -1, StderrRaw: []byte("partial")}, TimedOut: true}, nil, codes.DeadlineExceeded, -1},
		{"timeout with exit code 0", nil, execution.Outcome{Result: &repb.ActionResult{}, TimedOut: true}, nil, codes.DeadlineExceeded, 0},
		{"message", nil, execution.Outcome{Result: &repb.ActionResult{}, Message: "out of memory"}, nil, codes.OK, 0},
		{"executor error", nil, execution.Outcome{}, errors.New("sandbox failed"), codes.Internal, 0},
		{"no result", nil, execution.Outcome{}, nil, codes.Internal, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t, withExecutor(returning(tt.outcome, tt.err)))
			var mutate []func(*repb.Action)
			if tt.action != nil {
				mutate = append(mutate, tt.action)
			}
			action := env.newAction(t, tt.name, mutate...)

			ops, err := env.execute(t, action)
			if err != nil {
				t.Fatal(err)
			}
			resp := finalResponse(t, ops)
			wantStatus(t, resp, tt.wantStatus)
			if resp.GetMessage() != tt.outcome.Message {
				t.Errorf("message = %q, want %q", resp.GetMessage(), tt.outcome.Message)
			}
			if tt.outcome.Result != nil && resp.GetResult().GetExitCode() != tt.wantExit {
				t.Errorf("exit code = %d, want %d", resp.GetResult().GetExitCode(), tt.wantExit)
			}
			if tt.outcome.TimedOut && string(resp.GetResult().GetStderrRaw()) != "partial" && tt.wantExit == -1 {
				t.Errorf("the partial result was dropped: %v", resp.GetResult())
			}
			if _, ok := env.cached(t, action); ok {
				t.Error("the result was cached")
			}
			if _, err := env.getResult(t, action); status.Code(err) != codes.NotFound {
				t.Errorf("GetActionResult error = %v, want NotFound", err)
			}
		})
	}
}

func TestExecuteReportsClassifiedErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want codes.Code
	}{
		{"invalid action", fmt.Errorf("the command has no arguments: %w", execution.ErrInvalidAction), codes.InvalidArgument},
		{"invalid output", fmt.Errorf("collect output: %w", execution.ErrInvalidOutput), codes.FailedPrecondition},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t, withExecutor(returning(execution.Outcome{}, tt.err)))
			action := env.newAction(t, tt.name)

			ops, err := env.execute(t, action)
			if err != nil {
				t.Fatal(err)
			}
			resp := finalResponse(t, ops)
			wantStatus(t, resp, tt.want)
			if got := resp.GetStatus().GetMessage(); got != tt.err.Error() {
				t.Errorf("message = %q, want %q", got, tt.err.Error())
			}
			if details := resp.GetStatus().GetDetails(); len(details) != 0 {
				t.Errorf("status has details %v, want none", details)
			}
			if _, ok := env.cached(t, action); ok {
				t.Error("the result was cached")
			}
		})
	}
}

func TestExecuteSurvivesCacheWriteFailure(t *testing.T) {
	var logs bytes.Buffer
	env := newTestEnv(t,
		withExecutor(returning(execution.Outcome{Result: &repb.ActionResult{}}, nil)),
		func(c *Config) {
			c.Results = failingStore{c.Results}
			c.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		})
	action := env.newAction(t, "write failure")

	ops, err := env.execute(t, action)
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, finalResponse(t, ops), codes.OK)
	if !strings.Contains(logs.String(), "cannot write the action cache") {
		t.Errorf("the failure was not logged: %q", logs.String())
	}
}

type failingStore struct{ actioncache.Store }

func (failingStore) Put(context.Context, digest.Digest, *actioncache.Entry) error {
	return errors.New("disk full")
}

func TestExecuteMissingBlobs(t *testing.T) {
	env := newTestEnv(t, withExecutor(&fakeExecutor{}))
	absent := digest.OfBytes([]byte("absent"))
	present := env.put(t, []byte("present"))
	newAction := func(command, root digest.Digest) digest.Digest {
		return env.putMessage(t, &repb.Action{CommandDigest: command.Proto(), InputRootDigest: root.Proto()})
	}
	absent2 := digest.OfBytes([]byte("absent 2"))

	t.Run("action", func(t *testing.T) {
		_, err := env.execute(t, absent)
		got := missingSubjects(t, err)
		if len(got) != 1 || got[0] != "blobs/"+absent.String() {
			t.Errorf("violations = %v, want blobs/%v", got, absent)
		}
	})
	t.Run("command", func(t *testing.T) {
		_, err := env.execute(t, newAction(absent, present))
		got := missingSubjects(t, err)
		if len(got) != 1 || got[0] != "blobs/"+absent.String() {
			t.Errorf("violations = %v, want blobs/%v", got, absent)
		}
	})
	t.Run("input root", func(t *testing.T) {
		_, err := env.execute(t, newAction(present, absent))
		got := missingSubjects(t, err)
		if len(got) != 1 || got[0] != "blobs/"+absent.String() {
			t.Errorf("violations = %v, want blobs/%v", got, absent)
		}
	})
	t.Run("both", func(t *testing.T) {
		_, err := env.execute(t, newAction(absent, absent2))
		got := missingSubjects(t, err)
		if len(got) != 2 {
			t.Errorf("violations = %v, want one per blob", got)
		}
	})
}

func TestExecuteMissingBlobsFromExecutor(t *testing.T) {
	absent := digest.OfBytes([]byte("input file"))
	other := digest.OfBytes([]byte("other input file"))
	exec := returning(execution.Outcome{}, &execution.MissingBlobsError{Digests: []digest.Digest{absent, other}})
	env := newTestEnv(t, withExecutor(exec))
	action := env.newAction(t, "inputs")

	ops, err := env.execute(t, action)
	if err != nil {
		t.Fatal(err)
	}
	resp := finalResponse(t, ops)
	wantStatus(t, resp, codes.FailedPrecondition)
	got := violations(t, resp.GetStatus())
	if len(got) != 2 || got[0] != "blobs/"+absent.String() || got[1] != "blobs/"+other.String() {
		t.Errorf("violations = %v, want the two input files", got)
	}
	if _, ok := env.cached(t, action); ok {
		t.Error("the failed execution was cached")
	}
}

func TestExecuteRejectsBadRequests(t *testing.T) {
	exec := &fakeExecutor{}
	env := newTestEnv(t, withExecutor(exec))
	good := env.newAction(t, "good")
	unknownPlatform := env.newAction(t, "platform", func(a *repb.Action) {
		a.Platform = &repb.Platform{Properties: []*repb.Platform_Property{{Name: "container-image", Value: "docker://x"}}}
	})
	notAnAction := env.put(t, []byte{0xff, 0xff, 0xff})
	noCommand := env.putMessage(t, &repb.Action{})

	tests := []struct {
		name   string
		action *repb.Digest
		mutate func(*repb.ExecuteRequest)
	}{
		{"instance name", good.Proto(), func(r *repb.ExecuteRequest) { r.InstanceName = "main" }},
		{"digest function", good.Proto(), func(r *repb.ExecuteRequest) { r.DigestFunction = repb.DigestFunction_SHA384 }},
		{"bad digest", &repb.Digest{Hash: "bad"}, nil},
		{"no digest", nil, nil},
		{"unknown platform property", unknownPlatform.Proto(), nil},
		{"action is not an action", notAnAction.Proto(), nil},
		{"action without command digest", noCommand.Proto(), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream, err := env.execution.Execute(t.Context(), func() *repb.ExecuteRequest {
				r := &repb.ExecuteRequest{ActionDigest: tt.action}
				if tt.mutate != nil {
					tt.mutate(r)
				}
				return r
			}())
			if err != nil {
				t.Fatal(err)
			}
			_, err = collect(stream)
			wantCode(t, err, codes.InvalidArgument)
		})
	}
	if exec.calls() != 0 {
		t.Errorf("executor ran %d times for rejected requests", exec.calls())
	}
}

func TestExecuteNotRegisteredWithoutExecutor(t *testing.T) {
	env := newTestEnv(t)
	_, err := env.execute(t, digest.OfBytes([]byte("x")))
	wantCode(t, err, codes.Unimplemented)
}

// blockingExecutor returns an executor that signals started when it runs and
// returns the outcome once release is closed.
func blockingExecutor(outcome execution.Outcome) (e *fakeExecutor, started chan struct{}, release chan struct{}) {
	started, release = make(chan struct{}), make(chan struct{})
	e = &fakeExecutor{fn: func(ctx context.Context, req execution.Request) (execution.Outcome, error) {
		close(started)
		select {
		case <-release:
			return outcome, nil
		case <-ctx.Done():
			return execution.Outcome{}, ctx.Err()
		}
	}}
	return e, started, release
}

func recvOp(t *testing.T, stream grpc.ServerStreamingClient[longrunningpb.Operation]) *longrunningpb.Operation {
	t.Helper()
	op, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	return op
}

func TestWaitExecutionDuringExecution(t *testing.T) {
	exec, started, release := blockingExecutor(execution.Outcome{Result: &repb.ActionResult{ExitCode: 0, StdoutRaw: []byte("done")}})
	env := newTestEnv(t, withExecutor(exec))
	action := env.newAction(t, "wait")

	executeStream, err := env.execution.Execute(t.Context(), &repb.ExecuteRequest{ActionDigest: action.Proto()})
	if err != nil {
		t.Fatal(err)
	}
	running := recvOp(t, executeStream)
	<-started

	waitStream, err := env.execution.WaitExecution(t.Context(), &repb.WaitExecutionRequest{Name: running.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	if op := recvOp(t, waitStream); op.GetDone() || op.GetName() != running.GetName() {
		t.Fatalf("WaitExecution first sent %v, want the running operation", op)
	}

	close(release)
	for name, stream := range map[string]grpc.ServerStreamingClient[longrunningpb.Operation]{"Execute": executeStream, "WaitExecution": waitStream} {
		rest, err := collect(stream)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		wantStatus(t, finalResponse(t, rest), codes.OK)
	}
}

func TestWaitExecutionAfterClientDisconnect(t *testing.T) {
	exec, started, release := blockingExecutor(execution.Outcome{Result: &repb.ActionResult{}})
	env := newTestEnv(t, withExecutor(exec))
	action := env.newAction(t, "disconnect")

	ctx, cancel := context.WithCancel(t.Context())
	executeStream, err := env.execution.Execute(ctx, &repb.ExecuteRequest{ActionDigest: action.Proto()})
	if err != nil {
		t.Fatal(err)
	}
	running := recvOp(t, executeStream)
	<-started
	cancel()
	if _, err := collect(executeStream); status.Code(err) != codes.Canceled {
		t.Fatalf("the cancelled stream ended with %v, want Canceled", err)
	}

	// The execution goes on without its client, and its result is cached.
	waitStream, err := env.execution.WaitExecution(t.Context(), &repb.WaitExecutionRequest{Name: running.GetName()})
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	ops, err := collect(waitStream)
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, finalResponse(t, ops), codes.OK)
	if _, ok := env.cached(t, action); !ok {
		t.Error("the result of the abandoned execution was not cached")
	}
}

func TestShutdownWaitsForDetachedExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lifetime, cancelLifetime := context.WithCancel(t.Context())
		defer cancelLifetime()
		executorCanceled := make(chan struct{})
		release := make(chan struct{})
		releaseExecutor := sync.OnceFunc(func() { close(release) })
		defer releaseExecutor()
		exec := &fakeExecutor{fn: func(ctx context.Context, _ execution.Request) (execution.Outcome, error) {
			<-ctx.Done()
			close(executorCanceled)
			<-release
			return execution.Outcome{}, ctx.Err()
		}}
		env := newTestEnv(t, withExecutor(exec), func(c *Config) { c.Lifetime = lifetime })
		action := env.newAction(t, "shutdown")
		ctx, cancelStream := context.WithCancel(t.Context())
		defer cancelStream()
		stream, err := env.execution.Execute(ctx, &repb.ExecuteRequest{ActionDigest: action.Proto()})
		if err != nil {
			t.Fatal(err)
		}
		recvOp(t, stream)
		cancelStream()
		_, err = collect(stream)
		wantCode(t, err, codes.Canceled)

		cancelLifetime()
		<-executorCanceled
		stopped := make(chan struct{})
		go func() {
			env.stop()
			close(stopped)
		}()
		synctest.Wait()
		select {
		case <-stopped:
			t.Error("server cleanup returned while the executor was still running")
		default:
		}
		releaseExecutor()
		<-stopped
	})
}

func TestWaitExecutionAfterExecution(t *testing.T) {
	env := newTestEnv(t, withExecutor(returning(execution.Outcome{Result: &repb.ActionResult{ExitCode: 4}}, nil)))
	action := env.newAction(t, "finished")
	ops, err := env.execute(t, action)
	if err != nil {
		t.Fatal(err)
	}

	stream, err := env.execution.WaitExecution(t.Context(), &repb.WaitExecutionRequest{Name: ops[0].GetName()})
	if err != nil {
		t.Fatal(err)
	}
	again, err := collect(stream)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 1 {
		t.Fatalf("got %d operations, want only the final one", len(again))
	}
	if got := finalResponse(t, again).GetResult().GetExitCode(); got != 4 {
		t.Errorf("exit code = %d, want 4", got)
	}
}

func TestWaitExecutionUnknownOperation(t *testing.T) {
	env := newTestEnv(t, withExecutor(&fakeExecutor{}))
	for _, name := range []string{"operations/unknown", ""} {
		stream, err := env.execution.WaitExecution(t.Context(), &repb.WaitExecutionRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		_, err = collect(stream)
		wantCode(t, err, codes.NotFound)
	}
}
