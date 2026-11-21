package server

import (
	"context"
	"errors"
	"fmt"
	"io"

	"google.golang.org/protobuf/proto"

	"github.com/afq984/labbuild/internal/cas"
	"github.com/afq984/labbuild/internal/digest"
)

// errMalformed marks a blob that cannot be decoded as the message it should
// hold.
var errMalformed = errors.New("malformed message")

// maxMessageBlobSize bounds the blobs that are read into memory to decode as
// a protobuf message (Directory, Tree). Digests come from clients, so the
// size cannot be trusted to be small.
const maxMessageBlobSize = 64 << 20

// readBlob returns the content of the blob with digest d. It fails with an
// error wrapping cas.ErrNotFound if the blob is missing.
func readBlob(ctx context.Context, store cas.Store, d digest.Digest) ([]byte, error) {
	r, err := store.Open(ctx, d)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, d.Size()))
	if err != nil {
		return nil, fmt.Errorf("reading blob %v: %w", d, err)
	}
	return b, nil
}

// readMessage reads the blob with digest d and decodes it into m.
func readMessage(ctx context.Context, store cas.Store, d digest.Digest, m proto.Message) error {
	if d.Size() > maxMessageBlobSize {
		return fmt.Errorf("blob %v is too large to decode (limit %d bytes): %w", d, maxMessageBlobSize, errMalformed)
	}
	b, err := readBlob(ctx, store, d)
	if err != nil {
		return err
	}
	if err := proto.Unmarshal(b, m); err != nil {
		return fmt.Errorf("decoding blob %v: %w: %w", d, errMalformed, err)
	}
	return nil
}
