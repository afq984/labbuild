package server

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/afq984/labbuild/internal/actioncache"
	"github.com/afq984/labbuild/internal/cas"
	"github.com/afq984/labbuild/internal/digest"
	"github.com/afq984/labbuild/internal/environment"
	"github.com/afq984/labbuild/internal/execution"
)

// executionServer implements the Execution service.
//
// An execution belongs to the server, not to the stream that asked for it:
// it runs on lifetime, so that a client that disconnects can pick up the
// result with WaitExecution.
type executionServer struct {
	repb.UnimplementedExecutionServer

	blobs        cas.Store
	results      actioncache.Store
	cache        *resultCache
	environments *environment.Set
	executor     execution.Executor
	operations   *operations
	lifetime     context.Context
	logger       *slog.Logger
	running      sync.WaitGroup
}

func (s *executionServer) Execute(req *repb.ExecuteRequest, stream repb.Execution_ExecuteServer) error {
	ctx := stream.Context()
	if err := checkRequest(req.GetInstanceName(), req.GetDigestFunction()); err != nil {
		return err
	}
	actionDigest, err := parseDigest(req.GetActionDigest())
	if err != nil {
		return err
	}
	action, env, err := s.loadAction(ctx, actionDigest)
	if err != nil {
		return err
	}

	if !req.GetSkipCacheLookup() {
		result, err := s.cache.lookup(ctx, actionDigest)
		if err == nil {
			op := s.operations.start(actionDigest.Proto())
			s.operations.finish(op, s.response(ctx, result, true, req))
			return op.watch(ctx, nil, stream.Send)
		}
		if status.Code(err) != codes.NotFound {
			return err
		}
	}

	op := s.operations.start(actionDigest.Proto())
	s.running.Go(func() {
		s.run(op, req, execution.Request{ActionDigest: actionDigest, Action: action, Environment: env})
	})
	// The client sees the operation running even if it is already done by
	// now.
	if err := stream.Send(op.initial); err != nil {
		return err
	}
	return op.watch(ctx, op.initial, stream.Send)
}

func (s *executionServer) WaitExecution(req *repb.WaitExecutionRequest, stream repb.Execution_WaitExecutionServer) error {
	op, ok := s.operations.get(req.GetName())
	if !ok {
		return status.Errorf(codes.NotFound, "no operation named %q: it may have finished and been forgotten", req.GetName())
	}
	return op.watch(stream.Context(), nil, stream.Send)
}

// loadAction reads the action that digest names and checks that it can run:
// its environment exists and its command and input root are in the CAS.
// Missing blobs are reported the way that makes clients upload them.
func (s *executionServer) loadAction(ctx context.Context, d digest.Digest) (*repb.Action, environment.Environment, error) {
	action := &repb.Action{}
	if err := readMessage(ctx, s.blobs, d, action); err != nil {
		switch {
		case errors.Is(err, cas.ErrNotFound):
			return nil, environment.Environment{}, missingBlobsError(d).Err()
		case errors.Is(err, errMalformed):
			return nil, environment.Environment{}, status.Errorf(codes.InvalidArgument, "the action is malformed: %v", err)
		}
		return nil, environment.Environment{}, storeError(err)
	}

	env, err := s.environments.Resolve(action.GetPlatform())
	if err != nil {
		return nil, environment.Environment{}, status.Error(codes.InvalidArgument, err.Error())
	}

	var needed []digest.Digest
	for _, p := range []*repb.Digest{action.GetCommandDigest(), action.GetInputRootDigest()} {
		blob, err := parseDigest(p)
		if err != nil {
			return nil, environment.Environment{}, err
		}
		needed = append(needed, blob)
	}
	missing, err := s.blobs.FindMissing(ctx, needed)
	if err != nil {
		return nil, environment.Environment{}, storeError(err)
	}
	if len(missing) > 0 {
		return nil, environment.Environment{}, missingBlobsError(missing...).Err()
	}
	return action, env, nil
}

// run executes the action and completes op with the outcome. It runs in its
// own goroutine, on the server's lifetime.
func (s *executionServer) run(op *operation, req *repb.ExecuteRequest, xreq execution.Request) {
	outcome, err := s.executor.Execute(s.lifetime, xreq)
	s.operations.finish(op, s.outcomeResponse(xreq, outcome, err, req))
}

