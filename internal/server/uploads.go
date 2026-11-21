package server

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/afq984/labbuild/internal/cas"
	"github.com/afq984/labbuild/internal/digest"
)

// uploadIdleTime is how long an interrupted upload waits for a client to
// resume it. Clients retry within seconds; the rest is room for slow backoff.
const uploadIdleTime = 10 * time.Minute

// uploadRegistry keeps the uploads of interrupted Write streams, keyed by
// resource name, so that a later stream can continue one where it stopped.
// Each upload is a single cas.Store.Put fed through a pipe: however many
// streams contribute to it, Put sees one stream of bytes and verifies all of
// them before it publishes the blob (rule 2 in
// docs/design/cache-integrity.md).
//
// Its mutex protects the maps and timers. A caller must acquire the resource
// name before reading or advancing the upload's byte count.
type uploadRegistry struct {
	ctx    context.Context
	cancel context.CancelFunc
	idle   time.Duration

	mu      sync.Mutex
	active  map[string]chan struct{}
	pending map[string]*upload
	workers sync.WaitGroup // Put workers and idle callbacks
}

func newUploadRegistry(lifetime context.Context, idle time.Duration) *uploadRegistry {
	if lifetime == nil {
		lifetime = context.Background()
	}
	if idle == 0 {
		idle = uploadIdleTime
	}
	ctx, cancel := context.WithCancel(lifetime)
	return &uploadRegistry{
		ctx:     ctx,
		cancel:  cancel,
		idle:    idle,
		active:  make(map[string]chan struct{}),
		pending: make(map[string]*upload),
	}
}

// acquire waits for the previous stream to report its final offset, even
// when the retry arrives before that stream has noticed its cancellation.
func (r *uploadRegistry) acquire(ctx context.Context, name string) error {
	for {
		r.mu.Lock()
		if err := ctx.Err(); err != nil {
			r.mu.Unlock()
			return err
		}
		if err := r.ctx.Err(); err != nil {
			r.mu.Unlock()
			return err
		}
		active := r.active[name]
		if active == nil {
			r.active[name] = make(chan struct{})
			r.mu.Unlock()
			return nil
		}
		r.mu.Unlock()
		select {
		case <-active:
		case <-ctx.Done():
			return ctx.Err()
		case <-r.ctx.Done():
			return r.ctx.Err()
		}
	}
}

// release lets the next stream for name proceed.
func (r *uploadRegistry) release(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	close(r.active[name])
	delete(r.active, name)
}

// offset returns how many bytes the upload of name has received, or 0 if
// there is none. The caller must have acquired name.
func (r *uploadRegistry) offset(name string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pending[name].offset()
}

// start returns the upload a stream writing at offset continues: the parked
// upload of name if offset is not 0, or else a new one, which replaces any
// parked upload. The caller must have acquired name.
func (r *uploadRegistry) start(name string, store cas.Store, d digest.Digest, offset int64) (*upload, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ctx.Err(); err != nil {
		return nil, storeError(err)
	}
	up := r.pending[name]
	if offset != 0 {
		// In REAPI the first write_offset "refers to the offset in the
		// uncompressed form of the blob", even for a compressed stream.
		if err := checkWriteOffset(offset, uint64(up.offset())); err != nil {
			return nil, err
		}
		r.stopTimer(up)
		return up, nil
	}

	// Offset zero opens a fresh pipe and hash, even if this name has data.
	r.remove(name)
	pr, pw := io.Pipe()
	up = &upload{digest: d, pipe: pw, done: make(chan struct{})}
	r.pending[name] = up
	r.workers.Go(func() {
		up.err = store.Put(r.ctx, d, pr)
		// If Put returned early, unblock the writer so it sees the result.
		pr.Close()
		close(up.done)
	})
	return up, nil
}

// park keeps the upload of name for a later stream to resume, and aborts it
// if none does within the idle time.
func (r *uploadRegistry) park(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ctx.Err() != nil {
		r.remove(name)
		return
	}
	up := r.pending[name]
	r.workers.Add(1)
	var timer *time.Timer
	timer = time.AfterFunc(r.idle, func() {
		defer r.workers.Done()
		r.mu.Lock()
		defer r.mu.Unlock()
		// A resumed stream may have already stopped or replaced this timer.
		if up.timer == timer {
			up.timer = nil
			r.remove(name)
		}
	})
	up.timer = timer
}

// discard aborts the upload of name, if there is one, and waits until its
// Put has returned.
func (r *uploadRegistry) discard(name string) {
	r.mu.Lock()
	up := r.remove(name)
	r.mu.Unlock()
	if up != nil {
		up.wait()
	}
}

// remove, called with mu held, closes the pipe to wake a blocked Put and
// make it clean up its temporary file.
func (r *uploadRegistry) remove(name string) *upload {
	up := r.pending[name]
	if up != nil {
		r.stopTimer(up)
		delete(r.pending, name)
		up.pipe.CloseWithError(errors.New("upload aborted"))
	}
	return up
}

func (r *uploadRegistry) stopTimer(up *upload) {
	if up.timer != nil {
		if up.timer.Stop() {
			r.workers.Done()
		}
		up.timer = nil
	}
}

// close aborts every upload and waits until their Puts and timers are done.
// It is called when the server stops.
func (r *uploadRegistry) close() {
	r.mu.Lock()
	// Prevent new workers before waiting for existing ones. Cancellation
	// alone won't wake a Put that's blocked reading from a pipe.
	r.cancel()
	for name := range r.pending {
		r.remove(name)
	}
	r.mu.Unlock()
	r.workers.Wait()
}

// upload feeds every stream for a resource into the same verified Put.
type upload struct {
	digest   digest.Digest
	pipe     *io.PipeWriter
	done     chan struct{}
	err      error // result of Put, readable after done closes
	received int64 // uncompressed bytes written to the pipe
	timer    *time.Timer
}

func (up *upload) offset() int64 {
	if up == nil {
		return 0
	}
	return up.received
}

func (up *upload) wait() error {
	<-up.done
	return up.err
}
