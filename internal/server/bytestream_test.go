package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klauspost/compress/zstd"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/afq984/labbuild/internal/cas"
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

func zstdUploadName(d digest.Digest) string {
	return "uploads/6f1c1a1e-0000-4000-8000-000000000000/compressed-blobs/zstd/" + d.String()
}

func zstdFrame(t *testing.T, data []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	return enc.EncodeAll(data, nil)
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

func TestReadZstd(t *testing.T) {
	env := newTestEnv(t)
	data := patterned(3*readChunkSize + 100)
	d := env.put(t, data)
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	for _, offset := range []int64{0, readChunkSize + 3, d.Size()} {
		encoded, _, err := env.read(t, &bytestream.ReadRequest{
			ResourceName: "compressed-blobs/zstd/" + d.String(), ReadOffset: offset,
		})
		if err != nil || len(encoded) == 0 {
			t.Fatalf("read at %d returned %d bytes, %v", offset, len(encoded), err)
		}
		got, err := dec.DecodeAll(encoded, nil)
		if err != nil || !bytes.Equal(got, data[offset:]) {
			t.Errorf("decoded data at offset %d differs from the blob (err %v)", offset, err)
		}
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
		{"compressed with limit", &bytestream.ReadRequest{ResourceName: "compressed-blobs/zstd/" + d.String(), ReadLimit: 1}, codes.InvalidArgument},
		{"unknown compressor", &bytestream.ReadRequest{ResourceName: "compressed-blobs/gzip/" + d.String()}, codes.InvalidArgument},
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

func TestWriteZstd(t *testing.T) {
	env := newTestEnv(t)
	data := patterned(3*readChunkSize + 100)
	d := digest.OfBytes(data)
	name := zstdUploadName(d)
	encoded := zstdFrame(t, data)
	const split = 3 // even the frame header can span requests
	resp, err := env.write(t,
		&bytestream.WriteRequest{ResourceName: name, Data: encoded[:split]},
		&bytestream.WriteRequest{WriteOffset: split, Data: encoded[split:], FinishWrite: true})
	if want := int64(len(encoded)); err != nil || resp.GetCommittedSize() != want {
		t.Fatalf("write got %v, %v, want committed size %d", resp, err, want)
	}
	got, _, err := env.read(t, &bytestream.ReadRequest{ResourceName: readName(d)})
	if err != nil || !bytes.Equal(got, data) {
		t.Errorf("blob after upload differs (err %v)", err)
	}
	query, err := env.byteStream.QueryWriteStatus(t.Context(), &bytestream.QueryWriteStatusRequest{ResourceName: name})
	if err != nil || !query.GetComplete() || query.GetCommittedSize() != d.Size() {
		t.Errorf("query got %v, %v, want complete at %d", query, err, d.Size())
	}
	resp, err = env.write(t, &bytestream.WriteRequest{ResourceName: name, Data: encoded[:split]})
	if err != nil || resp.GetCommittedSize() != -1 {
		t.Errorf("write of existing blob got %v, %v, want committed size -1", resp, err)
	}
}

func TestWriteZstdErrors(t *testing.T) {
	data := []byte("the blob")
	d := digest.OfBytes(data)
	name := zstdUploadName(d)
	encoded := zstdFrame(t, data)
	badChecksum := bytes.Clone(encoded)
	badChecksum[len(badChecksum)-1] ^= 1
	// Use a single last raw block to test the window limit with a tiny blob.
	header := zstd.Header{WindowSize: 64 << 20}
	largeWindow, err := header.AppendTo(nil)
	if err != nil {
		t.Fatal(err)
	}
	largeWindow = append(largeWindow, byte(len(data)<<3|1), 0, 0)
	largeWindow = append(largeWindow, data...)
	for _, tt := range []struct {
		name string
		data []byte
	}{
		{"bad checksum", badChecksum},
		{"truncated frame", encoded[:len(encoded)-1]},
		{"oversized blob", zstdFrame(t, append(bytes.Clone(data), '!'))},
		{"oversized window", largeWindow},
		{"mismatched digest", zstdFrame(t, []byte("not blob"))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestEnv(t)
			_, err := env.write(t, &bytestream.WriteRequest{ResourceName: name, Data: tt.data, FinishWrite: true})
			wantCode(t, err, codes.InvalidArgument)
			if env.has(t, d) {
				t.Error("a failed upload stored the blob")
			}
			env.wantIncomplete(t, name, 0)
		})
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
		{"unknown compressor", []*bytestream.WriteRequest{{ResourceName: "uploads/u/compressed-blobs/gzip/" + d.String(), Data: data, FinishWrite: true}}},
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

// beginWrite waits until the server has read the first chunk and is waiting
// for the next request, so the client can interrupt the stream at that offset.
func (e *testEnv) beginWrite(t *testing.T, name string, data []byte) (bytestream.ByteStream_WriteClient, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	stream, err := e.byteStream.Write(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&bytestream.WriteRequest{ResourceName: name, Data: data}); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	return stream, cancel
}

func (e *testEnv) wantIncomplete(t *testing.T, name string, offset int64) {
	t.Helper()
	resp, err := e.byteStream.QueryWriteStatus(t.Context(), &bytestream.QueryWriteStatusRequest{ResourceName: name})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetComplete() || resp.GetCommittedSize() != offset {
		t.Fatalf("got %v, want an incomplete upload of %d bytes", resp, offset)
	}
}

func TestResumeWrite(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		caseName := "valid data"
		if corrupt {
			caseName = "corrupted continuation"
		}
		t.Run(caseName, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, err := cas.NewDiskStore(t.TempDir(), nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := store.Close(); err != nil {
						t.Error(err)
					}
				})
				env := newTestEnv(t, func(c *Config) { c.Blobs = store })
				data := patterned(3000)
				d := digest.OfBytes(data)
				name := uploadName(d)
				const offset = 1500
				stream, cancel := env.beginWrite(t, name, data[:offset])
				cancel()
				_, err = stream.CloseAndRecv()
				wantCode(t, err, codes.Canceled)
				env.wantIncomplete(t, name, offset)

				remaining := bytes.Clone(data[offset:])
				if corrupt {
					remaining[0] ^= 1
				}
				resp, err := env.write(t, &bytestream.WriteRequest{
					ResourceName: name, WriteOffset: offset, Data: remaining, FinishWrite: true,
				})
				if corrupt {
					wantCode(t, err, codes.InvalidArgument)
					if env.has(t, d) {
						t.Fatal("resumption stored corrupted data")
					}
					env.wantIncomplete(t, name, 0)
					return
				}
				if err != nil || resp.GetCommittedSize() != d.Size() {
					t.Fatalf("resume got %v, %v, want committed size %d", resp, err, d.Size())
				}
				got, _, err := env.read(t, &bytestream.ReadRequest{ResourceName: readName(d)})
				if err != nil || !bytes.Equal(got, data) {
					t.Fatalf("blob after resumption differs (err %v)", err)
				}
			})
		})
	}
}

