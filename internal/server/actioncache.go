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
)

// maxInlineOutputSize is the largest stdout or stderr that GetActionResult
// copies into the result when the client asks for it. Larger output is left
// for the client to fetch from the CAS.
const maxInlineOutputSize = 1 << 20

// actionCacheServer implements the ActionCache service. It is read-only for
// clients (rule 1).
type actionCacheServer struct {
	repb.UnimplementedActionCacheServer
	blobs   cas.Store
	results actioncache.Store
}

// GetActionResult returns the cached result of an action, but only if every
// blob it refers to is still in the CAS (rule 6): a result whose outputs are
// gone would make the client fail later, so it is reported as a miss.
func (s *actionCacheServer) GetActionResult(ctx context.Context, req *repb.GetActionResultRequest) (*repb.ActionResult, error) {
	if err := checkRequest(req.GetInstanceName(), req.GetDigestFunction()); err != nil {
		return nil, err
	}
	action, err := parseDigest(req.GetActionDigest())
	if err != nil {
		return nil, err
	}
	entry, err := s.results.Get(ctx, action)
	if err != nil {
		return nil, storeError(err)
	}
	if entry.Result == nil {
		return nil, status.Errorf(codes.Internal, "the entry for action %v has no result", action)
	}

	if err := s.checkComplete(ctx, action, entry.Result); err != nil {
		return nil, err
	}
	return s.prepareResponse(ctx, entry.Result, req.GetInlineStdout(), req.GetInlineStderr())
}

// UpdateActionResult always fails: only the executor writes the action
// cache (rule 1).
func (s *actionCacheServer) UpdateActionResult(ctx context.Context, req *repb.UpdateActionResultRequest) (*repb.ActionResult, error) {
	return nil, status.Error(codes.PermissionDenied,
		"labbuild does not accept action results from clients: only its own executor writes the action cache; "+
			"for Bazel, use --remote_upload_local_results=false")
}

// checkComplete returns NOT_FOUND unless every blob that result refers to is
// in the CAS.
func (s *actionCacheServer) checkComplete(ctx context.Context, action digest.Digest, result *repb.ActionResult) error {
	refs, err := s.referencedBlobs(ctx, action, result)
	if err != nil {
		return err
	}
	missing, err := s.blobs.FindMissing(ctx, refs)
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
func (s *actionCacheServer) referencedBlobs(ctx context.Context, action digest.Digest, result *repb.ActionResult) ([]digest.Digest, error) {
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
		if err := readMessage(ctx, s.blobs, treeDigest, tree); err != nil {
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
func (s *actionCacheServer) prepareResponse(ctx context.Context, result *repb.ActionResult, inlineStdout, inlineStderr bool) (*repb.ActionResult, error) {
	resp := proto.Clone(result).(*repb.ActionResult)
	resp.StdoutRaw, resp.StderrRaw = nil, nil
	var err error
	if inlineStdout {
		if resp.StdoutRaw, err = s.inlineOutput(ctx, result.GetStdoutDigest()); err != nil {
			return nil, err
		}
	}
	if inlineStderr {
		if resp.StderrRaw, err = s.inlineOutput(ctx, result.GetStderrDigest()); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

// inlineOutput returns the content of a stdout or stderr blob, or nil if
// there is none or it is too large to inline.
func (s *actionCacheServer) inlineOutput(ctx context.Context, p *repb.Digest) ([]byte, error) {
	if p == nil {
		return nil, nil
	}
	d, err := digest.FromProto(p) // checked in referencedBlobs
	if err != nil || d.Size() == 0 || d.Size() > maxInlineOutputSize {
		return nil, nil
	}
	data, err := readBlob(ctx, s.blobs, d)
	if err != nil {
		return nil, storeError(err)
	}
	return data, nil
}
