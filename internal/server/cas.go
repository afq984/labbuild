package server

import (
	"bytes"
	"context"
	"errors"
	"strconv"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/afq984/labbuild/internal/cas"
	"github.com/afq984/labbuild/internal/digest"
)

// defaultTreePageSize is the most directories GetTree sends in one response.
// It is also the limit for a client's page_size.
const defaultTreePageSize = 1000

// casServer implements the ContentAddressableStorage service. SplitBlob,
// SpliceBlob and the chunk mapping RPCs are left to the embedded
// Unimplemented server, which answers UNIMPLEMENTED.
type casServer struct {
	repb.UnimplementedContentAddressableStorageServer
	blobs cas.Store
}

func (s *casServer) FindMissingBlobs(ctx context.Context, req *repb.FindMissingBlobsRequest) (*repb.FindMissingBlobsResponse, error) {
	if err := checkRequest(req.GetInstanceName(), req.GetDigestFunction()); err != nil {
		return nil, err
	}
	digests := make([]digest.Digest, len(req.GetBlobDigests()))
	for i, p := range req.GetBlobDigests() {
		d, err := parseDigest(p)
		if err != nil {
			return nil, err
		}
		digests[i] = d
	}
	missing, err := s.blobs.FindMissing(ctx, digests)
	if err != nil {
		return nil, storeError(err)
	}
	resp := &repb.FindMissingBlobsResponse{}
	for _, d := range missing {
		resp.MissingBlobDigests = append(resp.MissingBlobDigests, d.Proto())
	}
	return resp, nil
}

func (s *casServer) BatchUpdateBlobs(ctx context.Context, req *repb.BatchUpdateBlobsRequest) (*repb.BatchUpdateBlobsResponse, error) {
	if err := checkRequest(req.GetInstanceName(), req.GetDigestFunction()); err != nil {
		return nil, err
	}
	var total int64
	for _, r := range req.GetRequests() {
		total += int64(len(r.GetData()))
	}
	if total > maxBatchTotalSize {
		return nil, status.Errorf(codes.InvalidArgument,
			"batch carries %d bytes of blob data, more than the limit of %d", total, maxBatchTotalSize)
	}

	resp := &repb.BatchUpdateBlobsResponse{}
	for _, r := range req.GetRequests() {
		resp.Responses = append(resp.Responses, &repb.BatchUpdateBlobsResponse_Response{
			Digest: r.GetDigest(),
			Status: statusProto(s.updateBlob(ctx, r)),
		})
	}
	return resp, nil
}

// updateBlob stores one blob of a batch. Its error becomes the status of that
// blob; it does not fail the batch.
func (s *casServer) updateBlob(ctx context.Context, r *repb.BatchUpdateBlobsRequest_Request) error {
	if r.GetCompressor() != repb.Compressor_IDENTITY {
		return status.Errorf(codes.InvalidArgument, "compressor %v is not supported: only identity is", r.GetCompressor())
	}
	d, err := parseDigest(r.GetDigest())
	if err != nil {
		return err
	}
	if err := s.blobs.Put(ctx, d, bytes.NewReader(r.GetData())); err != nil {
		return storeError(err)
	}
	return nil
}

func (s *casServer) BatchReadBlobs(ctx context.Context, req *repb.BatchReadBlobsRequest) (*repb.BatchReadBlobsResponse, error) {
	if err := checkRequest(req.GetInstanceName(), req.GetDigestFunction()); err != nil {
		return nil, err
	}
	// Identity is always acceptable, and is all labbuild offers, so
	// acceptable_compressors needs no attention.
	digests := make([]digest.Digest, len(req.GetDigests()))
	var total int64
	for i, p := range req.GetDigests() {
		d, err := parseDigest(p)
		if err != nil {
			return nil, err
		}
		digests[i] = d
		total += d.Size()
	}
	if total > maxBatchTotalSize {
		return nil, status.Errorf(codes.InvalidArgument,
			"batch asks for %d bytes of blob data, more than the limit of %d", total, maxBatchTotalSize)
	}

	resp := &repb.BatchReadBlobsResponse{}
	for _, d := range digests {
		data, err := readBlob(ctx, s.blobs, d)
		resp.Responses = append(resp.Responses, &repb.BatchReadBlobsResponse_Response{
			Digest: d.Proto(),
			Data:   data,
			Status: statusProto(storeErrorOrNil(err)),
		})
	}
	return resp, nil
}

// GetTree streams the directories below a root, breadth first, in pages. The
// page token is the number of directories already sent, which stays valid as
// long as the tree is in the CAS because the traversal order is deterministic.
//
// Unlike the spec, which allows returning the part of the tree that is
// present, a directory missing anywhere in the tree is NOT_FOUND: a partial
// tree is of no use to a client that wants to materialise it.
func (s *casServer) GetTree(req *repb.GetTreeRequest, stream repb.ContentAddressableStorage_GetTreeServer) error {
	if err := checkRequest(req.GetInstanceName(), req.GetDigestFunction()); err != nil {
		return err
	}
	root, err := parseDigest(req.GetRootDigest())
	if err != nil {
		return err
	}
	pageSize, err := treePageSize(req.GetPageSize())
	if err != nil {
		return err
	}
	offset, err := parseTreePageToken(req.GetPageToken())
	if err != nil {
		return err
	}

	dirs, err := s.collectDirectories(stream.Context(), root)
	if err != nil {
		return err
	}
	if offset > len(dirs) {
		return status.Errorf(codes.InvalidArgument, "page_token %q is beyond the end of the tree", req.GetPageToken())
	}
	for {
		end := min(offset+pageSize, len(dirs))
		resp := &repb.GetTreeResponse{Directories: dirs[offset:end]}
		if end < len(dirs) {
			resp.NextPageToken = strconv.Itoa(end)
		}
		if err := stream.Send(resp); err != nil {
			return err
		}
		if end == len(dirs) {
			return nil
		}
		offset = end
	}
}

// collectDirectories returns the directory with digest root followed by all
// directories below it, breadth first, each distinct directory once.
func (s *casServer) collectDirectories(ctx context.Context, root digest.Digest) ([]*repb.Directory, error) {
	var dirs []*repb.Directory
	seen := map[digest.Digest]bool{root: true}
	queue := []digest.Digest{root}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]

		dir := &repb.Directory{}
		if err := readMessage(ctx, s.blobs, d, dir); err != nil {
			if errors.Is(err, errMalformed) {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
			return nil, storeError(err)
		}
		dirs = append(dirs, dir)

		for _, node := range dir.GetDirectories() {
			child, err := parseDigest(node.GetDigest())
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "directory %v: subdirectory %q: %v", d, node.GetName(), err)
			}
			if !seen[child] {
				seen[child] = true
				queue = append(queue, child)
			}
		}
	}
	return dirs, nil
}

func treePageSize(requested int32) (int, error) {
	switch {
	case requested < 0:
		return 0, status.Errorf(codes.InvalidArgument, "page_size must not be negative, got %d", requested)
	case requested == 0 || requested > defaultTreePageSize:
		return defaultTreePageSize, nil
	}
	return int(requested), nil
}

func parseTreePageToken(token string) (int, error) {
	if token == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(token)
	if err != nil || n < 0 {
		return 0, status.Errorf(codes.InvalidArgument, "invalid page_token %q", token)
	}
	return n, nil
}
