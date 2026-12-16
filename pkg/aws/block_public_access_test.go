package aws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// --- VPC Block Public Access (#1691) ---

const bpaRegion = "us-west-2"

func bpaWith(mode string, ex ...BPAExclusion) BlockPublicAccess {
	return BlockPublicAccess{Region: bpaRegion, Mode: mode, State: "update-complete", ExclusionsAllowed: "allowed", ManagedBy: "account", Exclusions: ex}
}

func vpcExclusion(mode, vpc string) BPAExclusion {
	return BPAExclusion{ID: "exclusion-" + vpc, Mode: mode, State: "create-complete", VPCID: vpc,
		ResourceARN: "arn:aws:ec2:us-west-2:123456789012:vpc/" + vpc}
}

func subnetExclusion(mode, subnet string) BPAExclusion {
	return BPAExclusion{ID: "exclusion-" + subnet, Mode: mode, State: "create-complete", SubnetID: subnet,
		ResourceARN: "arn:aws:ec2:us-west-2:123456789012:subnet/" + subnet}
}

// TestBPACoverageRules is the issue's table: each BPA mode, against no
// exclusion and each exclusion mode on the VPC or on the subnet, for the two
// paths a launch's traffic takes to the internet. The expectations are the
// AWS documentation's, not the code's (CLAUDE.md, rule 5):
//
//   - a public IP through the internet gateway (the default launch, a NAT
//     instance, the egress proxy): blocked by block-ingress, which drops the
//     replies (Advanced example, scenario 3), and by block-bidirectional
//     (scenario 2); opened only by allow-bidirectional (scenario 4).
//     allow-egress is ignored under block-ingress (scenario 5), and under
//     block-bidirectional lets out only NAT gateways and egress-only internet
//     gateways (scenario 6, and the AWS networking blog post);
//   - a NAT gateway: let through by block-ingress ("Only traffic to and from
//     NAT gateways and egress-only internet gateways is allowed", scenario 3),
//     blocked by block-bidirectional (scenario 2) unless its subnet or VPC has
//     an exclusion, of either mode ("This only applies when VPC BPA is set to
//     Bidirectional").
func TestBPACoverageRules(t *testing.T) {
	type want struct{ igw, nat bool }
	cases := []struct {
		mode, exclusion string // exclusion "" = none
		want            want
	}{
		{BPAModeOff, "", want{true, true}},
		{BPAModeOff, BPAExclusionAllowEgress, want{true, true}},
		{BPAModeOff, BPAExclusionAllowBidirectional, want{true, true}},
		{BPAModeBlockIngress, "", want{false, true}},
		{BPAModeBlockIngress, BPAExclusionAllowEgress, want{false, true}},
		{BPAModeBlockIngress, BPAExclusionAllowBidirectional, want{true, true}},
		{BPAModeBlockBidirectional, "", want{false, false}},
		{BPAModeBlockBidirectional, BPAExclusionAllowEgress, want{false, true}},
		{BPAModeBlockBidirectional, BPAExclusionAllowBidirectional, want{true, true}},
	}
	for _, c := range cases {
		for _, scope := range []string{"vpc", "subnet"} {
			var ex []BPAExclusion
			if c.exclusion != "" {
				if scope == "vpc" {
					ex = append(ex, vpcExclusion(c.exclusion, "vpc-1"))
				} else {
					ex = append(ex, subnetExclusion(c.exclusion, "subnet-1"))
				}
			}
			b := bpaWith(c.mode, ex...)
			name := fmt.Sprintf("%s/%s exclusion on the %s", c.mode, orNoneString(c.exclusion), scope)
			if got := b.internetGatewayOpen("vpc-1", "subnet-1"); got != c.want.igw {
				t.Errorf("%s: a public IP through the internet gateway open = %v, want %v", name, got, c.want.igw)
			}
			if got := b.natGatewayOpen("vpc-1", "subnet-1"); got != c.want.nat {
				t.Errorf("%s: a NAT gateway open = %v, want %v", name, got, c.want.nat)
			}
			// An exclusion on another VPC or subnet covers nothing here.
			other := b.internetGatewayOpen("vpc-2", "subnet-2")
			if wantOther := c.mode == BPAModeOff; other != wantOther {
				t.Errorf("%s: another VPC's subnet open = %v, want %v", name, other, wantOther)
			}
		}
	}
}

func orNoneString(s string) string {
	if s == "" {
		return "no"
	}
	return s
}

// An exclusion is in effect only once it is complete, and not at all where a
// declarative policy disallows exclusions.
func TestBPAExclusionInEffect(t *testing.T) {
	for state, want := range map[string]bool{
		"create-complete": true, "update-complete": true,
		"create-in-progress": false, "update-in-progress": false, "create-failed": false, "update-failed": false,
		"delete-in-progress": false, "delete-complete": false, "disable-in-progress": false, "disable-complete": false,
	} {
		e := subnetExclusion(BPAExclusionAllowBidirectional, "subnet-1")
		e.State = state
		if got := bpaWith(BPAModeBlockIngress, e).internetGatewayOpen("vpc-1", "subnet-1"); got != want {
			t.Errorf("an allow-bidirectional exclusion in state %s: open = %v, want %v", state, got, want)
		}
	}
	b := bpaWith(BPAModeBlockIngress, vpcExclusion(BPAExclusionAllowBidirectional, "vpc-1"))
	b.ExclusionsAllowed = "not-allowed"
	if b.internetGatewayOpen("vpc-1", "subnet-1") {
		t.Error("an exclusion counted while exclusions are not-allowed")
	}
	// A mode spawn does not know is on, and opens nothing it can vouch for.
	if u := bpaWith("block-everything"); !u.On() || u.internetGatewayOpen("vpc-1", "subnet-1") {
		t.Error("an unknown mode counted as off")
	}
}

// --- the verdict on a launch with a public IP ---

func pinnedTarget() BPATarget {
	return BPATarget{Region: bpaRegion, VPCID: "vpc-1", Subnets: []string{"subnet-1"}, Pinned: true}
}

func defaultTarget(subnets ...string) BPATarget {
	return BPATarget{Region: bpaRegion, VPCID: "vpc-def", Subnets: subnets}
}

// The tester's case: block-ingress, no exclusion, the default launch. It is
// refused, and the refusal names the VPC and subnets, the mode, the exact
// exclusion commands, what an exclusion costs, the other ways out, the
// proxy caveat, the escape hatch and spawn's docs.
func TestExclusionVerdictBlockIngressWithNoExclusion(t *testing.T) {
	c := exclusionVerdict(bpaWith(BPAModeBlockIngress), defaultTarget("subnet-a", "subnet-b"), BPARemedies{})
	if !c.Blocked || c.Unknown != "" {
		t.Fatalf("verdict = %+v, want blocked", c)
	}
	msg := ErrBlockPublicAccess.Error() + c.Explain()
	for _, want := range []string{
		"vpc-def", "subnet-a, subnet-b", "VPC Block Public Access (BPA) is an account setting", "In us-west-2 it is block-ingress",
		"retire at boot", "S3", "EC2",
		"aws ec2 create-vpc-block-public-access-exclusion --region us-west-2 --subnet-id subnet-a --internet-gateway-exclusion-mode allow-bidirectional\n",
		"(then launch into it: LaunchConfig.SubnetID subnet-a)",
		"aws ec2 create-vpc-block-public-access-exclusion --region us-west-2 --vpc-id vpc-def --internet-gateway-exclusion-mode allow-bidirectional",
		"weakens the control the account owner chose", "allow-egress is not enough",
		"NAT gateway", "LaunchConfig.NoPublicIP and LaunchConfig.SubnetID", "VPC endpoints",
		"does not avoid BPA on its own", "works only where an allow-bidirectional exclusion covers its public subnet or the VPC",
		"Set LaunchConfig.AllowBlockPublicAccess to launch anyway", BlockPublicAccessDocURL,
		// What the shutdown it retires with does, in each case (#1695).
		"so it shuts down. When its lifecycle ends in terminate",
		"spawn launches it to terminate on a shutdown, so that ends it",
		"when its lifecycle stops or hibernates", "the shutdown stops it, and its volumes bill until it is terminated",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal does not say %q:\n%s", want, msg)
		}
	}
}

func TestExclusionVerdict(t *testing.T) {
	pending := subnetExclusion(BPAExclusionAllowBidirectional, "subnet-1")
	pending.State = "create-in-progress"
	notAllowed := bpaWith(BPAModeBlockIngress, subnetExclusion(BPAExclusionAllowBidirectional, "subnet-1"))
	notAllowed.ExclusionsAllowed = "not-allowed"
	unreadVPC := pinnedTarget()
	unreadVPC.VPCID, unreadVPC.Unread = "", "the VPC of subnet subnet-1 (ec2:DescribeSubnets: denied)"
	unlisted := BPATarget{Region: bpaRegion, VPCID: "vpc-def", Unread: "the default subnets of vpc-def (denied)"}

	cases := []struct {
		name    string
		bpa     BlockPublicAccess
		target  BPATarget
		blocked bool
		unknown bool
		open    []string
		explain []string // what the refusal must also say
	}{
		{name: "off", bpa: bpaWith(BPAModeOff), target: pinnedTarget()},
		{name: "block-ingress, the subnet excluded", bpa: bpaWith(BPAModeBlockIngress, subnetExclusion(BPAExclusionAllowBidirectional, "subnet-1")), target: pinnedTarget()},
		{name: "block-bidirectional, the VPC excluded", bpa: bpaWith(BPAModeBlockBidirectional, vpcExclusion(BPAExclusionAllowBidirectional, "vpc-1")), target: pinnedTarget()},
		{name: "block-ingress, pinned, no exclusion", bpa: bpaWith(BPAModeBlockIngress), target: pinnedTarget(), blocked: true,
			explain: []string{"subnet subnet-1 in vpc-1", "--subnet-id subnet-1 --internet-gateway-exclusion-mode allow-bidirectional\n"}},
		{name: "block-ingress, allow-egress on the subnet", bpa: bpaWith(BPAModeBlockIngress, subnetExclusion(BPAExclusionAllowEgress, "subnet-1")), target: pinnedTarget(), blocked: true,
			explain: []string{"exclusion-subnet-1 on subnet subnet-1 is allow-egress, which does not open a public IP's traffic"}},
		{name: "block-bidirectional, allow-egress on the VPC", bpa: bpaWith(BPAModeBlockBidirectional, vpcExclusion(BPAExclusionAllowEgress, "vpc-1")), target: pinnedTarget(), blocked: true,
			explain: []string{"allow-egress, which does not open", "NAT gateway's subnet has an exclusion",
				"--subnet-id <nat-gateway-subnet-id> --internet-gateway-exclusion-mode allow-egress"}},
		{name: "an exclusion still being created", bpa: bpaWith(BPAModeBlockIngress, pending), target: pinnedTarget(), blocked: true,
			explain: []string{"create-in-progress, not yet in effect"}},
		{name: "exclusions not allowed", bpa: notAllowed, target: pinnedTarget(), blocked: true,
			explain: []string{"exclusions not allowed", "declarative policy"}},
		{name: "default VPC, one of its subnets excluded", bpa: bpaWith(BPAModeBlockIngress, subnetExclusion(BPAExclusionAllowBidirectional, "subnet-b")),
			// #1691 third review: EC2 may pick the open subnet, so not
			// certain: unknown, naming it.
			target: defaultTarget("subnet-a", "subnet-b", "subnet-c"), unknown: true, open: []string{"subnet-b"}},
		{name: "default VPC, every default subnet excluded", bpa: bpaWith(BPAModeBlockIngress, subnetExclusion(BPAExclusionAllowBidirectional, "subnet-a"), subnetExclusion(BPAExclusionAllowBidirectional, "subnet-b")),
			target: defaultTarget("subnet-a", "subnet-b")},
		{name: "the subnet's VPC unread, a VPC exclusion somewhere", bpa: bpaWith(BPAModeBlockIngress, vpcExclusion(BPAExclusionAllowBidirectional, "vpc-9")), target: unreadVPC, unknown: true},
		{name: "the subnet's VPC unread, no VPC exclusion", bpa: bpaWith(BPAModeBlockIngress), target: unreadVPC, blocked: true},
		{name: "default subnets unlisted, a subnet exclusion somewhere", bpa: bpaWith(BPAModeBlockIngress, subnetExclusion(BPAExclusionAllowBidirectional, "subnet-9")), target: unlisted, unknown: true},
		{name: "default subnets unlisted, the VPC excluded", bpa: bpaWith(BPAModeBlockIngress, vpcExclusion(BPAExclusionAllowBidirectional, "vpc-def")), target: unlisted},
		{name: "default subnets unlisted, no exclusion", bpa: bpaWith(BPAModeBlockIngress), target: unlisted, blocked: true},
		{name: "a mode spawn does not know", bpa: bpaWith("block-everything"), target: pinnedTarget(), unknown: true},
		{name: "no default VPC", bpa: bpaWith(BPAModeBlockIngress), target: BPATarget{Region: bpaRegion, NoDefaultVPC: true}},
	}
	for _, c := range cases {
		got := exclusionVerdict(c.bpa, c.target, BPARemedies{})
		if got.Blocked != c.blocked || (got.Unknown != "") != c.unknown {
			t.Errorf("%s: blocked=%v unknown=%q, want blocked=%v unknown=%v", c.name, got.Blocked, got.Unknown, c.blocked, c.unknown)
			continue
		}
		if strings.Join(got.Open, ",") != strings.Join(c.open, ",") {
			t.Errorf("%s: open = %v, want %v", c.name, got.Open, c.open)
		}
		if !c.blocked && !c.unknown && c.bpa.On() && !c.target.NoDefaultVPC && got.By == nil {
			t.Errorf("%s: passed with BPA on and no exclusion named", c.name)
		}
		for _, want := range c.explain {
			if msg := got.Explain(); !strings.Contains(msg, want) {
				t.Errorf("%s: refusal does not say %q:\n%s", c.name, want, msg)
			}
		}
	}
}

