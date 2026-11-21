package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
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
	blobs   cas.Store
	uploads *uploadRegistry
}

// Read streams a blob, from read_offset and for at most read_limit bytes if
// that is non-zero.
func (s *byteStreamServer) Read(req *bytestream.ReadRequest, stream bytestream.ByteStream_ReadServer) error {
	d, compressed, err := parseReadResourceName(req.GetResourceName())
	if err != nil {
		return err
	}
	offset, limit := req.GetReadOffset(), req.GetReadLimit()
	if offset < 0 || limit < 0 {
		return status.Errorf(codes.InvalidArgument, "read_offset and read_limit must not be negative, got %d and %d", offset, limit)
	}
	if compressed && limit != 0 {
		return status.Error(codes.InvalidArgument, "read_limit must be zero for compressed blobs")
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
	data := io.LimitReader(r, remaining)
	if compressed {
		return sendZstdChunks(stream, data)
	}
	return sendChunks(stream, data)
}

func sendZstdChunks(stream bytestream.ByteStream_ReadServer, r io.Reader) error {
	w := &readChunkWriter{stream: stream}
	enc, err := zstd.NewWriter(w, zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithEncoderConcurrency(1), zstd.WithZeroFrames(true))
	if err != nil {
		return storeError(err)
	}
	if _, err = io.Copy(enc, r); err == nil {
		err = enc.Close()
	}
	if w.err != nil {
		return w.err
	}
	return storeErrorOrNil(err)
}

// readChunkWriter caps each response even when the encoder emits a larger block.
type readChunkWriter struct {
	stream bytestream.ByteStream_ReadServer
	err    error
}

func (w *readChunkWriter) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		n := min(len(data), readChunkSize)
		if err := w.stream.Send(&bytestream.ReadResponse{Data: bytes.Clone(data[:n])}); err != nil {
			w.err = err
			return written, err
		}
		written += n
		data = data[n:]
	}
	return written, nil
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

// Write streams a blob into the CAS, which verifies it before publishing.
// An interrupted stream can resume at the offset reported by
// QueryWriteStatus, or restart at offset zero.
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
	if err := s.uploads.acquire(ctx, name); err != nil {
		return storeError(err)
	}
	defer s.uploads.release(name)

	// If the blob is already there, the spec has the server finish the
	// upload at once, whatever the client has sent so far.
	missing, err := s.blobs.FindMissing(ctx, []digest.Digest{d})
	if err != nil {
		return storeError(err)
	}
	if len(missing) == 0 {
		s.uploads.discard(name)
		return stream.SendAndClose(&bytestream.WriteResponse{CommittedSize: d.Size()})
	}

	up, err := s.uploads.start(name, s.blobs, d, req.GetWriteOffset())
	if err != nil {
		return err
	}
	park := false
	defer func() {
		if park {
			s.uploads.park(name)
		} else {
			s.uploads.discard(name)
		}
	}()
	for {
		if err := up.accept(req, name); err != nil {
			return err
		}
		if req.GetFinishWrite() {
			break
		}
		if req, err = stream.Recv(); err != nil {
			park = true
			return recvError(err)
		}
	}
	if err := up.finish(); err != nil {
		return err
	}
	return stream.SendAndClose(&bytestream.WriteResponse{CommittedSize: up.received})
}

// recvError reports a stream closed by the client without finish_write as
// incomplete, even though the upload can be resumed by a later stream.
func recvError(err error) error {
	if errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "the stream ended before a request with finish_write")
	}
	return err
}

// QueryWriteStatus reports the full size of a blob in the CAS, the received
// size of an interrupted upload, or zero when there is no resumable state.
func (s *byteStreamServer) QueryWriteStatus(ctx context.Context, req *bytestream.QueryWriteStatusRequest) (*bytestream.QueryWriteStatusResponse, error) {
	name := req.GetResourceName()
	_, d, err := parseWriteResourceName(name)
	if err != nil {
		return nil, err
	}
	if err := s.uploads.acquire(ctx, name); err != nil {
		return nil, storeError(err)
	}
	defer s.uploads.release(name)
	missing, err := s.blobs.FindMissing(ctx, []digest.Digest{d})
	if err != nil {
		return nil, storeError(err)
	}
	if len(missing) > 0 {
		// With no parked upload, return zero. The spec calls for
		// NOT_FOUND if the upload never reached the service, but Bazel
		// treats it as fatal and we can't distinguish a dropped upload.
		return &bytestream.QueryWriteStatusResponse{CommittedSize: s.uploads.offset(name)}, nil
	}
	return &bytestream.QueryWriteStatusResponse{CommittedSize: d.Size(), Complete: true}, nil
}

// accept checks one request against the upload so far and passes its data on.
func (up *upload) accept(req *bytestream.WriteRequest, firstName string) error {
	if n := req.GetResourceName(); n != "" && n != firstName {
		return status.Errorf(codes.InvalidArgument, "resource_name %q differs from %q of the first request", n, firstName)
	}
	if err := checkWriteOffset(req.GetWriteOffset(), up.received); err != nil {
		return err
	}
	if int64(len(req.GetData())) > up.digest.Size()-up.received {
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

func checkWriteOffset(offset, received int64) error {
	if offset != received {
		return status.Errorf(codes.InvalidArgument, "write_offset is %d but %d bytes were received so far", offset, received)
	}
	return nil
}