func TestResumeWriteZstd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, err := cas.NewDiskStore(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Error(err)
			}
		})
		env := newTestEnv(t, func(c *Config) { c.Blobs = store })
		data := patterned(3*readChunkSize + 100)
		d := digest.OfBytes(data)
		name := zstdUploadName(d)
		const offset = readChunkSize + 7

		var buf bytes.Buffer
		enc, err := zstd.NewWriter(&buf, zstd.WithEncoderConcurrency(1))
		if err != nil {
			t.Fatal(err)
		}
		defer enc.Close()
		if _, err := enc.Write(data[:offset]); err != nil {
			t.Fatal(err)
		}
		// Flush a block, leaving the frame unfinished when the stream stops.
		if err := enc.Flush(); err != nil {
			t.Fatal(err)
		}
		stream, cancel := env.beginWrite(t, name, buf.Bytes())
		cancel()
		_, err = stream.CloseAndRecv()
		wantCode(t, err, codes.Canceled)
		env.wantIncomplete(t, name, offset)

		continuation := zstdFrame(t, data[offset:])
		const split = 19
		resp, err := env.write(t,
			&bytestream.WriteRequest{ResourceName: name, WriteOffset: offset, Data: continuation[:split]},
			&bytestream.WriteRequest{WriteOffset: offset + split, Data: continuation[split:], FinishWrite: true})
		if want := offset + int64(len(continuation)); err != nil || resp.GetCommittedSize() != want {
			t.Fatalf("resume got %v, %v, want committed size %d", resp, err, want)
		}
		got, _, err := env.read(t, &bytestream.ReadRequest{ResourceName: readName(d)})
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("blob after resumption differs (err %v)", err)
		}
	})
}