// The one-line verdict doctor prints names the mode, the VPC and the command.
func TestBPACheckSummary(t *testing.T) {
	blocked := exclusionVerdict(bpaWith(BPAModeBlockIngress), defaultTarget("subnet-a"), BPARemedies{})
	s := blocked.Summary()
	for _, want := range []string{"block-ingress in us-west-2", "vpc-def", "retires at boot",
		"--vpc-id vpc-def --internet-gateway-exclusion-mode allow-bidirectional", "weakens the control", "LaunchConfig.NoPublicIP",
		"does not avoid BPA on its own", BlockPublicAccessDocURL} {
		if !strings.Contains(s, want) {
			t.Errorf("summary does not say %q: %s", want, s)
		}
	}
	if strings.Contains(s, "\n") {
		t.Errorf("summary is not one line: %q", s)
	}
	open := exclusionVerdict(bpaWith(BPAModeBlockIngress, vpcExclusion(BPAExclusionAllowBidirectional, "vpc-def")), defaultTarget("subnet-a"), BPARemedies{})
	if got := open.Summary(); !strings.Contains(got, "VPC vpc-def is excluded (allow-bidirectional, exclusion-vpc-def)") {
		t.Errorf("summary of an excluded VPC = %q", got)
	}
	if got := exclusionVerdict(bpaWith(BPAModeOff), defaultTarget("subnet-a"), BPARemedies{}).Summary(); got != "off in us-west-2" {
		t.Errorf("summary with BPA off = %q", got)
	}
}

// --- the reads ---

// fakeBPA answers the BPA reads and the target's DescribeSubnets/DescribeVpcs,
// recording what was asked.
type fakeBPA struct {
	options  *types.VpcBlockPublicAccessOptions
	optErr   error
	pages    [][]types.VpcBlockPublicAccessExclusion
	exclErr  error
	loopPage bool // answer every page with the same token

	exclusionInputs []*ec2.DescribeVpcBlockPublicAccessExclusionsInput
	subnetInputs    []*ec2.DescribeSubnetsInput
	vpcInputs       []*ec2.DescribeVpcsInput
	subnets         []types.Subnet
	subnetErr       error
	vpcs            []types.Vpc
	vpcErr          error
}

func (f *fakeBPA) DescribeVpcBlockPublicAccessOptions(context.Context, *ec2.DescribeVpcBlockPublicAccessOptionsInput, ...func(*ec2.Options)) (*ec2.DescribeVpcBlockPublicAccessOptionsOutput, error) {
	return &ec2.DescribeVpcBlockPublicAccessOptionsOutput{VpcBlockPublicAccessOptions: f.options}, f.optErr
}

func (f *fakeBPA) DescribeVpcBlockPublicAccessExclusions(_ context.Context, in *ec2.DescribeVpcBlockPublicAccessExclusionsInput, _ ...func(*ec2.Options)) (*ec2.DescribeVpcBlockPublicAccessExclusionsOutput, error) {
	f.exclusionInputs = append(f.exclusionInputs, in)
	if f.exclErr != nil {
		return nil, f.exclErr
	}
	if f.loopPage {
		return &ec2.DescribeVpcBlockPublicAccessExclusionsOutput{NextToken: aws.String("again")}, nil
	}
	i := len(f.exclusionInputs) - 1
	out := &ec2.DescribeVpcBlockPublicAccessExclusionsOutput{}
	if i < len(f.pages) {
		out.VpcBlockPublicAccessExclusions = f.pages[i]
	}
	if i+1 < len(f.pages) {
		out.NextToken = aws.String(fmt.Sprintf("page-%d", i+1))
	}
	return out, nil
}

func (f *fakeBPA) DescribeSubnets(_ context.Context, in *ec2.DescribeSubnetsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error) {
	f.subnetInputs = append(f.subnetInputs, in)
	return &ec2.DescribeSubnetsOutput{Subnets: f.subnets}, f.subnetErr
}

func (f *fakeBPA) DescribeVpcs(_ context.Context, in *ec2.DescribeVpcsInput, _ ...func(*ec2.Options)) (*ec2.DescribeVpcsOutput, error) {
	f.vpcInputs = append(f.vpcInputs, in)
	return &ec2.DescribeVpcsOutput{Vpcs: f.vpcs}, f.vpcErr
}

func options(mode types.InternetGatewayBlockMode) *types.VpcBlockPublicAccessOptions {
	return &types.VpcBlockPublicAccessOptions{InternetGatewayBlockMode: mode, State: types.VpcBlockPublicAccessStateUpdateComplete,
		ExclusionsAllowed: types.VpcBlockPublicAccessExclusionsAllowedAllowed, ManagedBy: types.ManagedByAccount}
}

func wireExclusion(id, arn string, mode types.InternetGatewayExclusionMode) types.VpcBlockPublicAccessExclusion {
	return types.VpcBlockPublicAccessExclusion{ExclusionId: aws.String(id), ResourceArn: aws.String(arn),
		InternetGatewayExclusionMode: mode, State: types.VpcBlockPublicAccessExclusionStateCreateComplete}
}

// The exclusions call requires MaxResults or ExclusionIds (MissingParameter
// otherwise, per the issue), so every page asks with MaxResults, and the read
// follows NextToken to the end. Each ARN's VPC or subnet is read off it.
func TestDescribeBlockPublicAccessPaginatesTheExclusions(t *testing.T) {
	f := &fakeBPA{options: options(types.InternetGatewayBlockModeBlockIngress), pages: [][]types.VpcBlockPublicAccessExclusion{
		{wireExclusion("exclusion-2", "arn:aws:ec2:us-west-2:123456789012:subnet/subnet-1", types.InternetGatewayExclusionModeAllowBidirectional)},
		{wireExclusion("exclusion-1", "arn:aws-us-gov:ec2:us-gov-west-1:123456789012:vpc/vpc-1", types.InternetGatewayExclusionModeAllowEgress)},
	}}
	b, err := describeBlockPublicAccess(context.Background(), f, bpaRegion)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.exclusionInputs) != 2 {
		t.Fatalf("%d exclusion pages read, want 2", len(f.exclusionInputs))
	}
	for i, in := range f.exclusionInputs {
		if aws.ToInt32(in.MaxResults) < 5 || aws.ToInt32(in.MaxResults) > 1000 {
			t.Errorf("page %d asked with MaxResults %v, want 5..1000", i, in.MaxResults)
		}
	}
	if aws.ToString(f.exclusionInputs[0].NextToken) != "" || aws.ToString(f.exclusionInputs[1].NextToken) != "page-1" {
		t.Errorf("page tokens = %v, %v", f.exclusionInputs[0].NextToken, f.exclusionInputs[1].NextToken)
	}
	if b.Mode != BPAModeBlockIngress || b.ExclusionsAllowed != "allowed" || b.ManagedBy != "account" || b.State != "update-complete" {
		t.Errorf("options = %+v", b)
	}
	if len(b.Exclusions) != 2 || b.Exclusions[0].VPCID != "vpc-1" || b.Exclusions[0].Mode != BPAExclusionAllowEgress ||
		b.Exclusions[1].SubnetID != "subnet-1" || b.Exclusions[1].State != "create-complete" {
		t.Errorf("exclusions = %+v", b.Exclusions)
	}
}

func TestDescribeBlockPublicAccessFailures(t *testing.T) {
	// Off: the exclusions do not matter and are not read.
	off := &fakeBPA{options: options(types.InternetGatewayBlockModeOff)}
	if b, err := describeBlockPublicAccess(context.Background(), off, bpaRegion); err != nil || b.On() || len(off.exclusionInputs) != 0 {
		t.Errorf("off: %+v, %v, %d exclusion reads", b, err, len(off.exclusionInputs))
	}
	if _, err := describeBlockPublicAccess(context.Background(), &fakeBPA{optErr: errors.New("UnauthorizedOperation")}, bpaRegion); err == nil ||
		!strings.Contains(err.Error(), "ec2:DescribeVpcBlockPublicAccessOptions") {
		t.Errorf("a denied options read: %v", err)
	}
	if _, err := describeBlockPublicAccess(context.Background(), &fakeBPA{options: &types.VpcBlockPublicAccessOptions{}}, bpaRegion); err == nil {
		t.Error("options with no mode read as a verdict")
	}
	exclDenied := &fakeBPA{options: options(types.InternetGatewayBlockModeBlockIngress), exclErr: errors.New("UnauthorizedOperation")}
	if _, err := describeBlockPublicAccess(context.Background(), exclDenied, bpaRegion); err == nil ||
		!strings.Contains(err.Error(), "block-ingress in us-west-2") || !strings.Contains(err.Error(), "ec2:DescribeVpcBlockPublicAccessExclusions") {
		t.Errorf("a denied exclusions read: %v", err)
	}
	if _, err := describeBlockPublicAccess(context.Background(), &fakeBPA{options: options(types.InternetGatewayBlockModeBlockIngress), loopPage: true}, bpaRegion); err == nil {
		t.Error("a repeated page token did not stop the read")
	}
}

// Where a public-IP launch lands: the subnet it names and that subnet's VPC;
// naming none, the default VPC's default subnets (in its AZ).
func TestResolveBPATarget(t *testing.T) {
	f := &fakeBPA{subnets: []types.Subnet{{SubnetId: aws.String("subnet-1"), VpcId: aws.String("vpc-1")}}}
	got := resolveBPATarget(context.Background(), f, LaunchConfig{Region: bpaRegion, SubnetID: "subnet-1"})
	if !got.Pinned || got.VPCID != "vpc-1" || strings.Join(got.Subnets, ",") != "subnet-1" || got.Unread != "" {
		t.Errorf("pinned target = %+v", got)
	}
	if len(f.subnetInputs) != 1 || strings.Join(f.subnetInputs[0].SubnetIds, ",") != "subnet-1" || len(f.vpcInputs) != 0 {
		t.Errorf("pinned reads: subnets %+v, vpcs %d", f.subnetInputs, len(f.vpcInputs))
	}

	f = &fakeBPA{vpcs: []types.Vpc{{VpcId: aws.String("vpc-def")}},
		subnets: []types.Subnet{{SubnetId: aws.String("subnet-b")}, {SubnetId: aws.String("subnet-a")}}}
	got = resolveBPATarget(context.Background(), f, LaunchConfig{Region: bpaRegion, AvailabilityZone: "us-west-2a"})
	if got.Pinned || got.VPCID != "vpc-def" || strings.Join(got.Subnets, ",") != "subnet-a,subnet-b" {
		t.Errorf("default target = %+v", got)
	}
	filters := map[string]string{}
	for _, fl := range f.subnetInputs[0].Filters {
		filters[aws.ToString(fl.Name)] = strings.Join(fl.Values, ",")
	}
	if filters["vpc-id"] != "vpc-def" || filters["default-for-az"] != "true" || filters["availability-zone"] != "us-west-2a" {
		t.Errorf("default subnets asked with %v", filters)
	}
	if fl := f.vpcInputs[0].Filters; len(fl) != 1 || aws.ToString(fl[0].Name) != "is-default" {
		t.Errorf("default VPC asked with %+v", fl)
	}

	if got := resolveBPATarget(context.Background(), &fakeBPA{}, LaunchConfig{Region: bpaRegion}); !got.NoDefaultVPC {
		t.Errorf("no default VPC: %+v", got)
	}
	if got := resolveBPATarget(context.Background(), &fakeBPA{subnetErr: errors.New("denied")}, LaunchConfig{SubnetID: "subnet-1"}); got.VPCID != "" ||
		!strings.Contains(got.Unread, "subnet-1") || len(got.Subnets) != 1 {
		t.Errorf("an unread subnet: %+v", got)
	}
	if got := resolveBPATarget(context.Background(), &fakeBPA{vpcErr: errors.New("denied")}, LaunchConfig{}); got.Unread == "" || got.VPCID != "" {
		t.Errorf("an unread default VPC: %+v", got)
	}
}

// --- through the client, on the wire ---

func bpaExclusionXML(id, arn, mode, state string) string {
	return `<item><exclusionId>` + id + `</exclusionId><resourceArn>` + arn + `</resourceArn><internetGatewayExclusionMode>` +
		mode + `</internetGatewayExclusionMode><state>` + state + `</state></item>`
}

// igwRouteXML is a 0.0.0.0/0 route to an internet gateway: a public subnet.
const igwRouteXML = `<item><destinationCidrBlock>0.0.0.0/0</destinationCidrBlock><gatewayId>igw-1</gatewayId><state>active</state></item>`

// bpaFake is a region with BPA in mode, a default VPC vpc-def with one
// default subnet, and subnet-1 in vpc-1, public (routed to igw-1) with no
// VPC endpoints.
func bpaFake(mode string) *fakeEC2 {
	f := privateFake("", igwRouteXML)
	f.bpaMode, f.defaultVPC = mode, "vpc-def"
	f.subnets = append(f.subnets, fakeSubnet{id: "subnet-d1", vpc: "vpc-def", az: "us-west-2a", free: 100})
	return f
}

func launchBPA(t *testing.T, f *fakeEC2, lc LaunchConfig) error {
	t.Helper()
	c := newFakeEC2Client(t, f)
	lc.InstanceType, lc.Region, lc.AMI, lc.PricePerHour = "m8a.4xlarge", pnRegion, "ami-0123456789abcdef0", 1
	_, err := c.Launch(context.Background(), lc)
	return err
}

// The issue's acceptance: the default path (a public IP, no subnet) under
// block-ingress, in the default VPC as AWS creates it, is refused before
// RunInstances, naming the default VPC and its subnet; so is a launch
// pinned to that default subnet. A pinned subnet of another VPC is warned
// about and launched (#1691 fourth review).
func TestLaunch_RefusesAPublicIPLaunchUnderBlockIngress(t *testing.T) {
	f := bpaFake(BPAModeBlockIngress)
	err := launchBPA(t, f, LaunchConfig{})
	if !errors.Is(err, ErrBlockPublicAccess) {
		t.Fatalf("err = %v, want ErrBlockPublicAccess", err)
	}
	for _, want := range []string{"vpc-def", "subnet-d1", "block-ingress", "LaunchConfig.AllowBlockPublicAccess",
		"vpc-def is the default VPC as AWS creates it", "the one case spawn refuses"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal does not name %q:\n%v", want, err)
		}
	}
	if f.request("RunInstances") != nil {
		t.Error("RunInstances was called for a launch BPA blocks")
	}
	if in := f.request("DescribeVpcBlockPublicAccessExclusions"); in == nil || in.Get("MaxResults") == "" {
		t.Errorf("the exclusions were not read with MaxResults: %v", in)
	}

	f = bpaFake(BPAModeBlockIngress)
	if err := launchBPA(t, f, LaunchConfig{SubnetID: "subnet-d1"}); !errors.Is(err, ErrBlockPublicAccess) || !strings.Contains(err.Error(), "subnet subnet-d1 in vpc-def") {
		t.Errorf("pinned to the default subnet: %v, want the refusal", err)
	}

	f = bpaFake(BPAModeBlockIngress)
	if err := launchBPA(t, f, LaunchConfig{SubnetID: "subnet-1"}); err != nil || f.request("RunInstances") == nil {
		t.Errorf("pinned to a subnet of another VPC: %v; want a warning and the launch", err)
	}
}

