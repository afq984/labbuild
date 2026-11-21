package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/klauspost/compress/zstd"
	"google.golang.org/genproto/googleapis/bytestream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/afq984/labbuild/internal/cas"
	"github.com/afq984/labbuild/internal/digest"
)

// readChunkSize is the most data sent in one ReadResponse.
const readChunkSize = 64 << 10

// maxZstdWindow bounds the amount of history a client can ask a decoder to keep.
const maxZstdWindow = 32 << 20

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
	_, d, compressed, err := parseWriteResourceName(name)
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
		size := d.Size()
		if compressed {
			size = -1
		}
		return stream.SendAndClose(&bytestream.WriteResponse{CommittedSize: size})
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
	input := &writeRequestReader{stream: stream, name: name, first: req, wireOffset: uint64(req.GetWriteOffset())}
	if compressed {
		err = receiveZstd(up, input)
	} else {
		_, err = io.Copy(up, input)
	}
	if input.recvErr != nil {
		// The decoder runs synchronously. All decoded bytes have reached Put
		// before we park and let QueryWriteStatus see the final offset.
		park = true
		return recvError(input.recvErr)
	}
	if input.requestErr != nil {
		return input.requestErr
	}
	if err != nil {
		if _, ok := status.FromError(err); compressed && !ok {
			return status.Errorf(codes.InvalidArgument, "decoding zstd upload: %v", err)
		}
		return err
	}
	// Bazel expects the final offset in this stream. QueryWriteStatus uses
	// the uncompressed offset so a later stream can start a fresh frame.
	if input.wireOffset > math.MaxInt64 {
		return status.Error(codes.InvalidArgument, "final write offset exceeds the range of committed_size")
	}
	if err := up.finish(); err != nil {
		return err
	}
	return stream.SendAndClose(&bytestream.WriteResponse{CommittedSize: int64(input.wireOffset)})
}

func receiveZstd(up *upload, input io.Reader) error {
	dec, err := zstd.NewReader(input, zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxWindow(maxZstdWindow), zstd.WithDecoderMaxMemory(maxZstdWindow))
	if err != nil {
		return storeError(err)
	}
	defer dec.Close()
	_, err = io.Copy(up, dec)
	return err
}

// writeRequestReader presents the data fields of a single Write stream in
// order. It records RPC errors separately because a decoder can turn a failed
// read into a truncated-frame error.
type writeRequestReader struct {
	stream     bytestream.ByteStream_WriteServer
	name       string
	first      *bytestream.WriteRequest
	wireOffset uint64
	data       []byte
	finished   bool
	requestErr error
	recvErr    error
}

func (r *writeRequestReader) Read(p []byte) (int, error) {
	for len(r.data) == 0 {
		if r.finished || r.recvErr != nil {
			return 0, io.EOF
		}
		if r.requestErr != nil {
			return 0, r.requestErr
		}
		req := r.first
		r.first = nil
		if req == nil {
			req, r.recvErr = r.stream.Recv()
			if r.recvErr != nil {
				return 0, io.EOF
			}
		}
		if n := req.GetResourceName(); n != "" && n != r.name {
			r.requestErr = status.Errorf(codes.InvalidArgument, "resource_name %q differs from %q of the first request", n, r.name)
			return 0, r.requestErr
		}
		// In REAPI, subsequent offsets are "the sum of the first request's
		// 'WriteRequest.write_offset' and the total size of all the compressed
		// data bundles in the previous requests." Identity uploads use the
		// same arithmetic with uncompressed data.
		if r.requestErr = checkWriteOffset(req.GetWriteOffset(), r.wireOffset); r.requestErr != nil {
			return 0, r.requestErr
		}
		r.data, r.finished = req.GetData(), req.GetFinishWrite()
		r.wireOffset += uint64(len(r.data))
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// recvError reports a stream closed by the client without finish_write as
// incomplete, even though the upload can be resumed by a later stream.
func recvError(err error) error {
	if errors.Is(err, io.EOF) {
		return status.Error(codes.InvalidArgument, "the stream ended before a request with finish_write")
	}
	return err
}

// QueryWriteStatus reports uncompressed sizes, either the full size of a blob
// in the CAS, the received size of an interrupted upload, or zero when there
// is no resumable state.
func (s *byteStreamServer) QueryWriteStatus(ctx context.Context, req *bytestream.QueryWriteStatusRequest) (*bytestream.QueryWriteStatusResponse, error) {
	name := req.GetResourceName()
	_, d, _, err := parseWriteResourceName(name)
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

// Write feeds uncompressed bytes to the upload's verified Put.
func (up *upload) Write(data []byte) (int, error) {
	if int64(len(data)) > up.digest.Size()-up.received {
		return 0, status.Errorf(codes.InvalidArgument, "more than the %d bytes of blob %v were sent", up.digest.Size(), up.digest)
	}
	n, err := up.pipe.Write(data)
	up.received += int64(n)
	if err != nil {
		// Put gave up before the end; its error is the reason.
		if putErr := up.wait(); putErr != nil {
			return n, storeError(putErr)
		}
		return n, storeError(err)
	}
	return n, nil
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

func checkWriteOffset(offset int64, received uint64) error {
	if offset < 0 || uint64(offset) != received {
		return status.Errorf(codes.InvalidArgument, "write_offset is %d but %d bytes were received so far", offset, received)
	}
	return nil
}
