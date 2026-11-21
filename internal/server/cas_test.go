package server

import (
	"bytes"
	"errors"
	"io"
	"strconv"
	"testing"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/grpc/codes"

	"github.com/afq984/labbuild/internal/digest"
)

func TestFindMissingBlobs(t *testing.T) {
	env := newTestEnv(t)
	present := env.put(t, []byte("present"))
	absent := digest.OfBytes([]byte("absent"))

	resp, err := env.cas.FindMissingBlobs(t.Context(), &repb.FindMissingBlobsRequest{
		BlobDigests: []*repb.Digest{present.Proto(), absent.Proto(), digest.Empty.Proto()},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := resp.GetMissingBlobDigests()
	if len(got) != 1 || got[0].GetHash() != absent.Hash() {
		t.Errorf("missing = %v, want only %v", got, absent)
	}
}

func TestFindMissingBlobsRejectsBadRequests(t *testing.T) {
	env := newTestEnv(t)
	good := digest.OfBytes([]byte("x")).Proto()
	tests := []struct {
		name string
		req  *repb.FindMissingBlobsRequest
	}{
		{"instance name", &repb.FindMissingBlobsRequest{InstanceName: "main", BlobDigests: []*repb.Digest{good}}},
		{"digest function", &repb.FindMissingBlobsRequest{DigestFunction: repb.DigestFunction_SHA1, BlobDigests: []*repb.Digest{good}}},
		{"short hash", &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{good, {Hash: "abc", SizeBytes: 1}}}},
		{"uppercase hash", &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{{Hash: string(bytes.Repeat([]byte("A"), 64)), SizeBytes: 1}}}},
		{"negative size", &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{{Hash: good.Hash, SizeBytes: -1}}}},
		{"nil digest", &repb.FindMissingBlobsRequest{BlobDigests: []*repb.Digest{nil}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := env.cas.FindMissingBlobs(t.Context(), tt.req)
			wantCode(t, err, codes.InvalidArgument)
		})
	}
}

func TestFindMissingBlobsAcceptsSHA256(t *testing.T) {
	env := newTestEnv(t)
	_, err := env.cas.FindMissingBlobs(t.Context(), &repb.FindMissingBlobsRequest{DigestFunction: repb.DigestFunction_SHA256})
	if err != nil {
		t.Fatal(err)
	}
}

func updateRequest(data []byte) *repb.BatchUpdateBlobsRequest_Request {
	return &repb.BatchUpdateBlobsRequest_Request{Digest: digest.OfBytes(data).Proto(), Data: data}
}