func TestLaunch_BlockPublicAccessLetsThrough(t *testing.T) {
	excluded := bpaFake(BPAModeBlockIngress)
	excluded.bpaExclusionsXML = bpaExclusionXML("exclusion-1", "arn:aws:ec2:us-west-2:123456789012:subnet/subnet-1", BPAExclusionAllowBidirectional, "create-complete")
	cases := map[string]struct {
		f  *fakeEC2
		lc LaunchConfig
	}{
		"BPA off":                     {f: bpaFake(BPAModeOff), lc: LaunchConfig{SubnetID: "subnet-1"}},
		"an excluded subnet":          {f: excluded, lc: LaunchConfig{SubnetID: "subnet-1"}},
		"the read denied":             {f: &fakeEC2{bpaDenied: true}, lc: LaunchConfig{SubnetID: "subnet-1"}},
		"--allow-block-public-access": {f: bpaFake(BPAModeBlockIngress), lc: LaunchConfig{AllowBlockPublicAccess: true}},
	}
	for name, c := range cases {
		if err := launchBPA(t, c.f, c.lc); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if c.f.request("RunInstances") == nil {
			t.Errorf("%s: no RunInstances", name)
		}
	}
	if n := countAction(cases["BPA off"].f, "DescribeVpcBlockPublicAccessExclusions"); n != 0 {
		t.Errorf("BPA off: %d exclusion reads, want none", n)
	}
}

// A failed read is unknown, not blocked: warned about, once, and the launch
// goes on. A refusal escaped with --allow-block-public-access is printed.
func TestPreflightBlockPublicAccessWarns(t *testing.T) {
	c := newFakeEC2Client(t, &fakeEC2{bpaDenied: true})
	var out bytes.Buffer
	for i := 0; i < 2; i++ {
		cfg := LaunchConfig{Region: pnRegion, SubnetID: "subnet-1"}
		check, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, &out)
		if err != nil || check.Blocked {
			t.Fatalf("a denied read refused the launch: %+v, %v", check, err)
		}
	}
	if n := strings.Count(out.String(), "could not check VPC Block Public Access in us-west-2"); n != 1 {
		t.Errorf("the warning was printed %d times, want once:\n%s", n, out.String())
	}

	c = newFakeEC2Client(t, bpaFake(BPAModeBlockIngress))
	out.Reset()
	cfg := LaunchConfig{Region: pnRegion, AllowBlockPublicAccess: true}
	if _, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Launching anyway (LaunchConfig.AllowBlockPublicAccess)") || !strings.Contains(out.String(), "subnet-d1") {
		t.Errorf("the escaped refusal was not printed:\n%s", out.String())
	}

	// A --no-public-ip launch is the subnet check's, not this one's.
	f := bpaFake(BPAModeBlockIngress)
	c = newFakeEC2Client(t, f)
	cfg = LaunchConfig{Region: pnRegion, SubnetID: "subnet-1", NoPublicIP: true}
	if _, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, io.Discard); err != nil || len(f.actions()) != 0 {
		t.Errorf("--no-public-ip: %v, actions %v", err, f.actions())
	}
}

// The CLI checks before creating anything, and Launch checks again: the
// second is the client's cache.
func TestPreflightBlockPublicAccessIsCached(t *testing.T) {
	f := bpaFake(BPAModeBlockIngress)
	f.bpaExclusionsXML = bpaExclusionXML("exclusion-1", "arn:aws:ec2:us-west-2:123456789012:vpc/vpc-1", BPAExclusionAllowBidirectional, "create-complete")
	c := newFakeEC2Client(t, f)
	var out bytes.Buffer
	for i := 0; i < 3; i++ {
		cfg := LaunchConfig{Region: pnRegion, SubnetID: "subnet-1"}
		if _, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, &out); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []string{"DescribeVpcBlockPublicAccessOptions", "DescribeVpcBlockPublicAccessExclusions", "DescribeSubnets"} {
		if n := countAction(f, a); n != 1 {
			t.Errorf("%d %s calls for one launch checked three times, want 1", n, a)
		}
	}
	if n := strings.Count(out.String(), "✓ VPC Block Public Access"); n != 1 {
		t.Errorf("the pass line was printed %d times, want once:\n%s", n, out.String())
	}
}

// --- --no-public-ip: the NAT route and the egress proxy ---

// What BPA may block of a private subnet's ways out: a NAT gateway only
// under block-bidirectional without an exclusion, a NAT instance and the
// egress proxy (both a public IP through the internet gateway) under either
// mode without allow-bidirectional. VPC endpoints never. Facts for warnings:
// nothing here changes the subnet check.
func TestApplyBlockPublicAccess(t *testing.T) {
	natGW := func() PrivateNetwork { n := fullPrivateNetwork(); n.NATGatewayID = "nat-1"; return n }
	natInst := func() PrivateNetwork {
		n := fullPrivateNetwork()
		n.NATInstanceID, n.NATInstanceSubnetID, n.DefaultRoute = "i-nat", "subnet-pub", "instance i-nat"
		return n
	}
	proxy := func() PrivateNetwork {
		n := fullPrivateNetwork()
		n.PublicSubnets = []PublicSubnet{{SubnetID: "subnet-pa"}, {SubnetID: "subnet-pb"}}
		return n
	}
	cases := []struct {
		name            string
		n               PrivateNetwork
		bpa             BlockPublicAccess
		natBlocked, pxy bool
		unknown         bool
	}{
		{name: "NAT gateway, block-ingress", n: natGW(), bpa: bpaWith(BPAModeBlockIngress)},
		{name: "NAT gateway, block-bidirectional", n: natGW(), bpa: bpaWith(BPAModeBlockBidirectional), natBlocked: true},
		{name: "NAT gateway, block-bidirectional, allow-egress on the VPC", n: natGW(), bpa: bpaWith(BPAModeBlockBidirectional, vpcExclusion(BPAExclusionAllowEgress, "vpc-1"))},
		{name: "NAT gateway, block-bidirectional, a subnet exclusion (whose?)", n: natGW(), bpa: bpaWith(BPAModeBlockBidirectional, subnetExclusion(BPAExclusionAllowEgress, "subnet-x")), unknown: true},
		{name: "NAT instance, block-ingress", n: natInst(), bpa: bpaWith(BPAModeBlockIngress), natBlocked: true},
		{name: "NAT instance, block-ingress, allow-egress on its subnet", n: natInst(), bpa: bpaWith(BPAModeBlockIngress, subnetExclusion(BPAExclusionAllowEgress, "subnet-pub")), natBlocked: true},
		{name: "NAT instance, block-bidirectional, allow-bidirectional on its subnet", n: natInst(), bpa: bpaWith(BPAModeBlockBidirectional, subnetExclusion(BPAExclusionAllowBidirectional, "subnet-pub"))},
		{name: "egress proxy, block-ingress", n: proxy(), bpa: bpaWith(BPAModeBlockIngress), pxy: true},
		{name: "egress proxy, one public subnet excluded (narrowed to it)", n: proxy(), bpa: bpaWith(BPAModeBlockIngress, subnetExclusion(BPAExclusionAllowBidirectional, "subnet-pa"))},
		{name: "egress proxy, the VPC excluded", n: proxy(), bpa: bpaWith(BPAModeBlockIngress, vpcExclusion(BPAExclusionAllowBidirectional, "vpc-1"))},
		{name: "off", n: natGW(), bpa: bpaWith(BPAModeOff)},
	}
	for _, c := range cases {
		n := c.n
		blocks, unknown := applyBlockPublicAccess(&n, c.bpa)
		if (blocks.nat != "") != c.natBlocked || (blocks.proxy != "") != c.pxy || (len(unknown) > 0) != c.unknown {
			t.Errorf("%s: nat=%q proxy=%q unknown=%v", c.name, blocks.nat, blocks.proxy, unknown)
		}
		if !CheckPrivateNetwork(n, privateCfg, nil).OK() {
			t.Errorf("%s: the subnet check changed", c.name)
		}
	}
}

// #1691 review: with only some of the VPC's public subnets excluded, the
// egress proxy is offered only those, so deploy.PickSubnet cannot place it in
// one BPA blocks; with none excluded it is blocked; with all, nothing changes.
func TestApplyBlockPublicAccessNarrowsTheProxySubnets(t *testing.T) {
	public := []PublicSubnet{{SubnetID: "subnet-pa", AvailabilityZone: "us-west-2a"}, {SubnetID: "subnet-pb", AvailabilityZone: "us-west-2b"}}
	n := fullPrivateNetwork()
	n.PublicSubnets = public
	blocks, u := applyBlockPublicAccess(&n, bpaWith(BPAModeBlockIngress, subnetExclusion(BPAExclusionAllowBidirectional, "subnet-pb")))
	if len(u) != 0 {
		t.Errorf("a partly excluded VPC warned %v", u)
	}
	if len(n.PublicSubnets) != 1 || n.PublicSubnets[0].SubnetID != "subnet-pb" || blocks.proxy != "" {
		t.Errorf("public subnets = %+v (blocked %q), want only the excluded subnet-pb", n.PublicSubnets, blocks.proxy)
	}
	all := fullPrivateNetwork()
	all.PublicSubnets = public
	applyBlockPublicAccess(&all, bpaWith(BPAModeBlockIngress, vpcExclusion(BPAExclusionAllowBidirectional, "vpc-1")))
	if len(all.PublicSubnets) != 2 {
		t.Errorf("an excluded VPC narrowed its public subnets: %+v", all.PublicSubnets)
	}
}

// #1691 fourth review: a --no-public-ip launch is never refused for BPA. A
// NAT route block-bidirectional blocks still counts, as it did before this
// PR, and the launch is warned about, naming the exclusion that would let
// the NAT gateway out and not the override, which does nothing here;
// block-ingress, which lets it through, is not warned about.
func TestPreflightNoPublicIPUnderBlockPublicAccess(t *testing.T) {
	f := privateFake("", natRouteXML)
	f.bpaMode = BPAModeBlockBidirectional
	c := newFakeEC2Client(t, f)
	cfg := privateCfg
	var out bytes.Buffer
	check, err := c.PreflightNoPublicIP(context.Background(), &cfg, nil, &out)
	if err != nil || !check.OK() {
		t.Fatalf("a NAT route under block-bidirectional: %+v, %v; want it counted, as before", check, err)
	}
	for _, want := range []string{"may block this launch", "nat-1", "block-bidirectional", "cannot be sure",
		"--internet-gateway-exclusion-mode allow-egress", "weakens the control", BlockPublicAccessDocURL} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("warning does not say %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "AllowBlockPublicAccess") || strings.Contains(out.String(), "allow-block-public-access") {
		t.Errorf("the warning names an override that does nothing here:\n%s", out.String())
	}

	f = privateFake("", natRouteXML)
	f.bpaMode = BPAModeBlockIngress
	out.Reset()
	cfg = privateCfg
	if _, err := newFakeEC2Client(t, f).PreflightNoPublicIP(context.Background(), &cfg, nil, &out); err != nil || strings.Contains(out.String(), "may block") {
		t.Errorf("block-ingress and a NAT gateway: %v\n%s", err, out.String())
	}

	// A failed read leaves the NAT route counted, with a warning.
	f = privateFake("", natRouteXML)
	f.bpaDenied = true
	cfg = privateCfg
	out.Reset()
	if _, err := newFakeEC2Client(t, f).PreflightNoPublicIP(context.Background(), &cfg, nil, &out); err != nil ||
		!strings.Contains(out.String(), "could not check VPC Block Public Access") {
		t.Errorf("a denied BPA read: %v\n%s", err, out.String())
	}
}

// #1691 fourth review: the subnet check's own refusal is as it was before
// this PR, wrapping ErrPrivateNetworkIncomplete and not ErrBlockPublicAccess.
// BPA only adds a fact to its message, when the egress proxy it names as a
// remedy may be blocked, and never names the override.
func TestNoPublicIPRefusalOnlyMentionsBPA(t *testing.T) {
	// subnet-1 private (no route, no endpoints); subnet-pa public.
	tables := `<item><routeTableId>rtb-1</routeTableId><vpcId>vpc-1</vpcId><routeSet>` +
		`<item><destinationCidrBlock>172.31.0.0/16</destinationCidrBlock><gatewayId>local</gatewayId><state>active</state></item></routeSet>` +
		`<associationSet><item><routeTableAssociationId>a-1</routeTableAssociationId><routeTableId>rtb-1</routeTableId><main>true</main></item></associationSet></item>` +
		`<item><routeTableId>rtb-pub</routeTableId><vpcId>vpc-1</vpcId><routeSet>` + igwRouteXML + `</routeSet>` +
		`<associationSet><item><routeTableAssociationId>a-2</routeTableAssociationId><routeTableId>rtb-pub</routeTableId><subnetId>subnet-pa</subnetId></item></associationSet></item>`
	f := privateFake("", "")
	f.routeTablesXML = tables
	f.subnets = append(f.subnets, fakeSubnet{id: "subnet-pa", vpc: "vpc-1", az: "us-west-2a", free: 50})
	f.bpaMode = BPAModeBlockIngress
	c := newFakeEC2Client(t, f)

	cfg := privateCfg
	_, err := c.PreflightNoPublicIP(context.Background(), &cfg, nil, io.Discard)
	if !errors.Is(err, ErrPrivateNetworkIncomplete) || errors.Is(err, ErrBlockPublicAccess) || strings.Contains(err.Error(), "Block Public Access") {
		t.Errorf("no proxy in play: %v; want the subnet refusal without BPA", err)
	}
	cfg = privateCfg
	_, err = c.PreflightNoPublicIP(context.Background(), &cfg, []string{"the MPI bootstrap's EFA installer download (efa-installer.amazonaws.com)"}, io.Discard)
	if !errors.Is(err, ErrPrivateNetworkIncomplete) || errors.Is(err, ErrBlockPublicAccess) ||
		!strings.Contains(err.Error(), "VPC Block Public Access may also block the egress proxy") ||
		!strings.Contains(err.Error(), "--subnet-id subnet-pa --internet-gateway-exclusion-mode allow-bidirectional") ||
		strings.Contains(err.Error(), "AllowBlockPublicAccess") {
		t.Errorf("the proxy named as a remedy: %v", err)
	}
	// With --bootstrap-egress proxy, and the endpoints, the proxy serves the
	// need, as before this PR, and BPA is a warning.
	f.vpcEndpointsXML = allEndpointsXML()
	c = newFakeEC2Client(t, f)
	cfg = privateCfg
	cfg.BootstrapEgress = BootstrapEgressProxy
	var out bytes.Buffer
	check, err := c.PreflightNoPublicIP(context.Background(), &cfg, []string{"the MPI bootstrap's EFA installer download (efa-installer.amazonaws.com)"}, &out)
	if err != nil || len(check.ViaEgressProxy) == 0 || !strings.Contains(out.String(), "blocks the spawn egress proxy") {
		t.Errorf("--bootstrap-egress proxy: %+v, %v\n%s", check, err, out.String())
	}
}