// outcomeResponse turns what the executor returned into the response, and
// records clean results in the action cache.
func (s *executionServer) outcomeResponse(xreq execution.Request, outcome execution.Outcome, err error, req *repb.ExecuteRequest) *repb.ExecuteResponse {
	var missing *execution.MissingBlobsError
	switch {
	case errors.As(err, &missing):
		return &repb.ExecuteResponse{Status: missingBlobsError(missing.Digests...).Proto(), Message: err.Error()}
	case errors.Is(err, execution.ErrInvalidAction):
		return &repb.ExecuteResponse{Status: status.New(codes.InvalidArgument, err.Error()).Proto()}
	case errors.Is(err, execution.ErrInvalidOutput):
		// No PreconditionFailure: clients read those as missing blobs and
		// would upload and retry.
		return &repb.ExecuteResponse{Status: status.New(codes.FailedPrecondition, err.Error()).Proto()}
	case err != nil:
		return &repb.ExecuteResponse{Status: status.New(codes.Internal, err.Error()).Proto()}
	case outcome.Result == nil:
		return &repb.ExecuteResponse{Status: status.New(codes.Internal, "the executor returned no result").Proto()}
	case outcome.TimedOut:
		// Never cached (rule 6).
		return &repb.ExecuteResponse{
			Result:  outcome.Result,
			Status:  status.New(codes.DeadlineExceeded, "the action ran past its timeout").Proto(),
			Message: outcome.Message,
		}
	}

	// Only clean results are cached (rule 6). A non-zero exit code is a
	// normal result for the client, but not one to reuse. Neither is one
	// with a message, such as an action killed for using too much memory.
	if outcome.Result.GetExitCode() == 0 && !xreq.Action.GetDoNotCache() && outcome.Message == "" {
		s.cacheResult(xreq, outcome.Result)
	}
	resp := s.response(s.lifetime, outcome.Result, false, req)
	resp.Message = outcome.Message
	return resp
}

// cacheResult records result in the action cache, unless the environment
// changed while the action ran (rule 3). The outputs may then reflect the old
// state, the new one or a mix, and the entry would be labelled with only one
// of them.
func (s *executionServer) cacheResult(xreq execution.Request, result *repb.ActionResult) {
	action := xreq.ActionDigest.String()
	if current, ok := s.environments.Fingerprint(xreq.Environment.Name); !ok || current != xreq.Environment.Fingerprint {
		s.logger.Warn("not caching the result: the environment changed while the action ran",
			"action", action, "environment", xreq.Environment.Name)
		return
	}
	entry := &actioncache.Entry{Result: result, Environment: xreq.Environment}
	// The execution itself succeeded, so a failed write only costs a later
	// cache miss.
	if err := s.results.Put(s.lifetime, xreq.ActionDigest, entry); err != nil {
		s.logger.Error("cannot write the action cache", "action", action, "error", err)
	}
}

// response builds an OK response, inlining stdout and stderr as the request
// hints.
func (s *executionServer) response(ctx context.Context, result *repb.ActionResult, cached bool, req *repb.ExecuteRequest) *repb.ExecuteResponse {
	// Inlining is only a hint: without it the client fetches from the CAS.
	if inlined, err := s.cache.prepareResponse(ctx, result, req.GetInlineStdout(), req.GetInlineStderr()); err == nil {
		result = inlined
	}
	return &repb.ExecuteResponse{Result: result, CachedResult: cached}
}

// missingBlobsError is the FAILED_PRECONDITION error that has a client upload
// the blobs and try again.
func missingBlobsError(blobs ...digest.Digest) *status.Status {
	failure := &errdetails.PreconditionFailure{}
	for _, d := range blobs {
		failure.Violations = append(failure.Violations, &errdetails.PreconditionFailure_Violation{
			Type:    "MISSING",
			Subject: "blobs/" + d.String(),
		})
	}
	st := status.New(codes.FailedPrecondition, "blobs are missing from the CAS")
	if detailed, err := st.WithDetails(failure); err == nil {
		return detailed
	}
	return st
}
