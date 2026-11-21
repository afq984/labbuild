package server

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"

	"github.com/afq984/labbuild/internal/digest"
)

// patterned returns n bytes that do not repeat within a chunk, so that a
// misplaced chunk is noticed.
func patterned(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

// read runs a ByteStream Read and returns everything received.
func (e *testEnv) read(t *testing.T, req *bytestream.ReadRequest) ([]byte, int, error) {
	t.Helper()
	stream, err := e.byteStream.Read(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	var data []byte
	messages := 0
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return data, messages, nil
		}
		if err != nil {
			return data, messages, err
		}
		messages++
		data = append(data, resp.GetData()...)
	}
}

func readName(d digest.Digest) string { return "blobs/" + d.String() }

func uploadName(d digest.Digest) string {
	return "uploads/6f1c1a1e-0000-4000-8000-000000000000/blobs/" + d.String()
}

func TestRead(t *testing.T) {
	env := newTestEnv(t)
	data := patterned(3*readChunkSize + 100)
	d := env.put(t, data)

	got, messages, err := env.read(t, &bytestream.ReadRequest{ResourceName: readName(d)})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Error("data differs from the blob")
	}
	if messages != 4 {
		t.Errorf("got %d messages, want 4 chunks", messages)
	}
}

func TestReadOffsetAndLimit(t *testing.T) {
	env := newTestEnv(t)
	data := patterned(2*readChunkSize + 10)
	d := env.put(t, data)

	tests := []struct {
		name          string
		offset, limit int64
		want          []byte
	}{
		{"offset", 5, 0, data[5:]},
		{"offset into a later chunk", readChunkSize + 3, 0, data[readChunkSize+3:]},
		{"limit", 0, 20, data[:20]},
		{"offset and limit", 100, readChunkSize, data[100 : 100+readChunkSize]},
		{"limit beyond the end", 10, 1 << 30, data[10:]},
		{"offset at the end", int64(len(data)), 0, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, err := env.read(t, &bytestream.ReadRequest{ResourceName: readName(d), ReadOffset: tt.offset, ReadLimit: tt.limit})
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, tt.want) {
				t.Errorf("got %d bytes, want %d", len(got), len(tt.want))
			}
		})
	}
}

func TestReadEmptyBlob(t *testing.T) {
	env := newTestEnv(t)
	got, _, err := env.read(t, &bytestream.ReadRequest{ResourceName: readName(digest.Empty)})
	if err != nil || len(got) != 0 {
		t.Errorf("got %d bytes, %v; want no data and no error", len(got), err)
	}
}

func TestReadErrors(t *testing.T) {
	env := newTestEnv(t)
	d := env.put(t, []byte("0123456789"))
	absent := digest.OfBytes([]byte("absent"))
	tests := []struct {
		name string
		req  *bytestream.ReadRequest
		want codes.Code
	}{
		{"missing blob", &bytestream.ReadRequest{ResourceName: readName(absent)}, codes.NotFound},
		{"offset beyond the end", &bytestream.ReadRequest{ResourceName: readName(d), ReadOffset: 11}, codes.OutOfRange},
		{"negative offset", &bytestream.ReadRequest{ResourceName: readName(d), ReadOffset: -1}, codes.InvalidArgument},
		{"negative limit", &bytestream.ReadRequest{ResourceName: readName(d), ReadLimit: -1}, codes.InvalidArgument},
		{"bad resource name", &bytestream.ReadRequest{ResourceName: "blobs/nope"}, codes.InvalidArgument},
		{"instance name", &bytestream.ReadRequest{ResourceName: "main/" + readName(d)}, codes.InvalidArgument},
		{"compressed", &bytestream.ReadRequest{ResourceName: "compressed-blobs/zstd/" + d.String()}, codes.InvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := env.read(t, tt.req)
			wantCode(t, err, tt.want)
		})
	}
}

