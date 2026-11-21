package server

import (
	"context"
	"errors"
	"fmt"
	"io"

	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/afq984/labbuild/internal/cas"
	"github.com/afq984/labbuild/internal/digest"
)

// readChunkSize is the most data sent in one ReadResponse.
const readChunkSize = 64 << 10

// byteStreamServer implements the ByteStream service for CAS blobs.
type byteStreamServer struct {
	bytestream.UnimplementedByteStreamServer
	blobs cas.Store
}

// Read streams a blob, from read_offset and for at most read_limit bytes if
// that is non-zero.
func (s *byteStreamServer) Read(req *bytestream.ReadRequest, stream bytestream.ByteStream_ReadServer) error {
	d, err := parseReadResourceName(req.GetResourceName())
	if err != nil {
		return err
	}
	offset, limit := req.GetReadOffset(), req.GetReadLimit()
	if offset < 0 || limit < 0 {
		return status.Errorf(codes.InvalidArgument, "read_offset and read_limit must not be negative, got %d and %d", offset, limit)
	}
	if offset > d.Size() {
		return status.Errorf(codes.OutOfRange, "read_offset %d is beyond the end of the %d byte blob", offset, d.Size())
	}

	r, err := s.blobs.Open(stream.Context(), d)
	if err != nil {
		return storeError(err)
	}
	defer r.Close()
	if _, err := r.Seek(offset, io.SeekStart); err != nil {
		return storeError(fmt.Errorf("seeking in blob %v: %w", d, err))
	}

	remaining := d.Size() - offset
	if limit != 0 {
		remaining = min(remaining, limit)
	}
	return sendChunks(stream, io.LimitReader(r, remaining))
}

// sendChunks sends everything in r to stream in chunks.
func sendChunks(stream bytestream.ByteStream_ReadServer, r io.Reader) error {
	buf := make([]byte, readChunkSize)
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			if err := stream.Send(&bytestream.ReadResponse{Data: buf[:n]}); err != nil {
				return err
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil
		}
		if err != nil {
			return storeError(err)
		}
	}
}

// Write receives a blob and streams it into the CAS, which verifies it
// (rule 2). Uploads cannot be resumed: write_offset must continue exactly
// where the data received so far ends, starting at 0.
func (s *byteStreamServer) Write(stream bytestream.ByteStream_WriteServer) error {
	ctx := stream.Context()
	req, err := stream.Recv()
	if err != nil {
		return recvError(err)
	}
	name := req.GetResourceName()
	_, d, err := parseWriteResourceName(name)
	if err != nil {
		return err
	}

	// If the blob is already there, the spec has the server finish the
	// upload at once, whatever the client has sent so far.
	missing, err := s.blobs.FindMissing(ctx, []digest.Digest{d})
	if err != nil {
		return storeError(err)
	}
	if len(missing) == 0 {
		return stream.SendAndClose(&bytestream.WriteResponse{CommittedSize: d.Size()})
	}

	up := startUpload(ctx, s.blobs, d)
	defer up.abort()
	for {
		if err := up.accept(req, name); err != nil {
			return err
		}
		if req.GetFinishWrite() {
			break
		}
		if req, err = stream.Recv(); err != nil {
			return recvError(err)
		}
	}
	if err := up.finish(); err != nil {
		return err
	}
	return stream.SendAndClose(&bytestream.WriteResponse{CommittedSize: up.received})
}

// recvError converts an error from receiving a request. A stream that ends
// before finish_write is an incomplete upload, which cannot be resumed.
func recvError(err error) error {
	if errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "the stream ended before a request with finish_write")
	}
	return err
}

// QueryWriteStatus supports no resumption: uploads leave no state behind
// until they are complete, so a blob is either fully committed or unknown.
// A blob in the CAS is complete. Otherwise the client starts again at
// offset 0.
func (s *byteStreamServer) QueryWriteStatus(ctx context.Context, req *bytestream.QueryWriteStatusRequest) (*bytestream.QueryWriteStatusResponse, error) {
	_, d, err := parseWriteResourceName(req.GetResourceName())
	if err != nil {
		return nil, err
	}
	missing, err := s.blobs.FindMissing(ctx, []digest.Digest{d})
	if err != nil {
		return nil, storeError(err)
	}
	if len(missing) > 0 {
		// The spec calls for NOT_FOUND for an upload that never reached
		// the service. We can't distinguish it from a dropped upload,
		// and Bazel treats NOT_FOUND as fatal instead of restarting.
		return &bytestream.QueryWriteStatusResponse{}, nil
	}
	return &bytestream.QueryWriteStatusResponse{CommittedSize: d.Size(), Complete: true}, nil
}

// upload feeds the requests of one Write to cas.Store.Put through a pipe, so
// that a blob never has to be held in memory.
type upload struct {
	digest   digest.Digest
	pipe     *io.PipeWriter
	done     chan error // receives the result of Put, once
	finished bool       // done has been received from
	received int64      // bytes written to the pipe
}

func startUpload(ctx context.Context, store cas.Store, d digest.Digest) *upload {
	pr, pw := io.Pipe()
	up := &upload{digest: d, pipe: pw, done: make(chan error, 1)}
	go func() {
		err := store.Put(ctx, d, pr)
		// If Put returned without reading everything, unblock the writer.
		pr.CloseWithError(errors.New("upload is over"))
		up.done <- err
	}()
	return up
}

// accept checks one request against the upload so far and passes its data on.
func (up *upload) accept(req *bytestream.WriteRequest, firstName string) error {
	if n := req.GetResourceName(); n != "" && n != firstName {
		return status.Errorf(codes.InvalidArgument, "resource_name %q differs from %q of the first request", n, firstName)
	}
	if req.GetWriteOffset() != up.received {
		return status.Errorf(codes.InvalidArgument,
			"write_offset is %d but %d bytes were received so far; uploads cannot be resumed",
			req.GetWriteOffset(), up.received)
	}
	if up.received+int64(len(req.GetData())) > up.digest.Size() {
		return status.Errorf(codes.InvalidArgument, "more than the %d bytes of blob %v were sent", up.digest.Size(), up.digest)
	}
	if _, err := up.pipe.Write(req.GetData()); err != nil {
		// Put gave up before the end; its error is the reason.
		if putErr := up.wait(); putErr != nil {
			return storeError(putErr)
		}
		return storeError(err)
	}
	up.received += int64(len(req.GetData()))
	return nil
}

// finish ends the data and returns the result of storing the blob. Put
// rejects a blob that is shorter than its digest says.
func (up *upload) finish() error {
	up.pipe.Close()
	if err := up.wait(); err != nil {
		return storeError(err)
	}
	return nil
}

// abort stops an upload that did not finish, so that Put stores nothing.
func (up *upload) abort() {
	if !up.finished {
		up.pipe.CloseWithError(errors.New("upload aborted"))
		up.wait()
	}
}

func (up *upload) wait() error {
	up.finished = true
	return <-up.done
}
