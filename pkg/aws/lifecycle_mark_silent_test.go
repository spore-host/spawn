package aws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/lifecycle/lifecycletest"

	"github.com/spore-host/spawn/internal/sdkanswer"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
)

// A creator whose lease mark is denied (spawn#1654) creates anyway and says
// nothing to the user: no line on stdout or stderr, one line in spawn's
// diagnostic log. Most users' IAM lacks the lease actions today (spawn#1666),
// and every CLI invocation is a new process, so any user-visible warning
// would be printed on every launch. The mark goes through a real DynamoDB
// client answered in-process, as a launch's does.
func TestADeniedLeaseMarkIsSilentAndTheCreateProceeds(t *testing.T) {
	var ops []string
	cfg := sdkanswer.Config("us-east-1", func(service, op string, _ any) (any, error) {
		ops = append(ops, service+"."+op)
		if service == "STS" {
			return &sts.GetCallerIdentityOutput{Account: sdkaws.String("111122223333"),
				Arn: sdkaws.String("arn:aws:iam::111122223333:user/u"), UserId: sdkaws.String("AIDAEXAMPLE")}, nil
		}
		if service == "DynamoDB" {
			return nil, &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform: dynamodb:DescribeTable"}
		}
		return nil, nil
	})
	var userOut, debug bytes.Buffer
	restore := lifecyclemark.Override(func(c sdkaws.Config, region string) (lifecycle.API, error) {
		c = c.Copy()
		c.Region = region
		return dynamodb.NewFromConfig(c), nil
	}, &userOut, func(format string, args ...any) { fmt.Fprintf(&debug, format+"\n", args...) })
	defer restore()

	stdout, stderr := captureStd(t, func() {
		if err := NewClientFromConfig(cfg).ImportKeyPair(context.Background(), "us-east-1", "k", []byte("ssh-ed25519 AAAA x")); err != nil {
			t.Errorf("the key import failed: %v", err)
		}
	})
	joined := strings.Join(ops, " ")
	if !strings.Contains(joined, "DynamoDB.") || !strings.Contains(joined, "EC2.ImportKeyPair") {
		t.Fatalf("calls %v: want the lease mark tried, then the import", ops)
	}
	if strings.Index(joined, "DynamoDB.") > strings.Index(joined, "EC2.ImportKeyPair") {
		t.Errorf("calls %v: the mark must come before the create", ops)
	}
	if userOut.Len()+len(stdout)+len(stderr) != 0 {
		t.Errorf("a denied mark was visible to the user: out %q, stdout %q, stderr %q", userOut.String(), stdout, stderr)
	}
	if !strings.Contains(debug.String(), "could not mark spawn active") || !strings.Contains(debug.String(), "AccessDenied") {
		t.Errorf("no diagnostic log line for the denied mark: %q", debug.String())
	}
}

// captureStd runs f with os.Stdout and os.Stderr redirected, and returns what
// each received.
func captureStd(t *testing.T, f func()) (string, string) {
	t.Helper()
	read := func(r *os.File, into *string, done chan struct{}) {
		b, _ := io.ReadAll(r)
		*into = string(b)
		close(done)
	}
	or, ow, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	er, ew, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	savedOut, savedErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = ow, ew
	var outS, errS string
	od, ed := make(chan struct{}), make(chan struct{})
	go read(or, &outS, od)
	go read(er, &errS, ed)
	func() {
		defer func() { os.Stdout, os.Stderr = savedOut, savedErr }()
		f()
	}()
	_ = ow.Close()
	_ = ew.Close()
	<-od
	<-ed
	return outS, errS
}

