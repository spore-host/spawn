package main

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
)

// libs#103 (libs v0.60.0): Observe, the one call of the sweep that may make a
// lease table, now also waits for a new table to accept writes, up to the
// client's WaitTimeout. The sweep runs inside the reaper's one invocation,
// before the next account's TTL reaps, so that wait is bounded by
// leaseWaitTimeout, not lifecycle's 10-minute default, and the bound leaves
// the invocation (template.yaml's Timeout) most of its time. Here a table
// that never accepts the write: Observe gives up at the bound, with
// ErrWaitTimeout, which the sweep logs as the scope's lease unavailable.
func TestTheLeaseWaitFitsTheInvocation(t *testing.T) {
	b, err := os.ReadFile("template.yaml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^      Timeout:\s*(\d+)\s*$`).FindAllSubmatch(b, -1)
	if len(m) != 1 {
		t.Fatalf("template.yaml: %d function Timeout(s), want the reaper's one", len(m))
	}
	secs, _ := strconv.Atoi(string(m[0][1]))
	invocation := time.Duration(secs) * time.Second
	if leaseWaitTimeout <= 0 || leaseWaitTimeout >= lifecycle.DefaultWaitTimeout || leaseWaitTimeout > invocation/4 {
		t.Errorf("leaseWaitTimeout %s: want it set, under lifecycle's %s default, and at most a quarter of the %s invocation",
			leaseWaitTimeout, lifecycle.DefaultWaitTimeout, invocation)
	}

	opts := leaseOptions(aws.Config{Region: "us-east-1"})
	if opts.WaitTimeout != leaseWaitTimeout {
		t.Fatalf("the lease client's WaitTimeout is %s, want leaseWaitTimeout %s", opts.WaitTimeout, leaseWaitTimeout)
	}
	f := lifecycletest.New()
	var mu sync.Mutex
	made := false
	f.Err = func(op string, _ any) error {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case op == "CreateTable":
			made = true
		case made && (op == "TransactWriteItems" || op == "UpdateItem" || op == "PutItem"):
			return &ddbtypes.ResourceNotFoundException{Message: aws.String("Requested resource not found")}
		}
		return nil
	}
	clock := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	begin := clock
	opts.DynamoDB = func(string) (lifecycle.API, error) { return f, nil }
	opts.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	opts.Sleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		clock = clock.Add(d)
		return nil
	}
	c, err := lifecycle.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = c.Observe(context.Background(), fs.Tool, "us-east-1", false)
	waited := opts.Now().Sub(begin)
	if !errors.Is(err, lifecycle.ErrWaitTimeout) {
		t.Fatalf("Observe on a table that never accepts the write: %v, want ErrWaitTimeout", err)
	}
	if waited < leaseWaitTimeout || waited > leaseWaitTimeout+time.Minute {
		t.Errorf("Observe waited %s, want about leaseWaitTimeout (%s)", waited, leaseWaitTimeout)
	}
}
