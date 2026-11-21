// Package execution defines the contract between the Execution service, which
// accepts actions from clients, and the executor that runs them.
package execution

import (
	"context"
	"errors"
	"fmt"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"

	"github.com/afq984/labbuild/internal/digest"
	"github.com/afq984/labbuild/internal/environment"
)

// A Request asks an executor to run one action.
type Request struct {
	// ActionDigest is the digest of Action.
	ActionDigest digest.Digest

	// Action is the action to run. Its Command and input root are in the CAS.
	Action *repb.Action

	// Environment is the environment the action's platform selects.
	Environment environment.Environment
}

// An Outcome is what running an action produced.
type Outcome struct {
	// Result holds the exit code, outputs, stdout and stderr. The blobs it
	// refers to are in the CAS.
	Result *repb.ActionResult

	// TimedOut reports that the action was killed because it ran past its
	// timeout. Result then holds whatever the action produced until then.
	TimedOut bool

	// Message is a human-readable note for the client, for example that the
	// action was killed for using too much memory. It may be empty. A
	// result with a message is never cached: something outside the action's
	// inputs shaped it.
	Message string
}

// An Executor runs actions. Implementations are safe for concurrent use and
// decide themselves how many actions run at once.
//
// Execute returns an error only if the action could not be run, not if it
// ran and failed: a non-zero exit code is part of the Outcome.
type Executor interface {
	Execute(ctx context.Context, req Request) (Outcome, error)
}

// ErrInvalidAction is wrapped by errors that say the action, its command or
// its input tree is malformed and can never run as given. The Execution
// service reports it as INVALID_ARGUMENT. Running the action again fails the
// same way, so clients should not retry.
var ErrInvalidAction = errors.New("invalid action")

// ErrInvalidOutput is wrapped by errors that say the action ran, but what it
// left behind breaks a rule of the API, for example a symlink with an
// absolute target when the server disallows them. The Execution service
// reports it as FAILED_PRECONDITION, without the details that mean "missing
// blobs". The action would break the rule again, so clients should not
// retry.
var ErrInvalidOutput = errors.New("invalid output")

// MissingBlobsError reports that an action could not run because blobs it
// needs are not in the CAS. The Remote Execution API has clients upload them
// and try again.
type MissingBlobsError struct {
	Digests []digest.Digest
}

func (e *MissingBlobsError) Error() string {
	if len(e.Digests) == 0 {
		return "blobs needed by the action are missing from the CAS"
	}
	return fmt.Sprintf("%d blobs needed by the action are missing from the CAS, for example %v", len(e.Digests), e.Digests[0])
}