// heldLease answers every lifecycle table with a fake in which a teardown
// (the reaper) holds spawn's lease in scope, claimed now, and makes a
// mark's waits take no time.
func heldLease(t *testing.T, scope string) {
	t.Helper()
	ctx := context.Background()
	var mu sync.Mutex
	tables := map[string]*lifecycletest.Fake{}
	region := scope
	if scope == lifecyclemark.ScopeGlobal {
		region = lifecyclemark.ControlRegion
	}
	restore := lifecyclemark.Override(func(_ sdkaws.Config, r string) (lifecycle.API, error) {
		mu.Lock()
		defer mu.Unlock()
		if f, ok := tables[r]; ok {
			return f, nil
		}
		f := lifecycletest.New()
		tables[r] = f
		if r != region {
			return f, nil
		}
		// A mark bound back, so the scope's MarkActive has aged out by the
		// claim: a claim refuses a MarkActive younger than the bound.
		reaperNow := time.Now().Add(-lifecycle.DefaultMarkBound)
		reaper, err := lifecycle.New(lifecycle.Options{DynamoDB: func(string) (lifecycle.API, error) { return f, nil },
			ControlRegion: lifecyclemark.ControlRegion, Owner: "spawn-ttl-reaper",
			Now: func() time.Time { return reaperNow }, Sleep: func(context.Context, time.Duration) error { return nil }})
		if err != nil {
			return nil, err
		}
		if err := reaper.MarkActive(ctx, lifecyclemark.Tool, scope); err != nil {
			return nil, err
		}
		reaperNow = time.Now()
		it, _, err := reaper.Observe(ctx, lifecyclemark.Tool, scope, false)
		if err != nil {
			return nil, err
		}
		if _, err := reaper.ClaimIfUnchanged(ctx, lifecyclemark.Tool, scope, 0, lifecycle.ExpectOf(it, true)); err != nil {
			return nil, err
		}
		return f, nil
	}, io.Discard, func(string, ...any) {})
	t.Cleanup(restore)
	t.Cleanup(lifecyclemark.OverrideSleep(func(context.Context, time.Duration) error { return nil }))
}

// A creator stops at its mark while a teardown holds the scope's lease
// (spawn#1726): it returns ErrTeardownRunning and makes no call that
// creates, as the teardown may delete what it makes. These are the creators
// a detached sweep reaches: the CLI IAM flags' instance profile
// (applyCLIIAMToSweep), spored's shared profile (ensureDetachedInstanceProfile),
// and, for a regional scope, a key pair.
func TestACreatorStopsWhileATeardownHoldsTheLease(t *testing.T) {
	for _, c := range []struct {
		name, scope string
		create      func(*Client) error
	}{
		{"CreateOrGetInstanceProfile", lifecyclemark.ScopeGlobal, func(c *Client) error {
			_, err := c.CreateOrGetInstanceProfile(context.Background(), IAMRoleConfig{Policies: []string{"s3:ReadOnly"}})
			return err
		}},
		{"SetupSporedIAMRole", lifecyclemark.ScopeGlobal, func(c *Client) error {
			_, err := c.SetupSporedIAMRole(context.Background())
			return err
		}},
		{"ImportKeyPair", "us-east-1", func(c *Client) error {
			return c.ImportKeyPair(context.Background(), "us-east-1", "k", []byte("ssh-ed25519 AAAA x"))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var ops []string
			cfg := sdkanswer.Config("us-east-1", func(service, op string, _ any) (any, error) {
				if service == "STS" {
					return &sts.GetCallerIdentityOutput{Account: sdkaws.String("111122223333"),
						Arn: sdkaws.String("arn:aws:iam::111122223333:user/u"), UserId: sdkaws.String("AIDAEXAMPLE")}, nil
				}
				ops = append(ops, service+"."+op)
				return nil, nil
			})
			heldLease(t, c.scope)
			err := c.create(NewClientFromConfig(cfg))
			if !errors.Is(err, lifecyclemark.ErrTeardownRunning) {
				t.Fatalf("with a teardown holding %s: %v, want ErrTeardownRunning", c.scope, err)
			}
			if len(ops) != 0 {
				t.Errorf("calls %v while a teardown holds %s: the create must not start", ops, c.scope)
			}
		})
	}
}
