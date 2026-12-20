//go:build e2e_tier0

package e2e

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"

	"github.com/spore-host/spawn/pkg/testutil"
)

// Tier 0 coverage for spawn#1667: a RunInstances the SDK retries after its
// response was lost is one launch, as it is on EC2, and spawn's retry carries
// the token that makes it so.

// runInstancesInput is a one-instance launch of itype under token.
func runInstancesInput(ami, itype, token string) *ec2.RunInstancesInput {
	return &ec2.RunInstancesInput{
		ImageId:      aws.String(ami),
		InstanceType: ec2types.InstanceType(itype),
		MinCount:     aws.Int32(1),
		MaxCount:     aws.Int32(1),
		ClientToken:  aws.String(token),
	}
}

// instanceIDs is every instance EC2 reports, in the order it reports them.
func instanceIDs(t *testing.T, c *ec2.Client) []string {
	t.Helper()
	out, err := c.DescribeInstances(context.Background(), &ec2.DescribeInstancesInput{})
	if err != nil {
		t.Fatalf("DescribeInstances: %v", err)
	}
	var ids []string
	for _, r := range out.Reservations {
		for _, inst := range r.Instances {
			ids = append(ids, aws.ToString(inst.InstanceId))
		}
	}
	return ids
}

// TestTier0_RunInstancesClientTokenIsIdempotent pins ec2ClientTokens to EC2's
// rules: a repeated token returns the launch it made and makes no other, a
// token reused with different parameters is refused, and a new token is a new
// launch. The last is what keeps a real double launch, two calls with two
// tokens, visible to every Tier 0 test.
func TestTier0_RunInstancesClientTokenIsIdempotent(t *testing.T) {
	env := startSpawnSubstrate(t)
	c := env.EC2Client()
	ctx := context.Background()
	ami := testutil.RegisterTestAMI(t, c)

	first, err := c.RunInstances(ctx, runInstancesInput(ami, "c5.large", "spawn-1667-a"))
	if err != nil {
		t.Fatalf("RunInstances: %v", err)
	}
	again, err := c.RunInstances(ctx, runInstancesInput(ami, "c5.large", "spawn-1667-a"))
	if err != nil {
		t.Fatalf("RunInstances, same token: %v", err)
	}
	firstID, againID := aws.ToString(first.Instances[0].InstanceId), aws.ToString(again.Instances[0].InstanceId)
	if firstID != againID {
		t.Errorf("the same ClientToken launched %s and then %s; EC2 returns the first launch", firstID, againID)
	}
	if ids := instanceIDs(t, c); len(ids) != 1 {
		t.Fatalf("one ClientToken, sent twice, left %d instances %v; want 1", len(ids), ids)
	}

	_, err = c.RunInstances(ctx, runInstancesInput(ami, "c5.xlarge", "spawn-1667-a"))
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "IdempotentParameterMismatch" {
		t.Errorf("the token again with another instance type: err = %v, want IdempotentParameterMismatch", err)
	}

	if _, err := c.RunInstances(ctx, runInstancesInput(ami, "c5.large", "spawn-1667-b")); err != nil {
		t.Fatalf("RunInstances, new token: %v", err)
	}
	if ids := instanceIDs(t, c); len(ids) != 2 {
		t.Errorf("a second token left %d instances %v; want 2, one per token", len(ids), ids)
	}
}

// TestTier0_SubstrateIgnoresRunInstancesClientToken is why ec2ClientTokens
// exists: Substrate, reached directly, launches again for a repeated token.
// When it stops doing so, Substrate models the token and the shim can go.
func TestTier0_SubstrateIgnoresRunInstancesClientToken(t *testing.T) {
	c := testutil.SubstrateServer(t).EC2Client()
	ctx := context.Background()
	ami := testutil.RegisterTestAMI(t, c)
	for range 2 {
		if _, err := c.RunInstances(ctx, runInstancesInput(ami, "c5.large", "spawn-1667-raw")); err != nil {
			t.Fatalf("RunInstances: %v", err)
		}
	}
	if ids := instanceIDs(t, c); len(ids) < 2 {
		t.Fatalf("Substrate left %d instance %v for one ClientToken sent twice. It now honours the token "+
			"the way EC2 does, so ec2ClientTokens (tier0_client_token.go) is redundant: remove it and this test", len(ids), ids)
	}
}

// resetFirstRunInstances lets the first RunInstances it sees reach the
// emulator, and then resets the connection instead of answering it: the
// instance exists and the caller never hears so. That is #1667's failure,
// made to happen every time.
type resetFirstRunInstances struct {
	next http.Handler

	mu     sync.Mutex
	tokens []string // the ClientToken of every RunInstances, in arrival order
	err    error    // why the reset could not be done, if it could not
}

func (f *resetFirstRunInstances) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, _, ok := runInstancesClientToken(r)
	if !ok {
		f.next.ServeHTTP(w, r)
		return
	}
	f.mu.Lock()
	f.tokens = append(f.tokens, token)
	first := len(f.tokens) == 1
	f.mu.Unlock()
	if !first {
		f.next.ServeHTTP(w, r)
		return
	}

	f.next.ServeHTTP(httptest.NewRecorder(), r) // it launches; the answer is dropped
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		f.mu.Lock()
		f.err = err
		f.mu.Unlock()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetLinger(0) // a reset, not an orderly close
	}
	_ = conn.Close()
}

func (f *resetFirstRunInstances) seen() ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tokens...), f.err
}

// TestTier0_SweepLaunchRetriedAfterALostResponseIsOneInstance drives the real
// binary through a lost RunInstances response. The SDK must retry it with the
// same ClientToken, which is what lets EC2 return the instance it launched
// rather than launch another; and the sweep must end with one instance per
// row. Before ec2ClientTokens the retry left three.
func TestTier0_SweepLaunchRetriedAfterALostResponseIsOneInstance(t *testing.T) {
	reset := &resetFirstRunInstances{}
	env := startSpawnSubstrateBehind(t, func(next http.Handler) http.Handler {
		reset.next = next
		return reset
	})
	file := writeSweepFile(t, `defaults:
  on_complete: terminate
  ttl: 1h
params:
  - instance_type: c5.large
  - instance_type: c5.xlarge
`)
	env.launchForegroundSweep(file)

	tokens, err := reset.seen()
	if err != nil {
		t.Fatalf("could not reset the first RunInstances: %v", err)
	}
	if len(tokens) == 0 {
		t.Fatal("no RunInstances reached the emulator, so nothing was reset and this test exercised nothing")
	}
	// Two rows, so two tokens, and the lost launch sent at least twice. Not
	// exactly three requests: the race that #1667 was can cut off another
	// response in the same run, and its retry repeats a token too.
	uses := map[string]int{}
	for _, tok := range tokens {
		uses[tok]++
	}
	if len(tokens) < 3 || len(uses) != 2 || uses[tokens[0]] < 2 {
		t.Fatalf("RunInstances tokens %v: want one ClientToken per row, and the retry of the lost launch "+
			"repeating its token %q. A retry with a new token is a second launch on EC2 too, and the "+
			"first instance leaks", tokens, tokens[0])
	}

	byType := env.tagsByInstanceType() // fails on two instances of one type
	if len(byType) != 2 {
		t.Fatalf("expected 2 instances (one per row), got %d: %v", len(byType), byType)
	}
}