// The remedies for a --no-public-ip launch name the exclusion for what BPA
// blocks: a NAT instance's subnet, a public subnet for the egress proxy, and
// none at all where a declarative policy disallows exclusions.
func TestPrivateRemedies(t *testing.T) {
	inst := bpaBlocks{vpc: "vpc-1", natInstance: "i-nat", natSubnet: "subnet-pub", nat: "blocked"}
	got := privateRemedies(inst, bpaWith(BPAModeBlockIngress))
	for _, want := range []string{"NAT instance i-nat's subnet", "--subnet-id subnet-pub --internet-gateway-exclusion-mode allow-bidirectional",
		"a route to a NAT gateway: block-ingress lets NAT gateway traffic through", "VPC endpoints", "weakens the control"} {
		if !strings.Contains(got, want) {
			t.Errorf("NAT instance remedies do not say %q:\n%s", want, got)
		}
	}
	proxy := bpaBlocks{vpc: "vpc-1", publicSubnet: "subnet-pa", proxy: "blocked"}
	got = privateRemedies(proxy, bpaWith(BPAModeBlockIngress))
	if !strings.Contains(got, "for the egress proxy") || !strings.Contains(got, "--subnet-id subnet-pa --internet-gateway-exclusion-mode allow-bidirectional") ||
		!strings.Contains(got, "allow-egress is not enough") {
		t.Errorf("proxy remedies:\n%s", got)
	}
	notAllowed := bpaWith(BPAModeBlockBidirectional)
	notAllowed.ExclusionsAllowed, notAllowed.ManagedBy = "not-allowed", "declarative-policy"
	got = privateRemedies(bpaBlocks{vpc: "vpc-1", natGateway: "nat-1", nat: "blocked"}, notAllowed)
	if !strings.Contains(got, "declarative policy does not allow") || strings.Contains(got, "create-vpc-block-public-access-exclusion") ||
		!strings.Contains(got, "set by an AWS Organizations declarative policy; exclusions not allowed") {
		t.Errorf("remedies where exclusions are not allowed:\n%s", got)
	}
}

// The one-line verdict for each case doctor can print.
func TestBPACheckSummaryCases(t *testing.T) {
	if s := exclusionVerdict(bpaWith("block-everything"), pinnedTarget(), BPARemedies{}).Summary(); !strings.Contains(s, "spawn cannot tell") {
		t.Errorf("unknown mode: %s", s)
	}
	notAllowed := bpaWith(BPAModeBlockBidirectional)
	notAllowed.ExclusionsAllowed = "not-allowed"
	s := exclusionVerdict(notAllowed, defaultTarget("subnet-a"), BPARemedies{}).Summary()
	for _, want := range []string{"exclusions not allowed", "Exclusions are not allowed here", "allow-egress exclusion"} {
		if !strings.Contains(s, want) {
			t.Errorf("summary where exclusions are not allowed does not say %q: %s", want, s)
		}
	}
	partial := exclusionVerdict(bpaWith(BPAModeBlockIngress, subnetExclusion(BPAExclusionAllowBidirectional, "subnet-b")), defaultTarget("subnet-a", "subnet-b"), BPARemedies{})
	if s := partial.Summary(); !strings.Contains(s, "an exclusion opens subnet-b but not the other subnets EC2 may pick, so launch into it (LaunchConfig.SubnetID subnet-b)") {
		t.Errorf("summary of a partly excluded default VPC: %s", s)
	}
	unread := pinnedTarget()
	unread.VPCID = ""
	if w := unread.where(); w != "subnet subnet-1" {
		t.Errorf("where() with an unread VPC = %q", w)
	}
	if w := (BPATarget{}).where(); w != "a default subnet of the default VPC" {
		t.Errorf("where() with nothing read = %q", w)
	}
}

func TestExclusionCommand(t *testing.T) {
	for id, want := range map[string]string{
		"vpc-1":                   "--vpc-id vpc-1",
		"subnet-1":                "--subnet-id subnet-1",
		"<subnet-id>":             "--subnet-id <subnet-id>",
		"<nat-gateway-subnet-id>": "--subnet-id <nat-gateway-subnet-id>",
		"<vpc-id>":                "--vpc-id <vpc-id>",
	} {
		got := exclusionCommand("us-east-1", id, BPAExclusionAllowBidirectional)
		if !strings.Contains(got, want) || !strings.HasPrefix(got, "aws ec2 create-vpc-block-public-access-exclusion --region us-east-1 ") ||
			!strings.HasSuffix(got, "--internet-gateway-exclusion-mode allow-bidirectional") {
			t.Errorf("exclusionCommand(%s) = %q", id, got)
		}
	}
}

// --- the #1691 review ---

// Finding 4: what spawn cannot rule out is held to the target VPC. A subnet
// exclusion on another VPC's subnet leaves the exclusion verdict blocked;
// one whose subnet's VPC is unread, or is the target's, makes it unknown.
func TestExclusionGuessesStayInTheTargetVPC(t *testing.T) {
	unlisted := BPATarget{Region: bpaRegion, VPCID: "vpc-def", Unread: "the default subnets of vpc-def (denied)"}
	for _, c := range []struct {
		subnetVPC string
		unknown   bool
	}{{"vpc-other", false}, {"", true}, {"vpc-def", true}} {
		e := subnetExclusion(BPAExclusionAllowBidirectional, "subnet-9")
		e.SubnetVPCID = c.subnetVPC
		got := exclusionVerdict(bpaWith(BPAModeBlockIngress, e), unlisted, BPARemedies{})
		if (got.Unknown != "") != c.unknown || got.Blocked == c.unknown {
			t.Errorf("a subnet exclusion in %q: blocked=%v unknown=%q, want unknown=%v", c.subnetVPC, got.Blocked, got.Unknown, c.unknown)
		}
	}
	// A NAT gateway whose subnet is known is judged by that subnet alone.
	n := fullPrivateNetwork()
	n.NATGatewayID, n.NATGatewaySubnetID = "nat-1", "subnet-nat"
	other := subnetExclusion(BPAExclusionAllowEgress, "subnet-other")
	other.SubnetVPCID = "vpc-1"
	if b, u := applyBlockPublicAccess(&n, bpaWith(BPAModeBlockBidirectional, other)); len(u) != 0 || b.nat == "" {
		t.Errorf("NAT gateway in subnet-nat, an exclusion on subnet-other: blocked %q, unknown %v; want it blocked", b.nat, u)
	}
	unread := fullPrivateNetwork()
	unread.NATGatewayID = "nat-1"
	elsewhere := subnetExclusion(BPAExclusionAllowEgress, "subnet-x")
	elsewhere.SubnetVPCID = "vpc-other"
	if b, u := applyBlockPublicAccess(&unread, bpaWith(BPAModeBlockBidirectional, elsewhere)); len(u) != 0 || b.nat == "" {
		t.Errorf("NAT gateway subnet unread, the only exclusion in another VPC: blocked %q, unknown %v; want it blocked", b.nat, u)
	}
}

// Finding 4: each excluded subnet's VPC is read (a subnet-id filter, so a
// deleted subnet is no error), and a failed read leaves it unknown.
func TestReadExclusionSubnetVPCs(t *testing.T) {
	ex := []BPAExclusion{subnetExclusion(BPAExclusionAllowBidirectional, "subnet-1"), vpcExclusion(BPAExclusionAllowBidirectional, "vpc-2"),
		subnetExclusion(BPAExclusionAllowEgress, "subnet-gone")}
	f := &fakeBPA{subnets: []types.Subnet{{SubnetId: aws.String("subnet-1"), VpcId: aws.String("vpc-1")}}}
	readExclusionSubnetVPCs(context.Background(), f, ex)
	if ex[0].SubnetVPCID != "vpc-1" || ex[1].SubnetVPCID != "" || ex[2].SubnetVPCID != "" {
		t.Errorf("exclusions = %+v", ex)
	}
	if len(f.subnetInputs) != 1 || len(f.subnetInputs[0].SubnetIds) != 0 || aws.ToString(f.subnetInputs[0].Filters[0].Name) != "subnet-id" ||
		strings.Join(f.subnetInputs[0].Filters[0].Values, ",") != "subnet-1,subnet-gone" {
		t.Errorf("asked with %+v", f.subnetInputs)
	}
	denied := []BPAExclusion{subnetExclusion(BPAExclusionAllowBidirectional, "subnet-1")}
	readExclusionSubnetVPCs(context.Background(), &fakeBPA{subnetErr: errors.New("denied")}, denied)
	if denied[0].SubnetVPCID != "" {
		t.Errorf("a failed read named a VPC: %+v", denied[0])
	}
}

// Finding 4: the subnet check reads the NAT gateway's own subnet, best
// effort: a refused DescribeNatGateways costs only BPA's precision.
func TestDescribePrivateNetworkReadsTheNATGatewaySubnet(t *testing.T) {
	route := types.Route{DestinationCidrBlock: aws.String("0.0.0.0/0"), NatGatewayId: aws.String("nat-1"), State: types.RouteStateActive}
	api := &natAPI{route: route, natGateways: []types.NatGateway{{NatGatewayId: aws.String("nat-1"), SubnetId: aws.String("subnet-nat")}}}
	n, err := describePrivateNetwork(context.Background(), api, pnRegion, "subnet-1")
	if err != nil || n.NATGatewayID != "nat-1" || n.NATGatewaySubnetID != "subnet-nat" {
		t.Errorf("network = %+v, %v", n, err)
	}
	denied := &natAPI{route: route, natErr: errors.New("UnauthorizedOperation")}
	if n, err := describePrivateNetwork(context.Background(), denied, pnRegion, "subnet-1"); err != nil || n.NATGatewayID != "nat-1" || n.NATGatewaySubnetID != "" {
		t.Errorf("a refused DescribeNatGateways: %+v, %v", n, err)
	}
}

// Finding 5: a read is reused for a minute, so the CLI's check serves
// Launch's, and a long-lived client sees a change after that; a failed read
// is never kept, so one throttle does not turn the check off.
func TestBlockPublicAccessCacheExpiresAndKeepsNoErrors(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	prev := bpaNow
	bpaNow = func() time.Time { return now }
	t.Cleanup(func() { bpaNow = prev })

	denied := &fakeEC2{bpaDenied: true}
	c := newFakeEC2Client(t, denied)
	for i := 0; i < 2; i++ {
		if _, err := c.BlockPublicAccess(context.Background(), pnRegion); err == nil {
			t.Fatal("a denied read succeeded")
		}
	}
	if n := countAction(denied, "DescribeVpcBlockPublicAccessOptions"); n != 2 {
		t.Errorf("a failed read was cached: %d reads for two calls, want 2", n)
	}

	f := bpaFake(BPAModeBlockIngress)
	c = newFakeEC2Client(t, f)
	read := func() {
		if _, err := c.BlockPublicAccess(context.Background(), pnRegion); err != nil {
			t.Fatal(err)
		}
	}
	read()
	now = now.Add(30 * time.Second)
	read()
	if n := countAction(f, "DescribeVpcBlockPublicAccessOptions"); n != 1 {
		t.Errorf("%d reads within the TTL, want 1", n)
	}
	now = now.Add(bpaCacheTTL)
	read()
	if n := countAction(f, "DescribeVpcBlockPublicAccessOptions"); n != 2 {
		t.Errorf("%d reads after the TTL, want 2 (a long-lived client must see a change)", n)
	}
}

// Finding 7: an AZ the default VPC has no default subnet in is not a BPA
// verdict: RunInstances fails there whatever BPA says.
func TestNoDefaultSubnetIsNotABPAVerdict(t *testing.T) {
	f := &fakeBPA{vpcs: []types.Vpc{{VpcId: aws.String("vpc-def")}}}
	tgt := resolveBPATarget(context.Background(), f, LaunchConfig{Region: bpaRegion, AvailabilityZone: "us-west-2d"})
	if !tgt.NoDefaultSubnet || tgt.Unread != "" {
		t.Fatalf("target = %+v, want NoDefaultSubnet", tgt)
	}
	if c := exclusionVerdict(bpaWith(BPAModeBlockIngress), tgt, BPARemedies{}); c.Blocked || c.Unknown != "" {
		t.Errorf("no default subnet reported as %+v", c)
	}
}

