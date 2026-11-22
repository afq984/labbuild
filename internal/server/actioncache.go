package server

import (
	"context"
	"errors"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/afq984/labbuild/internal/actioncache"
	"github.com/afq984/labbuild/internal/cas"
	"github.com/afq984/labbuild/internal/digest"
	"github.com/afq984/labbuild/internal/environment"
)

// maxInlineOutputSize is the largest stdout or stderr that GetActionResult
// copies into the result when the client asks for it. Larger output is left
// for the client to fetch from the CAS.
const maxInlineOutputSize = 1 << 20

// actionCacheServer implements the ActionCache service. It is read-only for
// clients (rule 1).
type actionCacheServer struct {
	repb.UnimplementedActionCacheServer
	cache *resultCache
}

// resolver tells which environment a platform selects now. It is satisfied
// by *environment.Set.
type resolver interface {
	Resolve(platform *repb.Platform) (environment.Environment, error)
}

// resultCache reads the action cache the way every client-facing path must:
// an entry is a hit only if the action still selects the environment that
// produced it, unchanged (rule 3), and all the blobs it refers to are still
// in the CAS (rule 6).
type resultCache struct {
	blobs        cas.Store
	results      actioncache.Store
	environments resolver
}

// GetActionResult returns the cached result of an action, but only if it is
// still valid (see resultCache): a result that is stale or whose outputs are
// gone would make the client fail later, so it is reported as a miss.
func (s *actionCacheServer) GetActionResult(ctx context.Context, req *repb.GetActionResultRequest) (*repb.ActionResult, error) {
	if err := checkRequest(req.GetInstanceName(), req.GetDigestFunction()); err != nil {
		return nil, err
	}
	action, err := parseDigest(req.GetActionDigest())
	if err != nil {
		return nil, err
	}
	result, err := s.cache.lookup(ctx, action)
	if err != nil {
		return nil, err
	}
	return s.cache.prepareResponse(ctx, result, req.GetInlineStdout(), req.GetInlineStderr())
}

// UpdateActionResult always fails: only the executor writes the action
// cache (rule 1).
func (s *actionCacheServer) UpdateActionResult(ctx context.Context, req *repb.UpdateActionResultRequest) (*repb.ActionResult, error) {
	return nil, status.Error(codes.PermissionDenied,
		"labbuild does not accept action results from clients: only its own executor writes the action cache; "+
			"for Bazel, use --remote_upload_local_results=false")
}

// lookup returns the cached result for action, or NOT_FOUND if there is none
// or it is not valid any more.
func (c *resultCache) lookup(ctx context.Context, action digest.Digest) (*repb.ActionResult, error) {
	entry, err := c.results.Get(ctx, action)
	if err != nil {
		return nil, storeError(err)
	}
	if entry.Result == nil {
		return nil, status.Errorf(codes.Internal, "the entry for action %v has no result", action)
	}
	if err := c.checkEnvironment(ctx, action, entry.Environment); err != nil {
		return nil, err
	}
	if err := c.checkComplete(ctx, action, entry.Result); err != nil {
		return nil, err
	}
	return entry.Result, nil
}

// checkEnvironment returns NOT_FOUND unless the action, resolved now,
// selects the environment that produced an entry, and that environment has
// the fingerprint the entry recorded.
//
// Checking only the entry's own environment would not do: an action without
// container-image runs in the default environment, and when the operator
// changes the default, the action must not get what it produced on the old
// one, even though that environment may still exist unchanged.
//
// The platform comes from the Action in the CAS, which its digest verifies.
// The executor read it from there before it ran the action, so it is there
// for every entry, as long as the CAS keeps it.
func (c *resultCache) checkEnvironment(ctx context.Context, action digest.Digest, produced environment.Environment) error {
	a := &repb.Action{}
	if err := readMessage(ctx, c.blobs, action, a); err != nil {
		switch {
		case errors.Is(err, cas.ErrNotFound):
			return status.Errorf(codes.NotFound, "action %v is not in the CAS, so the environment of its result cannot be checked", action)
		case errors.Is(err, errMalformed):
			return status.Errorf(codes.Internal, "action %v has a result but cannot be decoded: %v", action, err)
		}
		return storeError(err)
	}
	current, err := c.environments.Resolve(a.GetPlatform())
	if err != nil {
		return status.Errorf(codes.NotFound, "the result for action %v is not valid here any more: %v", action, err)
	}
	if current.Name != produced.Name {
		return status.Errorf(codes.NotFound, "the result for action %v was produced in environment %q, but the action now selects %q", action, produced.Name, current.Name)
	}
	if current.Fingerprint != produced.Fingerprint {
		return status.Errorf(codes.NotFound, "the result for action %v was produced in an older version of environment %q", action, produced.Name)
	}
	return nil
}

