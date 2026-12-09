//go:build linux && dqlite

package cluster

import (
	"errors"
	"fmt"
	"io"
	"testing"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"
)

// gatewayFailure renders a failure response the way the go-dqlite client's
// request error does (internal/protocol/errors.go: "%s (%d)" of the
// description and the code), which this package cannot construct.
type gatewayFailure struct {
	code        uint64
	description string
}

func (e gatewayFailure) Error() string { return fmt.Sprintf("%s (%d)", e.description, e.code) }

// The leader gateway answers a role change or a removal made while another
// membership change is in progress with raft's RAFT_CANTCHANGE text and
// SQLITE_BUSY (dqlite src/translate.c, src/raft/err.h). The adapter turns
// exactly that answer into ErrMembershipChangeInProgress and leaves every
// other answer as it is.
func TestTheLeadersChangeInProgressRefusalIsTyped(t *testing.T) {
	inProgress := gatewayFailure{code: 5, description: "a configuration change is already in progress"}
	err := membershipChangeRefusal(inProgress)
	if !errors.Is(err, ErrMembershipChangeInProgress) || err.Error() != "the database leader is still carrying out another membership change: a configuration change is already in progress (5)" {
		t.Fatalf("refusal = %v", err)
	}
	var kept gatewayFailure
	if !errors.As(err, &kept) || kept != inProgress {
		t.Fatalf("the gateway's answer is not kept: %v", err)
	}
	for _, other := range []error{
		nil,
		gatewayFailure{code: 1, description: "a configuration change is already in progress"},
		gatewayFailure{code: 5, description: "database is locked"},
		gatewayFailure{code: 10506, description: "server has lost leadership"},
		gatewayFailure{code: 1, description: "no connection to remote server available"},
		fmt.Errorf("assign: %w", inProgress),
		dqlitedriver.ErrNoAvailableLeader,
		io.ErrUnexpectedEOF,
	} {
		if got := membershipChangeRefusal(other); got != other || errors.Is(got, ErrMembershipChangeInProgress) {
			t.Fatalf("%v became %v", other, got)
		}
	}
}
