package lifecyclemark

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
)

// noRouteAPI is the global scope's table seen from a host with no route to
// ControlRegion (a nested spore's head on a private subnet with only its
// own region's endpoints, spawn#1743). With dial set, a call fails at once
// as a dial does that the host refuses; without it, a call waits until its
// context ends, as a dial to a blackholed address waits out its timeout (the
// SDK's 30 s, three attempts).
type noRouteAPI struct {
	lifecycle.API
	calls *atomic.Int32
	dial  bool
}

func (a noRouteAPI) TransactWriteItems(ctx context.Context, _ *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	a.calls.Add(1)
	if a.dial {
		return nil, &smithy.OperationError{ServiceID: "DynamoDB", OperationName: "TransactWriteItems",
			Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: network is unreachable")}}
	}
	<-ctx.Done()
	return nil, &smithy.OperationError{ServiceID: "DynamoDB", OperationName: "TransactWriteItems", Err: ctx.Err()}
}

// withCallTimeout sets callTimeout for one test.
func withCallTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := callTimeout
	callTimeout = d
	t.Cleanup(func() { callTimeout = prev })
}

// noRoute installs an account whose region us-west-2 is reachable and whose
// global scope's table is a noRouteAPI; it returns the regional table, the
// global table's call count and the diagnostic log.
func noRoute(t *testing.T, dial bool) (*lifecycletest.Fake, *atomic.Int32, *bytes.Buffer) {
	t.Helper()
	regional, calls := lifecycletest.New(), &atomic.Int32{}
	var user bytes.Buffer
	debug := install(t, func(_ aws.Config, region string) (lifecycle.API, error) {
		if region == ControlRegion {
			return noRouteAPI{API: lifecycletest.New(), calls: calls, dial: dial}, nil
		}
		return regional, nil
	}, &user)
	t.Cleanup(func() {
		if user.Len() != 0 {
			t.Errorf("an unreachable table printed to the user:\n%s", user.String())
		}
	})
	return regional, calls, debug
}

// spawn#1743: a launch marks the global scope's table in us-east-1 from any
// region. From a host with no route there, each call gives up within
// callTimeout rather than the SDK's minute and a half, the launch goes on
// (Mark returns nil), and the process does not try that table again: one
// bounded try per process, not one per launch. The region is still marked.
func TestAnUnreachableGlobalTableCostsOneBoundedTryPerProcess(t *testing.T) {
	for _, dial := range []bool{false, true} {
		name := "a blackholed address"
		if dial {
			name = "a dial the host refuses"
		}
		t.Run(name, func(t *testing.T) {
			withCallTimeout(t, 50*time.Millisecond)
			regional, calls, debug := noRoute(t, dial)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for i := 0; i < 3; i++ {
				start := time.Now()
				if err := Mark(ctx, cfgFor("AKIA1"), "us-west-2", ScopeGlobal); err != nil {
					t.Fatalf("mark %d: %v, want nil (the launch goes on)", i, err)
				}
				if d := time.Since(start); d > 2*time.Second {
					t.Fatalf("mark %d took %s: an unreachable table may cost at most callTimeout (%s)", i, d, callTimeout)
				}
			}
			if n := calls.Load(); n != 1 {
				t.Errorf("the unreachable table was called %d times in one process, want 1", n)
			}
			item(t, regional, "us-west-2")
			log := debug.String()
			if n := strings.Count(log, "could not reach the lease for the global scope"); n != 1 {
				t.Errorf("%d diagnostic lines about the unreachable table, want 1:\n%s", n, log)
			}
		})
	}
}

// A mark whose own context ends (the command interrupted) has not found the
// table unreachable: the next mark in the process tries it again.
func TestAMarkInterruptedIsNotTakenForAnUnreachableTable(t *testing.T) {
	withCallTimeout(t, 200*time.Millisecond)
	_, calls, debug := noRoute(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_ = Mark(ctx, cfgFor("AKIA1"), "us-west-2", ScopeGlobal)
	again, cancelAgain := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelAgain()
	if err := Mark(again, cfgFor("AKIA1"), "us-west-2", ScopeGlobal); err != nil {
		t.Fatalf("second mark: %v", err)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("the table was called %d times, want 2: an interrupted mark proves nothing about it", n)
	}
	if !strings.Contains(debug.String(), "could not reach the lease for the global scope") {
		t.Errorf("the second mark, which ran out its callTimeout, was not logged as unreachable:\n%s", debug.String())
	}
}