// Finding 2: the refusal names the override its reader can use: the
// LaunchConfig field for a Go caller, the flag for the CLI, which sets the
// hint at startup.
func TestExplainNamesTheOverrideForItsCaller(t *testing.T) {
	c := exclusionVerdict(bpaWith(BPAModeBlockIngress), pinnedTarget(), BPARemedies{})
	if got := c.Explain(); !strings.Contains(got, "Set LaunchConfig.AllowBlockPublicAccess to launch anyway") || strings.Contains(got, "--allow-block-public-access") {
		t.Errorf("a Go caller's refusal:\n%s", got)
	}
	prev := BlockPublicAccessOverride
	BlockPublicAccessOverride = "--allow-block-public-access"
	t.Cleanup(func() { BlockPublicAccessOverride = prev })
	got := c.Explain()
	for _, want := range []string{"Pass --allow-block-public-access to launch anyway", "--no-public-ip --subnet-id <subnet-id>",
		"--no-public-ip with --bootstrap-egress proxy does not avoid BPA on its own"} {
		if !strings.Contains(got, want) {
			t.Errorf("the CLI's refusal does not say %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "LaunchConfig.") {
		t.Errorf("the CLI's refusal names LaunchConfig fields:\n%s", got)
	}
}

// --- the #1691 re-review ---

// Finding 1: a multi-EFA launch with an AZ and no subnet lands in
// SubnetInAZ's choice in its VPC, not a default subnet EC2 picks, and is
// judged there: an exclusion on the chosen subnet passes; one on the default
// VPC alone leaves the chosen subnet, not a default subnet, warned about.
func TestMultiEFALaunchIsJudgedWhereItLands(t *testing.T) {
	efa := LaunchConfig{Region: pnRegion, AvailabilityZone: "us-west-2a", VPCID: "vpc-1", EFAEnabled: true, EFAInterfaces: 2, AMI: "ami-0123456789abcdef0"}
	cases := []struct {
		name      string
		exclusion string
		warned    bool
	}{
		{"the chosen subnet excluded", bpaExclusionXML("exclusion-1", "arn:aws:ec2:us-west-2:123456789012:subnet/subnet-1", BPAExclusionAllowBidirectional, "create-complete"), false},
		{"only the default VPC excluded", bpaExclusionXML("exclusion-2", "arn:aws:ec2:us-west-2:123456789012:vpc/vpc-def", BPAExclusionAllowBidirectional, "create-complete"), true},
	}
	for _, c := range cases {
		f := bpaFake(BPAModeBlockIngress)
		f.bpaExclusionsXML = c.exclusion
		cl := newFakeEC2Client(t, f)
		cfg := efa
		var out bytes.Buffer
		check, err := cl.PreflightBlockPublicAccess(context.Background(), &cfg, &out)
		if err != nil || check.Likely != c.warned {
			t.Errorf("%s: %+v, %v; want warned=%v", c.name, check, err, c.warned)
		}
		if c.warned && !strings.Contains(out.String(), "subnet subnet-1 in vpc-1") {
			t.Errorf("%s: the warning does not name the chosen subnet:\n%s", c.name, out.String())
		}
		if cfg.SubnetID != "" {
			t.Errorf("%s: the check pinned the caller's config (%s); the EFA layout does that", c.name, cfg.SubnetID)
		}
	}
}

// Finding 4: a launch with no subnet where the default VPC has no default
// subnet (or there is no default VPC) is not called open: it gets its own
// line, naming --subnet-id.
func TestNoDefaultSubnetHasItsOwnLine(t *testing.T) {
	f := bpaFake(BPAModeBlockIngress)
	c := newFakeEC2Client(t, f)
	var out bytes.Buffer
	cfg := LaunchConfig{Region: pnRegion, AvailabilityZone: "us-west-2d"}
	check, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, &out)
	if err != nil || check.Blocked || !check.Target.NoDefaultSubnet {
		t.Fatalf("check = %+v, %v", check, err)
	}
	if got := out.String(); strings.Contains(got, "is open") || strings.Contains(got, "✓") || !strings.HasPrefix(got, "⚠️  VPC Block Public Access") ||
		!strings.Contains(got, "has no default subnet in us-west-2d") ||
		!strings.Contains(got, "LaunchConfig.SubnetID <subnet-id>") {
		t.Errorf("printed %q", got)
	}
	noVPC := exclusionVerdict(bpaWith(BPAModeBlockIngress), BPATarget{Region: bpaRegion, NoDefaultVPC: true}, BPARemedies{})
	if s := noVPC.Summary(); strings.Contains(s, "is open") || !strings.Contains(s, "no default VPC") {
		t.Errorf("no default VPC: %q", s)
	}
}

// `spawn egress-proxy upgrade` places the new proxy only in a public subnet
// an exclusion opens. When none does it refuses (unless allowed) only in
// the untouched default VPC, and warns anywhere else (#1691 fourth review);
// a BPA read that fails warns and leaves the network alone.
func TestEgressProxyBlockPublicAccess(t *testing.T) {
	publics := func(vpc string, subnets ...string) *PrivateNetwork {
		n := fullPrivateNetwork()
		n.VPCID, n.Endpoints = vpc, nil
		n.NATGatewayID = "nat-1" // the old proxy's subnet's route: not the proxy's way out
		for _, s := range subnets {
			n.PublicSubnets = append(n.PublicSubnets, PublicSubnet{SubnetID: s})
		}
		return &n
	}
	f := bpaFake(BPAModeBlockIngress)
	f.bpaExclusionsXML = bpaExclusionXML("exclusion-pb", "arn:aws:ec2:us-west-2:123456789012:subnet/subnet-pb", BPAExclusionAllowBidirectional, "create-complete")
	f.subnets = append(f.subnets, fakeSubnet{id: "subnet-pb", vpc: "vpc-1", az: "us-west-2b", free: 10})
	c := newFakeEC2Client(t, f)
	n := publics("vpc-1", "subnet-pa", "subnet-pb")
	var out bytes.Buffer
	if err := c.EgressProxyBlockPublicAccess(context.Background(), pnRegion, n, false, &out); err != nil {
		t.Fatalf("one public subnet excluded: %v", err)
	}
	if len(n.PublicSubnets) != 1 || n.PublicSubnets[0].SubnetID != "subnet-pb" || out.Len() != 0 {
		t.Errorf("network = %+v, printed %q; want only subnet-pb offered, quietly", n, out.String())
	}

	// A custom VPC with no public subnet excluded: a warning.
	c = newFakeEC2Client(t, bpaFake(BPAModeBlockIngress))
	out.Reset()
	if err := c.EgressProxyBlockPublicAccess(context.Background(), pnRegion, publics("vpc-1", "subnet-1"), false, &out); err != nil ||
		!strings.Contains(out.String(), "may block the new egress proxy") || !strings.Contains(out.String(), "vpc-1 is not the default VPC") {
		t.Errorf("a custom VPC: %v\n%s", err, out.String())
	}

	// The untouched default VPC: refused, unless allowed.
	c = newFakeEC2Client(t, bpaFake(BPAModeBlockIngress))
	err := c.EgressProxyBlockPublicAccess(context.Background(), pnRegion, publics("vpc-def", "subnet-d1"), false, io.Discard)
	if !errors.Is(err, ErrBlockPublicAccess) {
		t.Fatalf("the untouched default VPC: err = %v, want the refusal", err)
	}
	for _, w := range []string{"blocks the spawn egress proxy", "block-ingress", "the default VPC vpc-def as AWS creates it",
		"--subnet-id subnet-d1", "allow-bidirectional", "weakens the control", BlockPublicAccessOverride} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("refusal %q does not say %q", err, w)
		}
	}
	out.Reset()
	if err := c.EgressProxyBlockPublicAccess(context.Background(), pnRegion, publics("vpc-def", "subnet-d1"), true, &out); err != nil ||
		!strings.Contains(out.String(), "going ahead") {
		t.Errorf("allowed: err %v, printed %q; want it to go ahead, saying so", err, out.String())
	}

	f = bpaFake(BPAModeBlockIngress)
	f.bpaDenied = true
	c = newFakeEC2Client(t, f)
	n = publics("vpc-def", "subnet-d1")
	out.Reset()
	if err := c.EgressProxyBlockPublicAccess(context.Background(), pnRegion, n, false, &out); err != nil ||
		len(n.PublicSubnets) != 1 || !strings.Contains(out.String(), "could not check VPC Block Public Access") {
		t.Errorf("BPA unreadable: err %v, printed %q; want a warning and the network as it was", err, out.String())
	}

	c = newFakeEC2Client(t, bpaFake(BPAModeOff))
	n = publics("vpc-def", "subnet-d1")
	if err := c.EgressProxyBlockPublicAccess(context.Background(), pnRegion, n, false, io.Discard); err != nil || len(n.PublicSubnets) != 1 {
		t.Errorf("BPA off: err %v, %d subnets", err, len(n.PublicSubnets))
	}
}

// --- the #1691 fourth review: refuse only in the untouched default VPC ---

// pristineTarget is the default launch the tester made: the default VPC's
// default subnets, no subnet named.
func pristineTarget() BPATarget {
	return BPATarget{Region: bpaRegion, VPCID: "vpc-def", Subnets: []string{"subnet-a", "subnet-b"}, DefaultVPC: true}
}

// pristineNetFor is a default VPC as AWS creates it: subnets this account
// owns, route tables with only local routes and 0.0.0.0/0 to the internet
// gateway, no endpoints.
func pristineNetFor(subnets ...string) pristineNet {
	p := pristineNet{owners: map[string]string{}, otherRoutes: map[string][]string{}}
	for _, s := range subnets {
		p.owners[s] = "123456789012"
	}
	return p
}

