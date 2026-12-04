package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/spore-host/spawn/pkg/aws"
)

// #1699: the text report ends with exactly one summary line, the verdict,
// and -o json mirrors it (ready_to_launch, verdict, blockers[]).
func TestVerdict(t *testing.T) {
	boundaryMissing := fmt.Errorf("%w: arn:aws:iam::1:policy/spore-host/spawn-instance-boundary does not exist", ErrBoundaryMissing)
	bpaBlocked := fmt.Errorf("%w: block-ingress in us-east-1 blocks a launch with a public IP", ErrBlocksDefaultLaunch)
	lifecycleMissing := fmt.Errorf("%w: the user lifecycle policy does not exist", ErrSetupMissing)
	cases := []struct {
		name     string
		p        mockProber
		verdict  string
		blockers []string
	}{
		{name: "everything passes", p: mockProber{acct: "1"}, verdict: VerdictReady},
		{name: "only the boundary is missing", p: mockProber{acct: "1", boundaryErr: boundaryMissing}, verdict: VerdictSetupMissing,
			blockers: []string{"permissions boundary"}},
		{name: "the tester's account: no setup-account, BPA block-ingress",
			p:       mockProber{acct: "1", boundaryErr: boundaryMissing, bpaDetail: "block-ingress in us-east-1", bpaErr: bpaBlocked},
			verdict: "Not ready: the spawn permissions boundary is missing (permissions boundary)", blockers: []string{"permissions boundary", "VPC Block Public Access"}},
		{name: "a core permission fails", p: mockProber{acct: "1", ec2LaunchErr: errors.New("UnauthorizedOperation")},
			verdict: "Not ready: grant ec2:RunInstances (see the IAM baseline) (EC2 launch permission)", blockers: []string{"EC2 launch permission"}},
		{name: "the lifecycle policy is missing: launches still work", p: mockProber{acct: "1", lifecycleErr: lifecycleMissing}, verdict: VerdictReady},
		{name: "a boundary that cannot be read", p: mockProber{acct: "1", boundaryErr: errors.New("could not read it")}, verdict: VerdictReady},
	}
	for _, c := range cases {
		r := Run(context.Background(), c.p)
		if got := r.Verdict(); got != c.verdict {
			t.Errorf("%s: verdict = %q, want %q", c.name, got, c.verdict)
		}
		var text bytes.Buffer
		RenderText(&text, r)
		lines := strings.Split(strings.TrimRight(text.String(), "\n"), "\n")
		if last := lines[len(lines)-1]; last != c.verdict {
			t.Errorf("%s: last line = %q, want the verdict", c.name, last)
		}
		n := 0
		for _, l := range lines {
			if l == VerdictReady || l == VerdictSetupMissing || strings.HasPrefix(l, "Not ready") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s: %d summary lines, want exactly one:\n%s", c.name, n, text.String())
		}
		var js bytes.Buffer
		if err := RenderJSON(&js, r); err != nil {
			t.Fatal(err)
		}
		var out struct {
			ReadyToLaunch bool      `json:"ready_to_launch"`
			Verdict       string    `json:"verdict"`
			Blockers      []Blocker `json:"blockers"`
		}
		if err := json.Unmarshal(js.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, b := range out.Blockers {
			names = append(names, b.Check)
		}
		if out.Verdict != c.verdict || out.ReadyToLaunch != (len(c.blockers) == 0) || strings.Join(names, ",") != strings.Join(c.blockers, ",") ||
			out.Blockers == nil {
			t.Errorf("%s: JSON verdict=%q ready=%v blockers=%v, want %q, %v, %v", c.name, out.Verdict, out.ReadyToLaunch, out.Blockers,
				c.verdict, len(c.blockers) == 0, c.blockers)
		}
	}
}

// The setup-account checks are marked as such, and only the boundary's
// absence blocks a launch: the lifecycle policy never does (#1676).
func TestSetupAccountChecks(t *testing.T) {
	r := Run(context.Background(), mockProber{acct: "1",
		boundaryErr:  fmt.Errorf("%w: missing", ErrBoundaryMissing),
		lifecycleErr: fmt.Errorf("%w: missing", ErrSetupMissing)})
	b, l := find(r, "permissions boundary"), find(r, "user lifecycle policy")
	if b == nil || b.Status != Warn || !b.SetupAccount || !b.BlocksDefaultLaunch {
		t.Errorf("boundary check = %+v, want a setup-account Warn that blocks", b)
	}
	if l == nil || l.Status != Warn || !l.SetupAccount || l.BlocksDefaultLaunch {
		t.Errorf("lifecycle check = %+v, want a setup-account Warn that does not block", l)
	}
	if !r.OK() {
		t.Error("a setup-account Warn failed the report's exit code")
	}
	stale := Run(context.Background(), mockProber{acct: "1", boundaryErr: fmt.Errorf("%w: schema v0", ErrSetupMissing)})
	if c := find(stale, "permissions boundary"); c == nil || c.BlocksDefaultLaunch || !c.SetupAccount || stale.Verdict() != VerdictReady {
		t.Errorf("a stale boundary: %+v, verdict %q; want a setup-account Warn that does not block", c, stale.Verdict())
	}
}

func TestBoundaryVerdict(t *testing.T) {
	arn := "arn:aws:iam::1:policy/spore-host/spawn-instance-boundary"
	if _, err := boundaryVerdict(aws.BoundaryStatus{ARN: arn, Want: 1}, nil); !errors.Is(err, ErrBoundaryMissing) ||
		!strings.Contains(err.Error(), "spawn setup-account") || !strings.Contains(err.Error(), arn) {
		t.Errorf("missing: %v", err)
	}
	if d, err := boundaryVerdict(aws.BoundaryStatus{ARN: arn, Exists: true, Schema: 0, Want: 1}, nil); !errors.Is(err, ErrSetupMissing) ||
		errors.Is(err, ErrBoundaryMissing) || d != "schema v0" {
		t.Errorf("stale: %q, %v", d, err)
	}
	if d, err := boundaryVerdict(aws.BoundaryStatus{ARN: arn, Exists: true, Schema: 1, Want: 1}, nil); err != nil || !strings.Contains(d, "current") {
		t.Errorf("current: %q, %v", d, err)
	}
	if _, err := boundaryVerdict(aws.BoundaryStatus{}, errors.New("AccessDenied")); err == nil || errors.Is(err, ErrSetupMissing) {
		t.Errorf("unreadable: %v, want a plain warning", err)
	}
}

func TestLifecyclePolicyVerdict(t *testing.T) {
	arn := "arn:aws:iam::1:policy/spore-host/spawn-user-lifecycle"
	yes, no := true, false
	if _, err := lifecyclePolicyVerdict(aws.LifecyclePolicyStatus{ARN: arn}, nil); !errors.Is(err, ErrSetupMissing) || !strings.Contains(err.Error(), "Launches still work") {
		t.Errorf("missing: %v", err)
	}
	if _, err := lifecyclePolicyVerdict(aws.LifecyclePolicyStatus{ARN: arn, Exists: true, Principal: "role dev", Attached: &no}, nil); !errors.Is(err, ErrSetupMissing) ||
		!strings.Contains(err.Error(), "not attached to role dev") {
		t.Errorf("unattached: %v", err)
	}
	if d, err := lifecyclePolicyVerdict(aws.LifecyclePolicyStatus{ARN: arn, Exists: true, Principal: "role dev", Attached: &yes}, nil); err != nil || !strings.Contains(d, "attached to role dev") {
		t.Errorf("attached: %q, %v", d, err)
	}
	if d, err := lifecyclePolicyVerdict(aws.LifecyclePolicyStatus{ARN: arn, Exists: true, Unknown: "AccessDenied"}, nil); err != nil || !strings.Contains(d, "could not tell") {
		t.Errorf("unknown attachment: %q, %v", d, err)
	}
}
