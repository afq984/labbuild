package server

import (
	"context"
	"crypto/rand"
	"sync"
	"time"

	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"google.golang.org/protobuf/types/known/anypb"
)

// operationRetention is how long a finished operation stays known, so that a
// client that lost its connection can still collect the result with
// WaitExecution.
const operationRetention = 10 * time.Minute

// operations is the registry of the executions this server has started, by
// operation name. It lives in memory: operations do not survive a restart.
type operations struct {
	mu     sync.Mutex
	byName map[string]*operation

	// afterFunc runs f once d has passed. It is a field so that tests do not
	// have to wait.
	afterFunc func(d time.Duration, f func())
}

func newOperations() *operations {
	return &operations{
		byName:    make(map[string]*operation),
		afterFunc: func(d time.Duration, f func()) { time.AfterFunc(d, f) },
	}
}

// operation is one execution as the clients see it: first running, then
// done. Only these two states exist, so a watcher that misses an update loses
// nothing.
type operation struct {
	name   string
	action *repb.Digest

	// initial is the running state op was created in. It is immutable.
	initial *longrunningpb.Operation

	mu      sync.Mutex
	current *longrunningpb.Operation
	changed chan struct{} // closed, and replaced, when current changes
}

// start registers a new running operation for the action.
func (o *operations) start(action *repb.Digest) *operation {
	op := &operation{
		name:    "operations/" + rand.Text(),
		action:  action,
		changed: make(chan struct{}),
	}
	op.initial = op.snapshot(repb.ExecutionStage_EXECUTING, nil)
	op.current = op.initial

	o.mu.Lock()
	o.byName[op.name] = op
	o.mu.Unlock()
	return op
}

// get returns the operation with the given name, if it is still known.
func (o *operations) get(name string) (*operation, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	op, ok := o.byName[name]
	return op, ok
}

// finish completes op with resp and schedules it to be forgotten.
func (o *operations) finish(op *operation, resp *repb.ExecuteResponse) {
	op.mu.Lock()
	op.current = op.snapshot(repb.ExecutionStage_COMPLETED, resp)
	close(op.changed)
	op.mu.Unlock()

	o.afterFunc(operationRetention, func() {
		o.mu.Lock()
		delete(o.byName, op.name)
		o.mu.Unlock()
	})
}

// snapshot builds the Operation message for a stage. A response means the
// operation is done.
func (op *operation) snapshot(stage repb.ExecutionStage_Value, resp *repb.ExecuteResponse) *longrunningpb.Operation {
	meta, _ := anypb.New(&repb.ExecuteOperationMetadata{Stage: stage, ActionDigest: op.action})
	snap := &longrunningpb.Operation{Name: op.name, Metadata: meta}
	if resp != nil {
		snap.Done = true
		any, _ := anypb.New(resp)
		snap.Result = &longrunningpb.Operation_Response{Response: any}
	}
	return snap
}

// watch sends the state of op to send, and every later state until the
// operation is done or ctx ends. A state equal to sent, which the caller has
// already sent, is skipped.
func (op *operation) watch(ctx context.Context, sent *longrunningpb.Operation, send func(*longrunningpb.Operation) error) error {
	for {
		op.mu.Lock()
		current, changed := op.current, op.changed
		op.mu.Unlock()

		if current != sent {
			if err := send(current); err != nil {
				return err
			}
			sent = current
		}
		if current.GetDone() {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