func TestRestartWrite(t *testing.T) {
	env := newTestEnv(t)
	data := []byte("0123456789")
	d := digest.OfBytes(data)
	name := uploadName(d)
	_, err := env.write(t, &bytestream.WriteRequest{ResourceName: name, Data: []byte("wrong")})
	wantCode(t, err, codes.InvalidArgument)

	// The same digest and UUID with a different suffix is a different upload.
	env.wantIncomplete(t, name+"/other", 0)
	_, err = env.write(t, &bytestream.WriteRequest{ResourceName: name, WriteOffset: 4, Data: data[4:], FinishWrite: true})
	wantCode(t, err, codes.InvalidArgument)
	if msg := status.Convert(err).Message(); msg != "write_offset is 4 but 5 bytes were received so far" {
		t.Errorf("wrong offset error = %q", msg)
	}
	env.wantIncomplete(t, name, 5)

	resp, err := env.write(t, &bytestream.WriteRequest{ResourceName: name, Data: data, FinishWrite: true})
	if err != nil || resp.GetCommittedSize() != d.Size() || !env.has(t, d) {
		t.Fatalf("restart got %v, %v, want blob of %d bytes in the CAS", resp, err, d.Size())
	}
}

func TestQueryWriteStatusWaitsForWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newTestEnv(t)
		data := []byte("0123456789")
		name := uploadName(digest.OfBytes(data))
		stream, stopWrite := env.beginWrite(t, name, data[:5])

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := env.byteStream.QueryWriteStatus(ctx, &bytestream.QueryWriteStatusRequest{ResourceName: name})
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("QueryWriteStatus returned while Write was active (err %v)", err)
		default:
		}
		cancel()
		wantCode(t, <-done, codes.Canceled)
		stopWrite()
		_, err := stream.CloseAndRecv()
		wantCode(t, err, codes.Canceled)
		env.wantIncomplete(t, name, 5)
	})
}

func TestParkedUploadCleanup(t *testing.T) {
	const idle = time.Minute
	for _, reason := range []string{"idle timeout", "server stop"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				store, err := cas.NewDiskStore(dir, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := store.Close(); err != nil {
						t.Error(err)
					}
				})
				env := newTestEnv(t, func(c *Config) {
					c.Blobs = store
					c.uploadIdleTime = idle
				})
				d := digest.OfBytes([]byte("0123456789"))
				name := uploadName(d)
				_, err = env.write(t, &bytestream.WriteRequest{ResourceName: name, Data: []byte("01234")})
				wantCode(t, err, codes.InvalidArgument)
				countTempFiles := func() int {
					entries, err := os.ReadDir(filepath.Join(dir, "tmp"))
					if err != nil {
						t.Fatal(err)
					}
					return len(entries)
				}
				env.wantIncomplete(t, name, 5)
				if n := countTempFiles(); n != 1 {
					t.Fatalf("found %d temporary files while parked, want 1", n)
				}
				if reason == "idle timeout" {
					<-time.After(idle) // advances the synctest clock
					synctest.Wait()
					env.wantIncomplete(t, name, 0)
				} else {
					env.stop()
				}
				if n := countTempFiles(); n != 0 {
					t.Fatalf("found %d temporary files after cleanup, want 0", n)
				}
			})
		})
	}
}
