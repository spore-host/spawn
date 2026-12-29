package lifecyclemark

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"
)

// spawn#1754: a mark that waited for a teardown and then marked returns nil,
// as any mark does, and TeardownWaitedOut says one was made: by those
// credentials, in that scope, each with its own number. A teardown that held
// the global scope while a launch waited may have deleted the profile the
// launch is about to reuse, and this is how the launch knows to look.
// Nothing else counts: a mark that did not wait, one that waited only for
// its table to be created, one the teardown made give up, or another
// identity's.
func TestTeardownWaitedOutNamesEachMarkThatWaitedForATeardown(t *testing.T) {
	ctx := context.Background()
	f := lifecycletest.New()
	var buf bytes.Buffer
	install(t, func(aws.Config, string) (lifecycle.API, error) { return f, nil }, &buf)
	// The teardown finishes on spawn's first wait (it deletes its item, as
	// Finish does once it has deleted what it covers).
	var lease *lifecycle.Lease
	sleeps := 0
	std.mu.Lock()
	std.sleep = func(ctx context.Context, _ time.Duration) error {
		sleeps++
		if lease != nil {
			l := lease
			lease = nil
			return l.Finish(ctx)
		}
		return nil
	}
	std.mu.Unlock()

	a, b := cfgFor("AKIA1"), cfgFor("AKIA2")
	if n := TeardownWaitedOut(ctx, a, ScopeGlobal); n != 0 {
		t.Fatalf("before any mark: %d, want 0", n)
	}

	// No teardown: a mark that does not wait.
	if err := Mark(ctx, a, "us-west-2"); err != nil {
		t.Fatal(err)
	}
	if n := TeardownWaitedOut(ctx, a, "us-west-2"); n != 0 {
		t.Errorf("a mark that waited for nothing: %d, want 0", n)
	}

	// A teardown holds the global scope, and finishes while spawn waits.
	lease = holdLease(t, f, ScopeGlobal)
	if err := Mark(ctx, a, ScopeGlobal); err != nil {
		t.Fatalf("a mark that waited out the teardown: %v, want nil", err)
	}
	if sleeps == 0 {
		t.Fatal("the mark did not wait: the test wants one that waits for the teardown")
	}
	first := TeardownWaitedOut(ctx, a, ScopeGlobal)
	if first == 0 {
		t.Fatal("a mark that waited out a teardown of the global scope: 0, want its number")
	}
	if n := TeardownWaitedOut(ctx, b, ScopeGlobal); n != 0 {
		t.Errorf("another identity's: %d, want 0 (it waited for nothing)", n)
	}
	if n := TeardownWaitedOut(ctx, a, "us-west-2"); n != 0 {
		t.Errorf("another scope's: %d, want 0", n)
	}
	// A later mark of the scope is the cached one: the number stands.
	if err := Mark(ctx, a, ScopeGlobal); err != nil {
		t.Fatal(err)
	}
	if n := TeardownWaitedOut(ctx, a, ScopeGlobal); n != first {
		t.Errorf("after a cached mark: %d, want %d", n, first)
	}

	// Another teardown, of a region, waited out by the same identity: a
	// number of its own, after the first.
	lease = holdLease(t, f, "eu-west-1")
	if err := Mark(ctx, a, "eu-west-1"); err != nil {
		t.Fatal(err)
	}
	if n := TeardownWaitedOut(ctx, a, "eu-west-1"); n <= first {
		t.Errorf("the second teardown waited out: %d, want a number after %d", n, first)
	}

	// A teardown that holds the scope all through the wait (the sleep
	// finishes only the lease it was handed above): the mark gives up, and
	// that is not a teardown waited out.
	holdLease(t, f, "ap-south-1")
	if err := Mark(ctx, b, "ap-south-1"); !errors.Is(err, ErrTeardownRunning) {
		t.Fatalf("a mark the teardown held all through: %v, want ErrTeardownRunning", err)
	}
	if n := TeardownWaitedOut(ctx, b, "ap-south-1"); n != 0 {
		t.Errorf("a mark that gave up: %d, want 0", n)
	}
	// That teardown then finishes, and the next mark of the scope, in the
	// same process, marks without waiting: a teardown has gone from the
	// scope since spawn last looked, so it counts (a long-lived process, an
	// MCP server, launches again after a refused launch).
	held := holdLease(t, f, "eu-central-1")
	if err := Mark(ctx, b, "eu-central-1"); !errors.Is(err, ErrTeardownRunning) {
		t.Fatalf("a mark the teardown held all through: %v, want ErrTeardownRunning", err)
	}
	if err := held.Finish(ctx); err != nil {
		t.Fatal(err)
	}
	before := sleeps
	if err := Mark(ctx, b, "eu-central-1"); err != nil {
		t.Fatalf("the mark after the teardown finished: %v, want nil", err)
	}
	if sleeps != before {
		t.Fatal("the later mark waited: the test wants one that does not")
	}
	if n := TeardownWaitedOut(ctx, b, "eu-central-1"); n == 0 {
		t.Error("a mark after one the teardown made give up: 0, want its number")
	}

	// A first mark of a region whose table is being created waits for the
	// table, not a teardown.
	g := lifecycletest.New()
	g.CreateDelay = 3
	install(t, func(aws.Config, string) (lifecycle.API, error) { return g, nil }, &buf)
	waits := 0
	std.mu.Lock()
	std.sleep = func(context.Context, time.Duration) error { waits++; return nil }
	std.mu.Unlock()
	if err := Mark(ctx, a, "sa-east-1"); err != nil {
		t.Fatal(err)
	}
	if waits == 0 {
		t.Fatal("the mark did not wait for its table: the test wants one that does")
	}
	if n := TeardownWaitedOut(ctx, a, "sa-east-1"); n != 0 {
		t.Errorf("a mark that waited for its table: %d, want 0", n)
	}
}