func TestBatchUpdateBlobs(t *testing.T) {
	env := newTestEnv(t)
	good := []byte("good")
	other := []byte("other")

	mismatch := updateRequest([]byte("claimed"))
	mismatch.Data = []byte("actual")
	badDigest := &repb.BatchUpdateBlobsRequest_Request{Digest: &repb.Digest{Hash: "nope"}}
	compressed := updateRequest([]byte("zstd"))
	compressed.Compressor = repb.Compressor_ZSTD

	resp, err := env.cas.BatchUpdateBlobs(t.Context(), &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{
			updateRequest(good), mismatch, updateRequest(other), badDigest, compressed,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []codes.Code{codes.OK, codes.InvalidArgument, codes.OK, codes.InvalidArgument, codes.InvalidArgument}
	if len(resp.GetResponses()) != len(want) {
		t.Fatalf("got %d responses, want %d", len(resp.GetResponses()), len(want))
	}
	for i, r := range resp.GetResponses() {
		if got := codes.Code(r.GetStatus().GetCode()); got != want[i] {
			t.Errorf("response %d: code = %v (%s), want %v", i, got, r.GetStatus().GetMessage(), want[i])
		}
	}

	missing, _ := env.blobs.FindMissing(t.Context(), []digest.Digest{digest.OfBytes(good), digest.OfBytes(other), digest.OfBytes([]byte("claimed")), digest.OfBytes([]byte("actual"))})
	if len(missing) != 2 {
		t.Errorf("missing after update = %v, want the two rejected blobs", missing)
	}
}

func TestBatchUpdateBlobsSizeLimit(t *testing.T) {
	env := newTestEnv(t)

	atLimit := bytes.Repeat([]byte{1}, maxBatchTotalSize)
	resp, err := env.cas.BatchUpdateBlobs(t.Context(), &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{updateRequest(atLimit)},
	})
	if err != nil {
		t.Fatalf("batch of exactly the limit: %v", err)
	}
	if code := resp.GetResponses()[0].GetStatus().GetCode(); code != 0 {
		t.Errorf("status code = %d, want OK", code)
	}

	// Two blobs that are each under the limit but together over it.
	half := bytes.Repeat([]byte{2}, maxBatchTotalSize/2+1)
	otherHalf := bytes.Repeat([]byte{3}, maxBatchTotalSize/2)
	_, err = env.cas.BatchUpdateBlobs(t.Context(), &repb.BatchUpdateBlobsRequest{
		Requests: []*repb.BatchUpdateBlobsRequest_Request{updateRequest(half), updateRequest(otherHalf)},
	})
	wantCode(t, err, codes.InvalidArgument)
	if missing, _ := env.blobs.FindMissing(t.Context(), []digest.Digest{digest.OfBytes(half)}); len(missing) != 1 {
		t.Error("an oversized batch stored a blob")
	}
}

func TestBatchUpdateBlobsRejectsInstanceName(t *testing.T) {
	env := newTestEnv(t)
	_, err := env.cas.BatchUpdateBlobs(t.Context(), &repb.BatchUpdateBlobsRequest{InstanceName: "main"})
	wantCode(t, err, codes.InvalidArgument)
}

func TestBatchReadBlobsPerBlobStatus(t *testing.T) {
	env := newTestEnv(t)
	have := env.put(t, []byte("have"))
	absent := digest.OfBytes([]byte("absent"))

	resp, err := env.cas.BatchReadBlobs(t.Context(), &repb.BatchReadBlobsRequest{
		Digests: []*repb.Digest{have.Proto(), absent.Proto(), digest.Empty.Proto()},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := resp.GetResponses()
	if len(got) != 3 {
		t.Fatalf("got %d responses, want 3", len(got))
	}
	if got[0].GetStatus().GetCode() != 0 || string(got[0].GetData()) != "have" {
		t.Errorf("response 0 = %v, want OK with the blob", got[0])
	}
	if codes.Code(got[1].GetStatus().GetCode()) != codes.NotFound {
		t.Errorf("response 1 code = %v, want NotFound", got[1].GetStatus().GetCode())
	}
	if got[2].GetStatus().GetCode() != 0 || len(got[2].GetData()) != 0 {
		t.Errorf("response 2 = %v, want OK and empty", got[2])
	}
	for i, d := range []digest.Digest{have, absent, digest.Empty} {
		if got[i].GetDigest().GetHash() != d.Hash() {
			t.Errorf("response %d is for %v, want %v", i, got[i].GetDigest(), d)
		}
	}
}

func TestBatchReadBlobsRejectsBadRequests(t *testing.T) {
	env := newTestEnv(t)
	big := &repb.Digest{Hash: digest.OfBytes([]byte("big")).Hash(), SizeBytes: maxBatchTotalSize/2 + 1}
	tests := []struct {
		name string
		req  *repb.BatchReadBlobsRequest
	}{
		{"instance name", &repb.BatchReadBlobsRequest{InstanceName: "main"}},
		{"digest function", &repb.BatchReadBlobsRequest{DigestFunction: repb.DigestFunction_MD5}},
		{"bad digest", &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{{Hash: "bad"}}}},
		{"over the size limit", &repb.BatchReadBlobsRequest{Digests: []*repb.Digest{big, big}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := env.cas.BatchReadBlobs(t.Context(), tt.req)
			wantCode(t, err, codes.InvalidArgument)
		})
	}
}

// putDirectory stores a Directory holding the given subdirectories and
// returns its digest.
func (e *testEnv) putDirectory(t *testing.T, name string, children ...digest.Digest) digest.Digest {
	t.Helper()
	dir := &repb.Directory{Files: []*repb.FileNode{{Name: name, Digest: digest.OfBytes([]byte(name)).Proto()}}}
	for i, c := range children {
		dir.Directories = append(dir.Directories, &repb.DirectoryNode{Name: "d" + strconv.Itoa(i), Digest: c.Proto()})
	}
	return e.putMessage(t, dir)
}

// getTree runs GetTree and returns the responses.
func getTree(t *testing.T, env *testEnv, req *repb.GetTreeRequest) ([]*repb.GetTreeResponse, error) {
	t.Helper()
	stream, err := env.cas.GetTree(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	var resps []*repb.GetTreeResponse
	for {
		resp, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return resps, nil
			}
			return resps, err
		}
		resps = append(resps, resp)
	}
}

func fileNames(resps []*repb.GetTreeResponse) []string {
	var names []string
	for _, r := range resps {
		for _, d := range r.GetDirectories() {
			names = append(names, d.GetFiles()[0].GetName())
		}
	}
	return names
}

func TestGetTree(t *testing.T) {
	env := newTestEnv(t)
	leaf := env.putDirectory(t, "leaf")
	mid := env.putDirectory(t, "mid", leaf, leaf) // the same child twice is returned once
	root := env.putDirectory(t, "root", mid)

	resps, err := getTree(t, env, &repb.GetTreeRequest{RootDigest: root.Proto()})
	if err != nil {
		t.Fatal(err)
	}
	names := fileNames(resps)
	want := []string{"root", "mid", "leaf"}
	if len(names) != len(want) {
		t.Fatalf("directories = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("directories = %v, want %v", names, want)
		}
	}
	if resps[len(resps)-1].GetNextPageToken() != "" {
		t.Error("last response has a page token")
	}
}

func TestGetTreePagination(t *testing.T) {
	env := newTestEnv(t)
	c := env.putDirectory(t, "c")
	b := env.putDirectory(t, "b")
	d := env.putDirectory(t, "d")
	root := env.putDirectory(t, "root", b, c, d)
	all := []string{"root", "b", "c", "d"}

	resps, err := getTree(t, env, &repb.GetTreeRequest{RootDigest: root.Proto(), PageSize: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(resps) != 2 || len(resps[0].GetDirectories()) != 3 || len(resps[1].GetDirectories()) != 1 {
		t.Fatalf("got %d responses, want pages of 3 and 1", len(resps))
	}
	token := resps[0].GetNextPageToken()
	if token == "" || resps[1].GetNextPageToken() != "" {
		t.Fatalf("page tokens = %q, %q; want a token only on the first page", token, resps[1].GetNextPageToken())
	}

	// Resuming from the token yields the rest of the same sequence.
	resumed, err := getTree(t, env, &repb.GetTreeRequest{RootDigest: root.Proto(), PageSize: 3, PageToken: token})
	if err != nil {
		t.Fatal(err)
	}
	if got := fileNames(resumed); len(got) != 1 || got[0] != all[3] {
		t.Errorf("resumed directories = %v, want [%s]", got, all[3])
	}
}

func TestGetTreeErrors(t *testing.T) {
	env := newTestEnv(t)
	leaf := env.putDirectory(t, "leaf")
	root := env.putDirectory(t, "root", leaf)

	absentChild := digest.OfBytes([]byte("absent directory"))
	incomplete := env.putDirectory(t, "incomplete", absentChild)
	notADirectory := env.put(t, []byte{0xff, 0xff, 0xff})

	tests := []struct {
		name string
		req  *repb.GetTreeRequest
		want codes.Code
	}{
		{"missing root", &repb.GetTreeRequest{RootDigest: absentChild.Proto()}, codes.NotFound},
		{"missing subdirectory", &repb.GetTreeRequest{RootDigest: incomplete.Proto()}, codes.NotFound},
		{"not a directory", &repb.GetTreeRequest{RootDigest: notADirectory.Proto()}, codes.InvalidArgument},
		{"bad digest", &repb.GetTreeRequest{RootDigest: &repb.Digest{Hash: "bad"}}, codes.InvalidArgument},
		{"instance name", &repb.GetTreeRequest{InstanceName: "main", RootDigest: root.Proto()}, codes.InvalidArgument},
		{"negative page size", &repb.GetTreeRequest{RootDigest: root.Proto(), PageSize: -1}, codes.InvalidArgument},
		{"garbage page token", &repb.GetTreeRequest{RootDigest: root.Proto(), PageToken: "x"}, codes.InvalidArgument},
		{"page token past the end", &repb.GetTreeRequest{RootDigest: root.Proto(), PageToken: "99"}, codes.InvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := getTree(t, env, tt.req)
			wantCode(t, err, tt.want)
		})
	}
}

func TestSplitAndSpliceAreUnimplemented(t *testing.T) {
	env := newTestEnv(t)
	d := digest.OfBytes([]byte("x")).Proto()
	_, err := env.cas.SplitBlob(t.Context(), &repb.SplitBlobRequest{BlobDigest: d})
	wantCode(t, err, codes.Unimplemented)
	_, err = env.cas.SpliceBlob(t.Context(), &repb.SpliceBlobRequest{BlobDigest: d})
	wantCode(t, err, codes.Unimplemented)
}
