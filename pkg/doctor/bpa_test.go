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

// #1691: VPC Block Public Access that blocks the default launch is a Warn
// (a launch into an excluded subnet, or with --no-public-ip behind a NAT
// gateway or endpoints, still works), but the report must not say "Ready to
// launch", in text or JSON.
func TestBlockPublicAccessBlockingTheDefaultLaunchIsNotReady(t *testing.T) {
	r := Run(context.Background(), mockProber{acct: "1", bpaDetail: "block-ingress in us-east-1",
		bpaErr: fmt.Errorf("%w: block-ingress in us-east-1 blocks a launch with a public IP into vpc-abc", ErrBlocksDefaultLaunch)})
	c := find(r, "VPC Block Public Access")
	if c == nil || c.Status != Warn || !c.BlocksDefaultLaunch || c.Detail != "block-ingress in us-east-1" ||
		!strings.Contains(c.Fix, "vpc-abc") {
		t.Fatalf("check = %+v, want a Warn that blocks the default launch, naming the VPC", c)
	}
	if !r.OK() {
		t.Error("a Warn failed the report: spawn doctor would exit 1 for an account where an excluded subnet launches")
	}
	if got := r.DefaultLaunchBlockedBy(); len(got) != 1 || got[0] != "VPC Block Public Access" {
		t.Errorf("DefaultLaunchBlockedBy = %v", got)
	}
	var text bytes.Buffer
	RenderText(&text, r)
	if strings.Contains(text.String(), "Ready to launch") {
		t.Errorf("the report says Ready to launch while BPA blocks the default launch:\n%s", text.String())
	}
	if !strings.HasSuffix(strings.TrimSpace(text.String()), "Not ready: VPC Block Public Access (block-ingress in us-east-1) blocks a launch with a public IP in the default VPC (VPC Block Public Access)") {
		t.Errorf("the report does not say what blocks the default launch:\n%s", text.String())
	}
	var js bytes.Buffer
	if err := RenderJSON(&js, r); err != nil {
		t.Fatal(err)
	}
	var out struct {
		OK            bool `json:"ok"`
		ReadyToLaunch bool `json:"ready_to_launch"`
		Checks        []struct {
			Name                string `json:"name"`
			BlocksDefaultLaunch bool   `json:"blocks_default_launch"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(js.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || out.ReadyToLaunch {
		t.Errorf("JSON ok=%v ready_to_launch=%v, want true and false", out.OK, out.ReadyToLaunch)
	}
	marked := false
	for _, c := range out.Checks {
		marked = marked || (c.Name == "VPC Block Public Access" && c.BlocksDefaultLaunch)
	}
	if !marked {
		t.Error("the JSON check does not carry blocks_default_launch")
	}
}

// A read spawn could not make is unknown: a Warn that does not block, and the
// report can still say it is ready. BPA off, or excluded, passes.
func TestBlockPublicAccessUnknownOrOpen(t *testing.T) {
	r := Run(context.Background(), mockProber{acct: "1", bpaErr: errors.New("could not read it (UnauthorizedOperation)")})
	if c := find(r, "VPC Block Public Access"); c == nil || c.Status != Warn || c.BlocksDefaultLaunch {
		t.Errorf("a failed read: %+v, want a Warn that blocks nothing", c)
	}
	var text bytes.Buffer
	RenderText(&text, r)
	if !strings.Contains(text.String(), "Ready to launch") {
		t.Errorf("an unknown BPA read kept the report from being ready:\n%s", text.String())
	}
	if c := find(Run(context.Background(), mockProber{acct: "1"}), "VPC Block Public Access"); c == nil || c.Status != Pass {
		t.Errorf("BPA off: %+v, want Pass", c)
	}
}

// What the real probe makes of each verdict.
func TestBPAVerdict(t *testing.T) {
	// As the CLI, which doctor is part of, sets it at startup.
	prev := aws.BlockPublicAccessOverride
	aws.BlockPublicAccessOverride = "--allow-block-public-access"
	t.Cleanup(func() { aws.BlockPublicAccessOverride = prev })
	bpa := aws.BlockPublicAccess{Region: "us-east-1", Mode: aws.BPAModeBlockIngress, ExclusionsAllowed: "allowed"}
	target := aws.BPATarget{Region: "us-east-1", VPCID: "vpc-def", Subnets: []string{"subnet-a"}}

	// Blocked is the untouched default VPC: the one case spawn refuses.
	blocked := aws.BPACheck{BPA: bpa, Target: target, Blocked: true}
	detail, err := bpaVerdict(blocked, nil)
	if !errors.Is(err, ErrBlocksDefaultLaunch) || detail != "block-ingress in us-east-1" {
		t.Fatalf("blocked: %q, %v", detail, err)
	}
	for _, want := range []string{"vpc-def", "--vpc-id vpc-def --internet-gateway-exclusion-mode allow-bidirectional", "weakens the control",
		"--no-public-ip", aws.BlockPublicAccessDocURL} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("blocked fix does not say %q: %v", want, err)
		}
	}

	if _, err := bpaVerdict(aws.BPACheck{}, errors.New("UnauthorizedOperation")); err == nil || errors.Is(err, ErrBlocksDefaultLaunch) ||
		!strings.Contains(err.Error(), "ec2:DescribeVpcBlockPublicAccessOptions") {
		t.Errorf("a failed read: %v, want a non-blocking warning naming the action", err)
	}
	unknown := aws.BPACheck{BPA: aws.BlockPublicAccess{Region: "us-east-1", Mode: "block-everything"}, Target: target,
		Unknown: `its mode is "block-everything", which spawn does not know the effect of`}
	if _, err := bpaVerdict(unknown, nil); err == nil || errors.Is(err, ErrBlocksDefaultLaunch) {
		t.Errorf("an unknown mode: %v, want a non-blocking warning", err)
	}
	// #1691 fourth review: a default VPC that is not as AWS creates it (a
	// VPC endpoint here) is a warning that does not block.
	likely := aws.BPACheck{BPA: bpa, Target: target, Likely: true, Unknown: "vpc-def has VPC endpoints (vpce-1)"}
	if _, err := bpaVerdict(likely, nil); err == nil || errors.Is(err, ErrBlocksDefaultLaunch) || !strings.Contains(err.Error(), "cannot be sure") {
		t.Errorf("not the untouched default VPC: %v, want a non-blocking warning", err)
	}
	noDefault := aws.BPACheck{BPA: bpa, Target: aws.BPATarget{Region: "us-east-1", NoDefaultVPC: true}}
	if _, err := bpaVerdict(noDefault, nil); err == nil || errors.Is(err, ErrBlocksDefaultLaunch) || !strings.Contains(err.Error(), "no default VPC") {
		t.Errorf("BPA on, no default VPC: %v", err)
	}
	noSubnet := aws.BPACheck{BPA: bpa, Target: aws.BPATarget{Region: "us-east-1", VPCID: "vpc-def", NoDefaultSubnet: true}}
	if _, err := bpaVerdict(noSubnet, nil); err == nil || errors.Is(err, ErrBlocksDefaultLaunch) || !strings.Contains(err.Error(), "no default subnet in the default VPC vpc-def") {
		t.Errorf("BPA on, no default subnet: %v, want a warning that does not blame BPA for the missing subnet", err)
	}
	if detail, err := bpaVerdict(aws.BPACheck{BPA: aws.BlockPublicAccess{Region: "us-east-1", Mode: aws.BPAModeOff}, Target: target}, nil); err != nil || detail != "off in us-east-1" {
		t.Errorf("off: %q, %v", detail, err)
	}
}