// write sends the requests on a Write stream and returns the response.
func (e *testEnv) write(t *testing.T, reqs ...*bytestream.WriteRequest) (*bytestream.WriteResponse, error) {
	t.Helper()
	stream, err := e.byteStream.Write(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reqs {
		if err := stream.Send(r); err != nil {
			break // the server ended the stream; CloseAndRecv has the reason
		}
	}
	return stream.CloseAndRecv()
}

func (e *testEnv) has(t *testing.T, d digest.Digest) bool {
	t.Helper()
	missing, err := e.blobs.FindMissing(t.Context(), []digest.Digest{d})
	if err != nil {
		t.Fatal(err)
	}
	return len(missing) == 0
}

func TestWrite(t *testing.T) {
	env := newTestEnv(t)
	data := patterned(3000)
	d := digest.OfBytes(data)
	name := uploadName(d)

	resp, err := env.write(t,
		&bytestream.WriteRequest{ResourceName: name, Data: data[:1000]},
		&bytestream.WriteRequest{WriteOffset: 1000, Data: data[1000:2500]},
		&bytestream.WriteRequest{ResourceName: name, WriteOffset: 2500, Data: data[2500:], FinishWrite: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetCommittedSize() != int64(len(data)) {
		t.Errorf("committed size = %d, want %d", resp.GetCommittedSize(), len(data))
	}
	got, _, err := env.read(t, &bytestream.ReadRequest{ResourceName: readName(d)})
	if err != nil || !bytes.Equal(got, data) {
		t.Errorf("blob after upload differs (err %v)", err)
	}
}

func TestWriteSingleRequest(t *testing.T) {
	env := newTestEnv(t)
	data := []byte("small")
	d := digest.OfBytes(data)
	resp, err := env.write(t, &bytestream.WriteRequest{ResourceName: uploadName(d), Data: data, FinishWrite: true})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetCommittedSize() != int64(len(data)) || !env.has(t, d) {
		t.Errorf("committed size = %d, stored = %v", resp.GetCommittedSize(), env.has(t, d))
	}
}

func TestWriteAlreadyPresent(t *testing.T) {
	env := newTestEnv(t)
	data := patterned(500)
	d := env.put(t, data)

	// The client sends only the start of the blob and does not finish; the
	// server still completes the upload with the full size.
	resp, err := env.write(t, &bytestream.WriteRequest{ResourceName: uploadName(d), Data: data[:10]})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetCommittedSize() != int64(len(data)) {
		t.Errorf("committed size = %d, want %d", resp.GetCommittedSize(), len(data))
	}
}

func TestWriteEmptyBlob(t *testing.T) {
	env := newTestEnv(t)
	resp, err := env.write(t, &bytestream.WriteRequest{ResourceName: uploadName(digest.Empty), FinishWrite: true})
	if err != nil || resp.GetCommittedSize() != 0 {
		t.Errorf("got %v, %v; want committed size 0", resp, err)
	}
}

func TestWriteErrors(t *testing.T) {
	data := []byte("0123456789")
	d := digest.OfBytes(data)
	name := uploadName(d)
	wrongData := []byte("abcdefghij")

	tests := []struct {
		name string
		reqs []*bytestream.WriteRequest
	}{
		{"content does not match the digest", []*bytestream.WriteRequest{{ResourceName: name, Data: wrongData, FinishWrite: true}}},
		{"finished early", []*bytestream.WriteRequest{{ResourceName: name, Data: data[:5], FinishWrite: true}}},
		{"finished without data", []*bytestream.WriteRequest{{ResourceName: name, FinishWrite: true}}},
		{"more data than the digest says", []*bytestream.WriteRequest{
			{ResourceName: name, Data: data},
			{WriteOffset: 10, Data: []byte("x"), FinishWrite: true},
		}},
		{"first offset is not zero", []*bytestream.WriteRequest{{ResourceName: name, WriteOffset: 3, Data: data[3:], FinishWrite: true}}},
		{"offset skips data", []*bytestream.WriteRequest{
			{ResourceName: name, Data: data[:4]},
			{WriteOffset: 5, Data: data[5:], FinishWrite: true},
		}},
		{"offset repeats data", []*bytestream.WriteRequest{
			{ResourceName: name, Data: data[:4]},
			{WriteOffset: 2, Data: data[2:], FinishWrite: true},
		}},
		{"resource name changes", []*bytestream.WriteRequest{
			{ResourceName: name, Data: data[:4]},
			{ResourceName: uploadName(digest.OfBytes([]byte("other"))), WriteOffset: 4, Data: data[4:], FinishWrite: true},
		}},
		{"stream ends without finish_write", []*bytestream.WriteRequest{{ResourceName: name, Data: data}}},
		{"no requests", nil},
		{"bad resource name", []*bytestream.WriteRequest{{ResourceName: "uploads/u/blobs/nope", Data: data, FinishWrite: true}}},
		{"read resource name", []*bytestream.WriteRequest{{ResourceName: readName(d), Data: data, FinishWrite: true}}},
		{"instance name", []*bytestream.WriteRequest{{ResourceName: "main/" + name, Data: data, FinishWrite: true}}},
		{"compressed", []*bytestream.WriteRequest{{ResourceName: "uploads/u/compressed-blobs/zstd/" + d.String(), Data: data, FinishWrite: true}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t)
			_, err := env.write(t, tt.reqs...)
			wantCode(t, err, codes.InvalidArgument)
			for _, blob := range [][]byte{data, wrongData, data[:5]} {
				if env.has(t, digest.OfBytes(blob)) {
					t.Errorf("a failed upload stored %q", blob)
				}
			}
		})
	}
}

func TestQueryWriteStatus(t *testing.T) {
	env := newTestEnv(t)
	data := []byte("queried")
	d := digest.OfBytes(data)

	resp, err := env.byteStream.QueryWriteStatus(t.Context(), &bytestream.QueryWriteStatusRequest{ResourceName: uploadName(d)})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetComplete() || resp.GetCommittedSize() != 0 {
		t.Errorf("got %v, want an incomplete upload of 0 bytes", resp)
	}

	env.put(t, data)
	resp, err = env.byteStream.QueryWriteStatus(t.Context(), &bytestream.QueryWriteStatusRequest{ResourceName: uploadName(d)})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.GetComplete() || resp.GetCommittedSize() != int64(len(data)) {
		t.Errorf("got %v, want a complete upload of %d bytes", resp, len(data))
	}

	_, err = env.byteStream.QueryWriteStatus(t.Context(), &bytestream.QueryWriteStatusRequest{ResourceName: "bad"})
	wantCode(t, err, codes.InvalidArgument)
}