// TestBPARefusesOnlyInThePristineDefaultVPC is the fourth review's rule:
// a refusal happens only in the untouched default VPC, and every deviation
// from it, each condition in the rule, warns and never refuses.
func TestBPARefusesOnlyInThePristineDefaultVPC(t *testing.T) {
	const caller = "123456789012"
	type input struct {
		bpa       BlockPublicAccess
		target    BPATarget
		net       pristineNet
		callerErr error
		readErr   error
	}
	pristine := func() input {
		return input{bpa: bpaWith(BPAModeBlockIngress), target: pristineTarget(), net: pristineNetFor("subnet-a", "subnet-b")}
	}
	verdict := func(in input) (refused bool, why string) {
		check := exclusionVerdict(in.bpa, in.target, BPARemedies{})
		if !check.Blocked {
			return false, "not blocked: " + check.Unknown
		}
		if why := pristineReason(in.bpa, in.target, caller, in.callerErr, in.net, in.readErr, true); why != "" {
			return false, why
		}
		return true, ""
	}
	if refused, why := verdict(pristine()); !refused {
		t.Fatalf("the untouched default VPC was not refused: %s", why)
	}
	bidir := pristine()
	bidir.bpa = bpaWith(BPAModeBlockBidirectional)
	if refused, _ := verdict(bidir); !refused {
		t.Error("block-bidirectional in the untouched default VPC was not refused")
	}
	deleted := pristine()
	gone := vpcExclusion(BPAExclusionAllowBidirectional, "vpc-def")
	gone.State = "delete-complete"
	deleted.bpa = bpaWith(BPAModeBlockIngress, gone)
	if refused, _ := verdict(deleted); !refused {
		t.Error("a delete-complete exclusion stopped the refusal; it is gone")
	}

	deviations := map[string]func(*input){
		"BPA off":                    func(in *input) { in.bpa = bpaWith(BPAModeOff) },
		"a mode spawn does not know": func(in *input) { in.bpa = bpaWith("block-everything") },
		"a custom VPC":               func(in *input) { in.target.DefaultVPC = false; in.target.VPCID = "vpc-1" },
		"a pinned non-default subnet": func(in *input) {
			in.target = BPATarget{Region: bpaRegion, VPCID: "vpc-def", Subnets: []string{"subnet-x"}, Pinned: true}
		},
		"a RAM-shared subnet":         func(in *input) { in.net.owners["subnet-b"] = "999999999999" },
		"the owner unread":            func(in *input) { delete(in.net.owners, "subnet-a") },
		"the caller's account unread": func(in *input) { in.callerErr = errors.New("sts denied") },
		"the network unread":          func(in *input) { in.readErr = errors.New("ec2:DescribeRouteTables: denied") },
		"the target unread":           func(in *input) { in.target.Subnets = nil; in.target.Unread = "the default subnets (denied)" },
	}
	// #1702: an endpoint that carries, or soon may carry, traffic; a dead
	// one is a newly certain case, below.
	for _, state := range []string{"available", "pending", "pendingAcceptance", "deleting", "partial", "some-new-state"} {
		deviations["a VPC endpoint "+state] = func(in *input) { in.net.endpoints = []pristineEndpoint{{id: "vpce-1", state: state}} }
	}
	for _, route := range []string{"10.1.0.0/16 -> igw-1", "pl-123 -> vpce-1", "::/0 -> igw-1", "0.0.0.0/0 -> tgw-1",
		"10.0.0.0/8 -> vgw-1", "10.2.0.0/16 -> pcx-1", "10.3.0.0/16 -> nat-1", "10.4.0.0/16 -> eni-1",
		"no active 0.0.0.0/0 route to an internet gateway"} {
		deviations["a route "+route] = func(in *input) { in.net.otherRoutes["subnet-a"] = []string{route} }
	}
	// An exclusion that could open the target: allow-bidirectional in any
	// state but delete-complete, under either mode, and allow-egress under
	// block-bidirectional, where AWS applies it, on the VPC or a subnet in
	// it, or one whose VPC is unread.
	states := []string{"create-in-progress", "create-complete", "create-failed", "update-in-progress", "update-complete",
		"update-failed", "delete-in-progress", "disable-in-progress", "disable-complete"}
	on := []string{"vpc", "candidate subnet", "other subnet in the VPC", "subnet whose VPC is unread", "subnet whose VPC read failed"}
	for _, mode := range []struct{ bpa, exclusion string }{
		{BPAModeBlockIngress, BPAExclusionAllowBidirectional},
		{BPAModeBlockBidirectional, BPAExclusionAllowBidirectional},
		{BPAModeBlockBidirectional, BPAExclusionAllowEgress},
	} {
		for _, state := range states {
			for _, where := range on {
				deviations[fmt.Sprintf("%s: an %s %s exclusion on a %s", mode.bpa, state, mode.exclusion, where)] = func(in *input) {
					in.bpa = bpaWith(mode.bpa, onePristineExclusion(mode.exclusion, state, where))
				}
			}
		}
	}
	// #1702: an allow-egress exclusion under block-ingress is ignored by
	// AWS, but only a settled one (create-complete, update-complete) is
	// provably allow-egress: one in transition may be in any mode, and a
	// failed update may have left it allow-bidirectional (#1702 review).
	settled := map[string]bool{"create-complete": true, "update-complete": true}
	for _, state := range states {
		if settled[state] {
			continue
		}
		for _, where := range on {
			deviations["block-ingress: an "+state+" allow-egress exclusion on a "+where] = func(in *input) {
				in.bpa = bpaWith(BPAModeBlockIngress, onePristineExclusion(BPAExclusionAllowEgress, state, where))
			}
		}
	}
	// #1702 review: where exclusions are not allowed, only a
	// disable-complete exclusion is provably off; one in any other state
	// may still apply. And settings being updated may be changing the mode
	// or the policy, so nothing is certain while they are.
	notAllowed := func(b BlockPublicAccess) BlockPublicAccess {
		b.ExclusionsAllowed, b.ManagedBy = "not-allowed", "declarative-policy"
		return b
	}
	for _, mode := range []string{BPAModeBlockIngress, BPAModeBlockBidirectional} {
		for _, state := range states {
			if state == "disable-complete" {
				continue
			}
			for _, where := range on {
				deviations[fmt.Sprintf("not allowed, %s: an %s allow-bidirectional exclusion on a %s", mode, state, where)] = func(in *input) {
					in.bpa = notAllowed(bpaWith(mode, onePristineExclusion(BPAExclusionAllowBidirectional, state, where)))
				}
			}
		}
		deviations["not allowed, "+mode+", the settings being updated"] = func(in *input) {
			in.bpa = notAllowed(bpaWith(mode, onePristineExclusion(BPAExclusionAllowBidirectional, "disable-complete", "vpc")))
			in.bpa.State = "update-in-progress"
		}
		deviations[mode+", the settings being updated"] = func(in *input) {
			in.bpa = bpaWith(mode)
			in.bpa.State = "update-in-progress"
		}
	}
	// #1702 review: a multi-EFA launch's subnet is spawn's choice, not the
	// caller's, so an exclusion on another subnet, which the caller could
	// launch into, still counts.
	for _, where := range []string{"other subnet in the VPC", "subnet whose VPC is unread"} {
		deviations["spawn chose the subnet: an exclusion in effect on a "+where] = func(in *input) {
			in.target = BPATarget{Region: bpaRegion, VPCID: "vpc-def", Subnets: []string{"subnet-a"}, Pinned: true, DefaultVPC: true, chosen: true}
			in.bpa = bpaWith(BPAModeBlockIngress, onePristineExclusion(BPAExclusionAllowBidirectional, "create-complete", where))
		}
	}
	// #1702: a launch naming its default subnet is still not certain with an
	// exclusion on that subnet or the VPC.
	pinned := func(in *input) {
		in.target = BPATarget{Region: bpaRegion, VPCID: "vpc-def", Subnets: []string{"subnet-a"}, Pinned: true, DefaultVPC: true}
	}
	for _, where := range []string{"vpc", "candidate subnet"} {
		deviations["pinned: a create-in-progress allow-bidirectional exclusion on the "+where] = func(in *input) {
			pinned(in)
			in.bpa = bpaWith(BPAModeBlockIngress, onePristineExclusion(BPAExclusionAllowBidirectional, "create-in-progress", where))
		}
	}
	n := 0
	for name, deviate := range deviations {
		in := pristine()
		deviate(&in)
		if refused, _ := verdict(in); refused {
			t.Errorf("%s: refused; every deviation from the untouched default VPC must warn", name)
		}
		n++
	}
	if n < 250 {
		t.Fatalf("walked %d deviations", n)
	}
	t.Logf("%d deviations warn", n)

	// The newly certain cases (#1702): an exclusion that provably cannot
	// open the target does not stop the refusal. Each was a deviation
	// before.
	certain := map[string]func(*input){
		// An exclusion on another VPC's subnet is not this VPC's.
		"an exclusion on another VPC's subnet": func(in *input) {
			e := subnetExclusion(BPAExclusionAllowBidirectional, "subnet-o")
			e.SubnetVPCID, e.State = "vpc-other", "create-in-progress"
			in.bpa = bpaWith(BPAModeBlockIngress, e)
		},
		"block-bidirectional, an exclusion on another VPC's subnet": func(in *input) {
			e := subnetExclusion(BPAExclusionAllowEgress, "subnet-o")
			e.SubnetVPCID = "vpc-other"
			in.bpa = bpaWith(BPAModeBlockBidirectional, e)
		},
		// A subnet the read found deleted is in no VPC.
		"an exclusion on a deleted subnet": func(in *input) {
			e := subnetExclusion(BPAExclusionAllowBidirectional, "subnet-gone")
			e.SubnetGone, e.State = true, "delete-in-progress"
			in.bpa = bpaWith(BPAModeBlockIngress, e)
		},
		"block-bidirectional, an exclusion in effect on a deleted subnet": func(in *input) {
			e := subnetExclusion(BPAExclusionAllowBidirectional, "subnet-gone")
			e.SubnetGone = true
			in.bpa = bpaWith(BPAModeBlockBidirectional, e)
		},
	}
	for state := range settled {
		for _, where := range on {
			certain[fmt.Sprintf("block-ingress: a settled (%s) allow-egress exclusion on a %s, which AWS ignores", state, where)] = func(in *input) {
				in.bpa = bpaWith(BPAModeBlockIngress, onePristineExclusion(BPAExclusionAllowEgress, state, where))
			}
		}
	}
	for _, mode := range []string{BPAModeBlockIngress, BPAModeBlockBidirectional} {
		for _, exclusion := range []string{BPAExclusionAllowBidirectional, BPAExclusionAllowEgress} {
			for _, where := range on {
				// Exclusions not allowed, and this one disabled.
				certain[fmt.Sprintf("not allowed, %s: a disable-complete %s exclusion on a %s", mode, exclusion, where)] = func(in *input) {
					in.bpa = notAllowed(bpaWith(mode, onePristineExclusion(exclusion, "disable-complete", where)))
				}
			}
		}
		// A launch naming its default subnet: an exclusion on any other
		// subnet, in the VPC, in a VPC spawn could not read, or deleted.
		for _, where := range []string{"other subnet in the VPC", "subnet whose VPC is unread", "subnet whose VPC read failed", "deleted subnet"} {
			certain[fmt.Sprintf("pinned, %s: an exclusion in effect on a %s", mode, where)] = func(in *input) {
				pinned(in)
				in.bpa = bpaWith(mode, onePristineExclusion(BPAExclusionAllowBidirectional, "create-complete", where))
			}
		}
	}
	// A dead VPC endpoint carries nothing.
	for _, state := range []string{"deleted", "Deleted", "rejected", "failed", "expired", "Expired"} {
		certain["a VPC endpoint "+state] = func(in *input) { in.net.endpoints = []pristineEndpoint{{id: "vpce-dead", state: state}} }
	}
	n = 0
	for name, apply := range certain {
		in := pristine()
		apply(&in)
		if refused, why := verdict(in); !refused {
			t.Errorf("%s: not refused (%s); it cannot open the default VPC's way out", name, why)
		}
		n++
	}
	if n < 45 {
		t.Fatalf("walked %d certain cases", n)
	}
	t.Logf("%d certain cases refuse", n)
}

// onePristineExclusion is an exclusion of mode, in state, on where, against
// pristineTarget's VPC vpc-def and its subnets subnet-a and subnet-b.
func onePristineExclusion(mode, state, where string) BPAExclusion {
	var e BPAExclusion
	switch where {
	case "vpc":
		e = vpcExclusion(mode, "vpc-def")
	case "candidate subnet":
		e = subnetExclusion(mode, "subnet-a")
	case "other subnet in the VPC":
		e = subnetExclusion(mode, "subnet-z")
		e.SubnetVPCID = "vpc-def"
	case "subnet whose VPC is unread":
		e = subnetExclusion(mode, "subnet-q")
	case "subnet whose VPC read failed":
		e = subnetExclusion(mode, "subnet-q")
		e.SubnetVPCUnread = "ec2:DescribeSubnets: throttled"
	case "deleted subnet":
		e = subnetExclusion(mode, "subnet-gone")
		e.SubnetGone = true
	default:
		panic(where)
	}
	e.State = state
	return e
}

// The same rule on the wire, through PreflightBlockPublicAccess: the
// untouched default VPC is refused; a shared subnet, a VPC endpoint, an
// extra route, an exclusion being created, or a read that fails, warns
// with the explanation and how to check, and launches.
func TestPreflightRefusesOnlyThePristineDefaultVPC(t *testing.T) {
	preflight := func(f *fakeEC2, cfg LaunchConfig) (BPACheck, string, error) {
		c := newFakeEC2Client(t, f)
		var out bytes.Buffer
		cfg.Region = pnRegion
		check, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, &out)
		return check, out.String(), err
	}
	if _, _, err := preflight(bpaFake(BPAModeBlockIngress), LaunchConfig{}); !errors.Is(err, ErrBlockPublicAccess) {
		t.Fatalf("the untouched default VPC: %v", err)
	}
	pending := bpaFake(BPAModeBlockIngress)
	pending.bpaExclusionsXML = bpaExclusionXML("exclusion-p", "arn:aws:ec2:us-west-2:123456789012:vpc/vpc-def", BPAExclusionAllowBidirectional, "create-in-progress")
	shared := bpaFake(BPAModeBlockIngress)
	shared.subnets[len(shared.subnets)-1].owner = "999999999999"
	endpoint := bpaFake(BPAModeBlockIngress)
	endpoint.vpcEndpointsXML = gatewayEndpointXML("vpce-s3", "s3")
	extraRoute := privateFake("", igwRouteXML+`<item><destinationCidrBlock>10.0.0.0/8</destinationCidrBlock><transitGatewayId>tgw-1</transitGatewayId><state>active</state></item>`)
	extraRoute.bpaMode, extraRoute.defaultVPC = BPAModeBlockIngress, "vpc-def"
	extraRoute.subnets = append(extraRoute.subnets, fakeSubnet{id: "subnet-d1", vpc: "vpc-def", az: "us-west-2a", free: 100})
	routeDenied := bpaFake(BPAModeBlockIngress)
	routeDenied.routeDenied = true
	for name, c := range map[string]struct {
		f    *fakeEC2
		cfg  LaunchConfig
		want string
	}{
		"an exclusion being created": {pending, LaunchConfig{}, "exclusion exclusion-p (allow-bidirectional, create-in-progress) is on VPC vpc-def"},
		"a RAM-shared subnet":        {shared, LaunchConfig{}, "owned by account 999999999999"},
		"a VPC endpoint":             {endpoint, LaunchConfig{}, "vpc-def has VPC endpoints (vpce-s3)"},
		"a route to a transit gw":    {extraRoute, LaunchConfig{}, "10.0.0.0/8 -> tgw-1"},
		"the route tables unread":    {routeDenied, LaunchConfig{}, "could not read vpc-def's subnets, route tables and endpoints"},
		"a custom VPC's subnet":      {bpaFake(BPAModeBlockIngress), LaunchConfig{SubnetID: "subnet-1"}, "subnet subnet-1 is not a default subnet of the default VPC"},
	} {
		check, out, err := preflight(c.f, c.cfg)
		if err != nil || check.Blocked || !check.Likely {
			t.Errorf("%s: %+v, %v; want a warning", name, check, err)
			continue
		}
		for _, w := range []string{"VPC Block Public Access may block this launch", c.want, "cannot be sure", "To check",
			"aws ec2 describe-route-tables --region us-west-2", "aws ec2 describe-vpc-endpoints", "describe-vpc-block-public-access-exclusions",
			"If it is blocked, ask the account owner", "weakens the control", BlockPublicAccessDocURL} {
			if !strings.Contains(out, w) {
				t.Errorf("%s: the warning does not say %q:\n%s", name, w, out)
			}
		}
		if strings.Contains(out, "AllowBlockPublicAccess to launch anyway") {
			t.Errorf("%s: a warning offers the override:\n%s", name, out)
		}
	}
}