// checkComplete returns NOT_FOUND unless every blob that result refers to is
// in the CAS.
func (c *resultCache) checkComplete(ctx context.Context, action digest.Digest, result *repb.ActionResult) error {
	refs, err := c.referencedBlobs(ctx, action, result)
	if err != nil {
		return err
	}
	missing, err := c.blobs.FindMissing(ctx, refs)
	if err != nil {
		return storeError(err)
	}
	if len(missing) > 0 {
		return status.Errorf(codes.NotFound, "the result for action %v refers to %d blobs that are not in the CAS, for example %v",
			action, len(missing), missing[0])
	}
	return nil
}

// referencedBlobs lists the digests of the blobs that result refers to:
// output files, stdout, stderr, the Tree of every output directory and every
// file in those Trees. A Tree that is not in the CAS is NOT_FOUND, since its
// files cannot be listed. An entry that is malformed is INTERNAL: only the
// executor writes entries, so that is a bug on this side.
func (c *resultCache) referencedBlobs(ctx context.Context, action digest.Digest, result *repb.ActionResult) ([]digest.Digest, error) {
	var refs []digest.Digest
	add := func(what string, p *repb.Digest) (digest.Digest, error) {
		d, err := digest.FromProto(p)
		if err != nil {
			return digest.Digest{}, status.Errorf(codes.Internal, "the result for action %v has an invalid digest for %s: %v", action, what, err)
		}
		refs = append(refs, d)
		return d, nil
	}

	for _, f := range result.GetOutputFiles() {
		if _, err := add("output file "+f.GetPath(), f.GetDigest()); err != nil {
			return nil, err
		}
	}
	for _, o := range []struct {
		what   string
		digest *repb.Digest
	}{{"stdout", result.GetStdoutDigest()}, {"stderr", result.GetStderrDigest()}} {
		if o.digest == nil {
			continue
		}
		if _, err := add(o.what, o.digest); err != nil {
			return nil, err
		}
	}

	for _, dir := range result.GetOutputDirectories() {
		what := "output directory " + dir.GetPath()
		treeDigest, err := add(what, dir.GetTreeDigest())
		if err != nil {
			return nil, err
		}
		if dir.GetRootDirectoryDigest() != nil {
			if _, err := add(what+" root", dir.GetRootDirectoryDigest()); err != nil {
				return nil, err
			}
		}

		tree := &repb.Tree{}
		if err := readMessage(ctx, c.blobs, treeDigest, tree); err != nil {
			if errors.Is(err, errMalformed) {
				return nil, status.Errorf(codes.Internal, "the result for action %v has a malformed tree for %s: %v", action, what, err)
			}
			return nil, storeError(err)
		}
		for _, d := range append([]*repb.Directory{tree.GetRoot()}, tree.GetChildren()...) {
			for _, f := range d.GetFiles() {
				if _, err := add("a file in "+what, f.GetDigest()); err != nil {
					return nil, err
				}
			}
		}
	}
	return refs, nil
}

// prepareResponse returns a copy of result to send to the client, with
// stdout and stderr inlined only as far as the client asked for.
func (c *resultCache) prepareResponse(ctx context.Context, result *repb.ActionResult, inlineStdout, inlineStderr bool) (*repb.ActionResult, error) {
	resp := proto.Clone(result).(*repb.ActionResult)
	resp.StdoutRaw, resp.StderrRaw = nil, nil
	var err error
	if inlineStdout {
		if resp.StdoutRaw, err = c.inlineOutput(ctx, result.GetStdoutDigest()); err != nil {
			return nil, err
		}
	}
	if inlineStderr {
		if resp.StderrRaw, err = c.inlineOutput(ctx, result.GetStderrDigest()); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

// inlineOutput returns the content of a stdout or stderr blob, or nil if
// there is none or it is too large to inline.
func (c *resultCache) inlineOutput(ctx context.Context, p *repb.Digest) ([]byte, error) {
	if p == nil {
		return nil, nil
	}
	d, err := digest.FromProto(p) // checked in referencedBlobs
	if err != nil || d.Size() == 0 || d.Size() > maxInlineOutputSize {
		return nil, nil
	}
	data, err := readBlob(ctx, c.blobs, d)
	if err != nil {
		return nil, storeError(err)
	}
	return data, nil
}