// The routes that keep a route table from being the default VPC's as AWS
// creates it: anything but local routes and one active 0.0.0.0/0 to an
// internet gateway.
func TestOtherRoutes(t *testing.T) {
	local := types.Route{DestinationCidrBlock: aws.String("172.31.0.0/16"), GatewayId: aws.String("local"), State: types.RouteStateActive}
	local6 := types.Route{DestinationIpv6CidrBlock: aws.String("2600::/56"), GatewayId: aws.String("local"), State: types.RouteStateActive}
	igw := types.Route{DestinationCidrBlock: aws.String("0.0.0.0/0"), GatewayId: aws.String("igw-1"), State: types.RouteStateActive}
	rt := func(r ...types.Route) types.RouteTable { return types.RouteTable{Routes: r} }
	if got := otherRoutes(rt(local, local6, igw)); len(got) != 0 {
		t.Errorf("the default VPC's routes: %v", got)
	}
	for name, c := range map[string]struct {
		r    types.Route
		want string
	}{
		"a more specific route":  {types.Route{DestinationCidrBlock: aws.String("10.0.0.0/8"), GatewayId: aws.String("igw-1"), State: types.RouteStateActive}, "10.0.0.0/8 -> igw-1"},
		"a prefix list":          {types.Route{DestinationPrefixListId: aws.String("pl-1"), GatewayId: aws.String("vpce-1"), State: types.RouteStateActive}, "pl-1 -> vpce-1"},
		"IPv6":                   {types.Route{DestinationIpv6CidrBlock: aws.String("::/0"), EgressOnlyInternetGatewayId: aws.String("eigw-1"), State: types.RouteStateActive}, "::/0 -> eigw-1"},
		"a transit gateway":      {types.Route{DestinationCidrBlock: aws.String("10.0.0.0/8"), TransitGatewayId: aws.String("tgw-1")}, "-> tgw-1"},
		"a peering connection":   {types.Route{DestinationCidrBlock: aws.String("10.0.0.0/8"), VpcPeeringConnectionId: aws.String("pcx-1")}, "-> pcx-1"},
		"a NAT gateway":          {types.Route{DestinationCidrBlock: aws.String("10.0.0.0/8"), NatGatewayId: aws.String("nat-1")}, "-> nat-1"},
		"an interface":           {types.Route{DestinationCidrBlock: aws.String("10.0.0.0/8"), NetworkInterfaceId: aws.String("eni-1")}, "-> eni-1"},
		"a virtual private gw":   {types.Route{DestinationCidrBlock: aws.String("10.0.0.0/8"), GatewayId: aws.String("vgw-1")}, "-> vgw-1"},
		"a second default route": {types.Route{DestinationCidrBlock: aws.String("0.0.0.0/0"), GatewayId: aws.String("igw-2"), State: types.RouteStateActive}, "0.0.0.0/0 -> igw-2"},
	} {
		if got := strings.Join(otherRoutes(rt(local, igw, c.r)), "; "); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	blackhole := igw
	blackhole.State = types.RouteStateBlackhole
	if got := strings.Join(otherRoutes(rt(local, blackhole)), "; "); !strings.Contains(got, "(blackhole)") || !strings.Contains(got, "no active 0.0.0.0/0 route") {
		t.Errorf("a blackholed default route: %q", got)
	}
	if got := otherRoutes(rt(local)); len(got) != 1 || got[0] != "no active 0.0.0.0/0 route to an internet gateway" {
		t.Errorf("no default route: %v", got)
	}
}

// #1691 fourth review, finding 3: the subnet check's network is reused for
// a minute, as the BPA settings are, and a failed read is not kept.
func TestPrivateNetworkCacheExpires(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	prev := bpaNow
	bpaNow = func() time.Time { return now }
	t.Cleanup(func() { bpaNow = prev })
	f := privateFake("", natRouteXML)
	c := newFakeEC2Client(t, f)
	read := func() error {
		_, err := c.DescribePrivateNetwork(context.Background(), pnRegion, "subnet-1")
		return err
	}
	_ = read()
	now = now.Add(30 * time.Second)
	_ = read()
	if n := countAction(f, "DescribeRouteTables"); n != 1 {
		t.Errorf("%d reads within the TTL, want 1", n)
	}
	now = now.Add(bpaCacheTTL)
	_ = read()
	if n := countAction(f, "DescribeRouteTables"); n != 2 {
		t.Errorf("%d reads after the TTL, want 2", n)
	}
	denied := privateFake("", natRouteXML)
	denied.routeDenied = true
	c = newFakeEC2Client(t, denied)
	for i := 0; i < 2; i++ {
		if _, err := c.DescribePrivateNetwork(context.Background(), pnRegion, "subnet-1"); err == nil {
			t.Fatal("a denied read succeeded")
		}
	}
	if n := countAction(denied, "DescribeRouteTables"); n != 2 {
		t.Errorf("a failed read was cached: %d reads, want 2", n)
	}
}

// #1699 third review, finding 13: the check says whether BPA was read, and
// what spawn warned about it, so a dry run need not claim it counted. Under
// the narrowed refusal (#1691 fourth review) that includes a NAT route BPA
// may block, which the check still counts.
func TestPrivateCheckSaysWhetherBPAWasRead(t *testing.T) {
	f := privateFake("", natRouteXML)
	f.bpaDenied = true
	cfg := privateCfg
	check, _ := newFakeEC2Client(t, f).PreflightNoPublicIP(context.Background(), &cfg, nil, io.Discard)
	if check.BPARead || len(check.BPAWarnings) != 1 || !strings.Contains(check.BPAWarnings[0], "could not check VPC Block Public Access") {
		t.Errorf("denied: read %v, warnings %v", check.BPARead, check.BPAWarnings)
	}
	f = privateFake("", natRouteXML)
	f.bpaMode = BPAModeBlockIngress
	cfg = privateCfg
	if check, _ := newFakeEC2Client(t, f).PreflightNoPublicIP(context.Background(), &cfg, nil, io.Discard); !check.BPARead || len(check.BPAWarnings) != 0 {
		t.Errorf("read, nothing blocked: read %v, warnings %v", check.BPARead, check.BPAWarnings)
	}
	f = privateFake("", natRouteXML)
	f.bpaMode = BPAModeBlockBidirectional
	cfg = privateCfg
	check, err := newFakeEC2Client(t, f).PreflightNoPublicIP(context.Background(), &cfg, nil, io.Discard)
	if err != nil || !check.OK() || !check.BPARead || len(check.BPAWarnings) != 1 || !strings.Contains(check.BPAWarnings[0], "blocks NAT gateway traffic") {
		t.Errorf("a NAT route BPA may block: %+v, %v", check, err)
	}
}

// --- #1702: missed refusals and message fixes ---

// An excluded subnet the read does not return is gone, in no VPC; one whose
// read fails keeps why, and counts as any VPC's.
func TestReadExclusionSubnetVPCsRecordsWhatItCouldNotRead(t *testing.T) {
	ex := []BPAExclusion{subnetExclusion(BPAExclusionAllowBidirectional, "subnet-1"), subnetExclusion(BPAExclusionAllowEgress, "subnet-gone"),
		vpcExclusion(BPAExclusionAllowBidirectional, "vpc-2")}
	readExclusionSubnetVPCs(context.Background(), &fakeBPA{subnets: []types.Subnet{{SubnetId: aws.String("subnet-1"), VpcId: aws.String("vpc-1")}}}, ex)
	if ex[0].SubnetVPCID != "vpc-1" || ex[0].SubnetGone || ex[0].SubnetVPCUnread != "" {
		t.Errorf("a read subnet: %+v", ex[0])
	}
	if !ex[1].SubnetGone || ex[1].SubnetVPCUnread != "" || ex[1].SubnetVPCID != "" {
		t.Errorf("a deleted subnet: %+v, want SubnetGone", ex[1])
	}
	if ex[2].SubnetGone || ex[2].SubnetVPCUnread != "" {
		t.Errorf("a VPC exclusion: %+v", ex[2])
	}
	denied := []BPAExclusion{subnetExclusion(BPAExclusionAllowBidirectional, "subnet-1")}
	readExclusionSubnetVPCs(context.Background(), &fakeBPA{subnetErr: errors.New("Throttling: rate exceeded")}, denied)
	if denied[0].SubnetGone || !strings.Contains(denied[0].SubnetVPCUnread, "ec2:DescribeSubnets: ") ||
		!strings.Contains(denied[0].SubnetVPCUnread, "rate exceeded") {
		t.Errorf("a failed read: %+v, want it recorded and not gone", denied[0])
	}
	if !(BlockPublicAccess{Exclusions: denied}).subnetVPCsUnread() || (BlockPublicAccess{Exclusions: ex}).subnetVPCsUnread() {
		t.Error("subnetVPCsUnread does not follow SubnetVPCUnread")
	}
}

// A BPA read that could not read an excluded subnet's VPC is a failed read,
// so it is not cached, and the refusal it stops says why. One that found the
// subnet deleted is cached, and refuses.
func TestBlockPublicAccessUnreadExclusionSubnetIsNotCached(t *testing.T) {
	f := bpaFake(BPAModeBlockIngress)
	f.bpaExclusionsXML = bpaExclusionXML("exclusion-q", "arn:aws:ec2:us-west-2:123456789012:subnet/subnet-q", BPAExclusionAllowBidirectional, "create-in-progress")
	f.exclusionSubnetsDenied = true
	c := newFakeEC2Client(t, f)
	var out bytes.Buffer
	for i := 0; i < 2; i++ {
		cfg := LaunchConfig{Region: pnRegion}
		check, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, &out)
		if err != nil || !check.Likely || !strings.Contains(check.Unknown, "subnet subnet-q, whose VPC spawn could not read (ec2:DescribeSubnets: ") {
			t.Fatalf("an unread exclusion subnet: %+v, %v; want a warning naming the failed read", check, err)
		}
	}
	if n := countAction(f, "DescribeVpcBlockPublicAccessOptions"); n != 2 {
		t.Errorf("%d BPA reads for two checks, want 2: a read that could not read an excluded subnet's VPC was cached", n)
	}

	gone := bpaFake(BPAModeBlockIngress)
	gone.bpaExclusionsXML = bpaExclusionXML("exclusion-g", "arn:aws:ec2:us-west-2:123456789012:subnet/subnet-gone", BPAExclusionAllowBidirectional, "create-complete")
	c = newFakeEC2Client(t, gone)
	for i := 0; i < 2; i++ {
		cfg := LaunchConfig{Region: pnRegion}
		if _, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, io.Discard); !errors.Is(err, ErrBlockPublicAccess) {
			t.Fatalf("an exclusion on a deleted subnet: %v, want the refusal", err)
		}
	}
	if n := countAction(gone, "DescribeVpcBlockPublicAccessOptions"); n != 1 {
		t.Errorf("%d BPA reads for two checks, want 1", n)
	}
}

// The newly certain refusals on the wire: exclusions not allowed, an
// allow-egress exclusion under block-ingress, an exclusion on another
// subnet for a launch naming its default subnet, and a dead VPC endpoint.
func TestPreflightRefusesTheNewlyCertainCases(t *testing.T) {
	vpcEgress := bpaExclusionXML("exclusion-e", "arn:aws:ec2:us-west-2:123456789012:vpc/vpc-def", BPAExclusionAllowEgress, "create-complete")
	notAllowed := bpaFake(BPAModeBlockIngress)
	notAllowed.bpaExclusionsXML = bpaExclusionXML("exclusion-b", "arn:aws:ec2:us-west-2:123456789012:vpc/vpc-def", BPAExclusionAllowBidirectional, "disable-complete")
	egress := bpaFake(BPAModeBlockIngress)
	egress.bpaExclusionsXML = vpcEgress
	other := bpaFake(BPAModeBlockIngress)
	other.subnets = append(other.subnets, fakeSubnet{id: "subnet-d2", vpc: "vpc-def", az: "us-west-2b", free: 100})
	other.bpaExclusionsXML = bpaExclusionXML("exclusion-d2", "arn:aws:ec2:us-west-2:123456789012:subnet/subnet-d2", BPAExclusionAllowBidirectional, "create-complete")
	dead := bpaFake(BPAModeBlockIngress)
	dead.vpcEndpointsXML = strings.Replace(gatewayEndpointXML("vpce-s3", "s3"), "<state>available</state>", "<state>rejected</state>", 1) +
		strings.Replace(interfaceEndpointXML("vpce-ec2", "ec2", true), "<state>available</state>", "<state>expired</state>", 1)
	for name, c := range map[string]struct {
		f    *fakeEC2
		cfg  LaunchConfig
		want string
	}{
		"exclusions not allowed":             {notAllowed, LaunchConfig{}, "exclusions are not allowed here"},
		"allow-egress under block-ingress":   {egress, LaunchConfig{}, "is allow-egress, which does not open a public IP's traffic"},
		"pinned, another subnet's exclusion": {other, LaunchConfig{SubnetID: "subnet-d1"}, "subnet subnet-d1 in vpc-def"},
		"rejected and expired endpoints":     {dead, LaunchConfig{}, "vpc-def is the default VPC as AWS creates it"},
	} {
		if name == "exclusions not allowed" {
			c.f.bpaNotAllowed = true
		}
		cfg := c.cfg
		cfg.Region = pnRegion
		_, err := newFakeEC2Client(t, c.f).PreflightBlockPublicAccess(context.Background(), &cfg, io.Discard)
		if !errors.Is(err, ErrBlockPublicAccess) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v; want the refusal, saying %q", name, err, c.want)
		}
	}
	// #1702 review: where exclusions are not allowed, one not yet
	// disable-complete may still apply; and an allow-egress exclusion whose
	// update failed may be in its earlier mode. Both warn.
	for name, x := range map[string]struct {
		xml        string
		notAllowed bool
	}{
		"not allowed, an exclusion still create-complete": {bpaExclusionXML("exclusion-b", "arn:aws:ec2:us-west-2:123456789012:vpc/vpc-def",
			BPAExclusionAllowBidirectional, "create-complete"), true},
		"an allow-egress exclusion whose update failed": {bpaExclusionXML("exclusion-e", "arn:aws:ec2:us-west-2:123456789012:vpc/vpc-def",
			BPAExclusionAllowEgress, "update-failed"), false},
	} {
		f := bpaFake(BPAModeBlockIngress)
		f.bpaExclusionsXML, f.bpaNotAllowed = x.xml, x.notAllowed
		cfg := LaunchConfig{Region: pnRegion}
		var out bytes.Buffer
		if check, err := newFakeEC2Client(t, f).PreflightBlockPublicAccess(context.Background(), &cfg, &out); err != nil || !check.Likely {
			t.Errorf("%s: %+v, %v; want a warning", name, check, err)
		}
		if name == "an allow-egress exclusion whose update failed" && !strings.Contains(out.String(), "a failed update may leave it in its earlier mode") {
			t.Errorf("%s: the warning does not say why:\n%s", name, out.String())
		}
	}
	// A pinned launch is still warned about when the exclusion is on its
	// own subnet, being created.
	pending := bpaFake(BPAModeBlockIngress)
	pending.bpaExclusionsXML = bpaExclusionXML("exclusion-d1", "arn:aws:ec2:us-west-2:123456789012:subnet/subnet-d1", BPAExclusionAllowBidirectional, "create-in-progress")
	cfg := LaunchConfig{Region: pnRegion, SubnetID: "subnet-d1"}
	if check, err := newFakeEC2Client(t, pending).PreflightBlockPublicAccess(context.Background(), &cfg, io.Discard); err != nil || !check.Likely {
		t.Errorf("pinned, its own subnet's exclusion being created: %+v, %v; want a warning", check, err)
	}
}

// pristineReason names the read that failed for an exclusion's subnet, and
// says spawn did not read it when no read was made.
func TestPristineReasonNamesAnUnreadExclusionSubnet(t *testing.T) {
	net := pristineNetFor("subnet-a", "subnet-b")
	for _, c := range []struct {
		unread, want string
	}{
		{"ec2:DescribeSubnets: throttled", "exclusion exclusion-subnet-q (allow-bidirectional, create-in-progress) is on subnet subnet-q, whose VPC spawn could not read (ec2:DescribeSubnets: throttled)"},
		{"", "is on subnet subnet-q, whose VPC spawn did not read"},
	} {
		e := subnetExclusion(BPAExclusionAllowBidirectional, "subnet-q")
		e.State, e.SubnetVPCUnread = "create-in-progress", c.unread
		if got := pristineReason(bpaWith(BPAModeBlockIngress, e), pristineTarget(), "123456789012", nil, net, nil, true); !strings.Contains(got, c.want) {
			t.Errorf("reason = %q, want %q", got, c.want)
		}
	}
}

// Only a deleted, rejected, failed or expired endpoint carries nothing.
func TestPristineEndpointCarries(t *testing.T) {
	for state, want := range map[string]bool{
		"available": true, "pending": true, "pendingAcceptance": true, "deleting": true, "partial": true, "": true, "something-new": true,
		"deleted": false, "rejected": false, "failed": false, "expired": false, "Rejected": false,
	} {
		if got := (pristineEndpoint{id: "vpce-1", state: state}).carries(); got != want {
			t.Errorf("an endpoint %q: carries = %v, want %v", state, got, want)
		}
	}
	// The read keeps every endpoint and its state; the verdict filters.
	f := bpaFake(BPAModeBlockIngress)
	f.vpcEndpointsXML = strings.Replace(gatewayEndpointXML("vpce-s3", "s3"), "<state>available</state>", "<state>failed</state>", 1)
	p, err := readPristine(context.Background(), newFakeEC2Client(t, f).regionalEC2(pnRegion), "vpc-def", []string{"subnet-d1"})
	if err != nil || len(p.endpoints) != 1 || p.endpoints[0] != (pristineEndpoint{id: "vpce-s3", state: "failed"}) {
		t.Errorf("read %+v, %v", p.endpoints, err)
	}
}

// A default subnet has no route table association of its own: the warning
// says how to read the VPC's main route table too.
func TestWarningSuggestsTheMainRouteTable(t *testing.T) {
	c := exclusionVerdict(bpaWith(BPAModeBlockIngress), pristineTarget(), BPARemedies{})
	c.Blocked, c.Likely, c.Unknown = false, true, "vpc-def has VPC endpoints (vpce-1)"
	w := c.Warning()
	for _, want := range []string{
		"aws ec2 describe-route-tables --region us-west-2 --filters Name=association.subnet-id,Values=subnet-a\n",
		"aws ec2 describe-route-tables --region us-west-2 --filters Name=vpc-id,Values=vpc-def Name=association.main,Values=true\n",
		"the VPC's main route table", "every default subnet uses the main one",
	} {
		if !strings.Contains(w, want) {
			t.Errorf("the warning does not say %q:\n%s", want, w)
		}
	}
	if s := c.Summary(); !strings.Contains(s, "the VPC's main one") {
		t.Errorf("the summary does not name the main route table: %s", s)
	}
}

// A caller that cannot choose the subnet or drop the public IP is named
// only what it can do: an exclusion on the VPC, and its own ways out. The
// zero value keeps every remedy.
func TestBPARemediesFollowTheCaller(t *testing.T) {
	prev := BlockPublicAccessOverride
	BlockPublicAccessOverride = "--allow-block-public-access"
	t.Cleanup(func() { BlockPublicAccessOverride = prev })

	fixed := BPARemedies{NoSubnetChoice: true, PublicIPOnly: true}
	warm := BPARemedies{NoSubnetChoice: true, PublicIPOnly: true, Also: []string{"pass --no-warm, which launches no warm seed"}}
	verdicts := func(r BPARemedies) map[string]string {
		blocked := exclusionVerdict(bpaWith(BPAModeBlockBidirectional), pristineTarget(), r)
		likely := blocked
		likely.Blocked, likely.Likely, likely.Unknown = false, true, "vpc-def has VPC endpoints (vpce-1)"
		partial := exclusionVerdict(bpaWith(BPAModeBlockIngress, subnetExclusion(BPAExclusionAllowBidirectional, "subnet-b")), pristineTarget(), r)
		noVPC := exclusionVerdict(bpaWith(BPAModeBlockIngress), BPATarget{Region: bpaRegion, NoDefaultVPC: true}, r)
		return map[string]string{
			"refusal": blocked.Explain(), "warning": likely.Warning(), "summary": blocked.Summary(),
			"partly open": partial.Summary(), "no default VPC": noVPC.Summary(),
		}
	}
	const vpcCommand = "aws ec2 create-vpc-block-public-access-exclusion --region us-west-2 --vpc-id vpc-def --internet-gateway-exclusion-mode allow-bidirectional"
	for name, r := range map[string]BPARemedies{"fixed": fixed, "warm seed": warm} {
		for what, msg := range verdicts(r) {
			for _, never := range []string{"--subnet-id <", "--subnet-id subnet-", "launch into it", "--no-public-ip", "--bootstrap-egress",
				"NAT gateway's subnet has an exclusion", "VPC endpoints for s3 (gateway)", "LaunchConfig."} {
				if strings.Contains(msg, never) {
					t.Errorf("%s, %s: names %q, which its caller cannot do:\n%s", name, what, never, msg)
				}
			}
		}
		v := verdicts(r)
		for _, what := range []string{"refusal", "warning", "summary"} {
			if !strings.Contains(v[what], vpcCommand) {
				t.Errorf("%s, %s: does not ask for the VPC's exclusion:\n%s", name, what, v[what])
			}
			if hasWarm := strings.Contains(v[what], "--no-warm"); hasWarm != (name == "warm seed") {
				t.Errorf("%s, %s: names --no-warm = %v:\n%s", name, what, hasWarm, v[what])
			}
		}
		if !strings.Contains(v["refusal"], "this command cannot choose the subnet") || !strings.Contains(v["refusal"], "Pass --allow-block-public-access to launch anyway") {
			t.Errorf("%s: the refusal:\n%s", name, v["refusal"])
		}
	}
	all := verdicts(BPARemedies{})
	for what, want := range map[string]string{
		"refusal": "--no-public-ip --subnet-id <subnet-id>", "warning": "--no-public-ip with --bootstrap-egress proxy",
		"summary": "--no-public-ip --subnet-id <subnet-id>", "partly open": "so launch into it (--subnet-id subnet-b)",
		"no default VPC": "so pass --subnet-id <subnet-id>",
	} {
		if !strings.Contains(all[what], want) {
			t.Errorf("every remedy, %s: does not say %q:\n%s", what, want, all[what])
		}
	}
	if !strings.Contains(all["refusal"], "--subnet-id subnet-a --internet-gateway-exclusion-mode allow-bidirectional") {
		t.Errorf("every remedy: the refusal does not offer the subnet exclusion:\n%s", all["refusal"])
	}
	// Through the check: the LaunchConfig's remedies reach the message.
	cfg := LaunchConfig{Region: pnRegion, BlockPublicAccessRemedies: fixed}
	_, err := newFakeEC2Client(t, bpaFake(BPAModeBlockIngress)).PreflightBlockPublicAccess(context.Background(), &cfg, io.Discard)
	if !errors.Is(err, ErrBlockPublicAccess) || strings.Contains(err.Error(), "--no-public-ip") || !strings.Contains(err.Error(), "cannot choose the subnet") {
		t.Errorf("the check did not carry the caller's remedies: %v", err)
	}
}

// An allow-egress exclusion still being created never opens a public IP,
// so the refusal does not say to wait for it.
func TestPendingAllowEgressIsNotWorthWaitingFor(t *testing.T) {
	e := vpcExclusion(BPAExclusionAllowEgress, "vpc-def")
	e.State = "create-in-progress"
	msg := exclusionVerdict(bpaWith(BPAModeBlockIngress, e), pristineTarget(), BPARemedies{}).Explain()
	if strings.Contains(msg, "launch again once it is complete") || !strings.Contains(msg, "does not open a public IP's traffic once it is complete either") {
		t.Errorf("a pending allow-egress exclusion:\n%s", msg)
	}
	e.State = "update-in-progress" // may be changing its mode
	if msg := exclusionVerdict(bpaWith(BPAModeBlockIngress, e), pristineTarget(), BPARemedies{}).Explain(); !strings.Contains(msg, "launch again once it is complete") {
		t.Errorf("an allow-egress exclusion being updated:\n%s", msg)
	}
}

// The caller's account is read once per client: a refusal checked again,
// as Launch and each job array member do, makes no second STS call, so a
// throttle cannot turn it into a warning.
func TestNotPristineReadsTheCallerAccountOnce(t *testing.T) {
	f := bpaFake(BPAModeBlockIngress)
	c := newFakeEC2Client(t, f)
	for i := 0; i < 3; i++ {
		cfg := LaunchConfig{Region: pnRegion}
		if _, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, io.Discard); !errors.Is(err, ErrBlockPublicAccess) {
			t.Fatalf("check %d: %v, want the refusal", i, err)
		}
	}
	if n := countAction(f, "GetCallerIdentity"); n != 1 {
		t.Errorf("%d sts:GetCallerIdentity calls for three checks, want 1", n)
	}
}

// --allow-block-public-access prints the refusal without telling its
// reader to pass the flag it passed.
func TestOverrideDoesNotRepeatTheAdvice(t *testing.T) {
	prev := BlockPublicAccessOverride
	BlockPublicAccessOverride = "--allow-block-public-access"
	t.Cleanup(func() { BlockPublicAccessOverride = prev })
	var out bytes.Buffer
	cfg := LaunchConfig{Region: pnRegion, AllowBlockPublicAccess: true}
	if _, err := newFakeEC2Client(t, bpaFake(BPAModeBlockIngress)).PreflightBlockPublicAccess(context.Background(), &cfg, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Contains(got, "to launch anyway") || !strings.Contains(got, "Launching anyway (--allow-block-public-access)") ||
		!strings.Contains(got, "Ask the account owner for one of") || !strings.Contains(got, BlockPublicAccessDocURL) {
		t.Errorf("the escaped refusal:\n%s", got)
	}
	if got := exclusionVerdict(bpaWith(BPAModeBlockIngress), pristineTarget(), BPARemedies{}).Explain(); !strings.Contains(got, "Pass --allow-block-public-access to launch anyway") {
		t.Errorf("the refusal itself lost the advice:\n%s", got)
	}
}

// #1702 review: a multi-EFA launch naming no subnet lands in SubnetInAZ's
// choice. That is spawn's pick, not the caller's, so an exclusion on another
// default subnet (one the caller could launch into) leaves it a warning,
// where the same launch pinned by the caller is refused.
func TestASubnetSpawnChoseCountsOtherSubnetsExclusions(t *testing.T) {
	world := func() *fakeEC2 {
		f := bpaFake(BPAModeBlockIngress)
		f.subnets = append(f.subnets, fakeSubnet{id: "subnet-d2", vpc: "vpc-def", az: "us-west-2b", free: 100})
		f.bpaExclusionsXML = bpaExclusionXML("exclusion-d2", "arn:aws:ec2:us-west-2:123456789012:subnet/subnet-d2", BPAExclusionAllowBidirectional, "create-complete")
		return f
	}
	efa := LaunchConfig{Region: pnRegion, AvailabilityZone: "us-west-2a", VPCID: "vpc-def", EFAEnabled: true, EFAInterfaces: 2, AMI: "ami-0123456789abcdef0"}
	check, err := newFakeEC2Client(t, world()).PreflightBlockPublicAccess(context.Background(), &efa, io.Discard)
	if err != nil || !check.Likely || !check.Target.chosen || !strings.Contains(check.Unknown, "exclusion-d2") {
		t.Errorf("spawn's choice, another subnet excluded: %+v, %v; want a warning naming the exclusion", check, err)
	}
	pinned := LaunchConfig{Region: pnRegion, SubnetID: "subnet-d1"}
	if _, err := newFakeEC2Client(t, world()).PreflightBlockPublicAccess(context.Background(), &pinned, io.Discard); !errors.Is(err, ErrBlockPublicAccess) {
		t.Errorf("the caller's own pin, another subnet excluded: %v; want the refusal", err)
	}
}

// #1702 review: the account is kept only when STS gave it. IMDS's fallback is
// the host's account, which need not be the credentials', so it is asked
// again next time.
func TestAccountIDCachedKeepsOnlySTSAnswers(t *testing.T) {
	prev := imdsIdentity
	imdsIdentity = func(context.Context) (imds.InstanceIdentityDocument, error) {
		return imds.InstanceIdentityDocument{AccountID: "999999999999"}, nil
	}
	t.Cleanup(func() { imdsIdentity = prev })
	f := &fakeEC2{stsDenied: true}
	c := newFakeEC2Client(t, f)
	for i := 0; i < 2; i++ {
		if id, err := c.accountIDCached(context.Background()); err != nil || id != "999999999999" {
			t.Fatalf("IMDS fallback: %q, %v", id, err)
		}
	}
	if n := countAction(f, "GetCallerIdentity"); n != 2 {
		t.Errorf("%d STS calls for two reads answered by IMDS, want 2: the host's account was kept", n)
	}
	f = &fakeEC2{}
	c = newFakeEC2Client(t, f)
	for i := 0; i < 2; i++ {
		if id, err := c.accountIDCached(context.Background()); err != nil || id != "123456789012" {
			t.Fatalf("STS: %q, %v", id, err)
		}
	}
	if n := countAction(f, "GetCallerIdentity"); n != 1 {
		t.Errorf("%d STS calls for two reads STS answered, want 1", n)
	}
}

// #1702 review: a subnet the CLI's resolvers chose (useSubnetChoice sets
// SubnetChosen) is spawn's choice too, though SubnetID is set before the
// check: an exclusion on another default subnet leaves it a warning.
func TestASubnetTheCLIChoseCountsOtherSubnetsExclusions(t *testing.T) {
	f := bpaFake(BPAModeBlockIngress)
	f.subnets = append(f.subnets, fakeSubnet{id: "subnet-d2", vpc: "vpc-def", az: "us-west-2b", free: 100})
	f.bpaExclusionsXML = bpaExclusionXML("exclusion-d2", "arn:aws:ec2:us-west-2:123456789012:subnet/subnet-d2", BPAExclusionAllowBidirectional, "create-complete")
	cfg := LaunchConfig{Region: pnRegion, SubnetID: "subnet-d1", SubnetChosen: true}
	check, err := newFakeEC2Client(t, f).PreflightBlockPublicAccess(context.Background(), &cfg, io.Discard)
	if err != nil || !check.Likely || !check.Target.chosen {
		t.Errorf("a subnet the CLI chose, another excluded: %+v, %v; want a warning", check, err)
	}
}
