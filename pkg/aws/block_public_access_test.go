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
func TestCheckPublicIPLaunchRefusesBlockIngressWithNoExclusion(t *testing.T) {
	c := CheckPublicIPLaunch(bpaWith(BPAModeBlockIngress), defaultTarget("subnet-a", "subnet-b"))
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
		"spawn#1695",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal does not say %q:\n%s", want, msg)
		}
	}
}

func TestCheckPublicIPLaunch(t *testing.T) {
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
		got := CheckPublicIPLaunch(c.bpa, c.target)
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
	blocked := CheckPublicIPLaunch(bpaWith(BPAModeBlockIngress), defaultTarget("subnet-a"))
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
	open := CheckPublicIPLaunch(bpaWith(BPAModeBlockIngress, vpcExclusion(BPAExclusionAllowBidirectional, "vpc-def")), defaultTarget("subnet-a"))
	if got := open.Summary(); !strings.Contains(got, "VPC vpc-def is excluded (allow-bidirectional, exclusion-vpc-def)") {
		t.Errorf("summary of an excluded VPC = %q", got)
	}
	if got := CheckPublicIPLaunch(bpaWith(BPAModeOff), defaultTarget("subnet-a")).Summary(); got != "off in us-west-2" {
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
// block-ingress is refused before RunInstances, naming the default VPC and
// its subnet; so is a pinned subnet, naming it and its VPC.
func TestLaunch_RefusesAPublicIPLaunchUnderBlockIngress(t *testing.T) {
	f := bpaFake(BPAModeBlockIngress)
	err := launchBPA(t, f, LaunchConfig{})
	if !errors.Is(err, ErrBlockPublicAccess) {
		t.Fatalf("err = %v, want ErrBlockPublicAccess", err)
	}
	for _, want := range []string{"vpc-def", "subnet-d1", "block-ingress", "LaunchConfig.AllowBlockPublicAccess"} {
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
	err = launchBPA(t, f, LaunchConfig{SubnetID: "subnet-1"})
	if !errors.Is(err, ErrBlockPublicAccess) || !strings.Contains(err.Error(), "subnet subnet-1 in vpc-1") ||
		!strings.Contains(err.Error(), "--subnet-id subnet-1 --internet-gateway-exclusion-mode allow-bidirectional") ||
		!strings.Contains(err.Error(), "--vpc-id vpc-1 --internet-gateway-exclusion-mode allow-bidirectional") ||
		!strings.Contains(err.Error(), "subnet subnet-1's route table rtb-1 sends 0.0.0.0/0 to internet gateway igw-1") {
		t.Errorf("pinned refusal: %v", err)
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
		check, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, nil, &out)
		if err != nil || check.Blocked {
			t.Fatalf("a denied read refused the launch: %+v, %v", check, err)
		}
	}
	if n := strings.Count(out.String(), "could not check VPC Block Public Access in us-west-2"); n != 1 {
		t.Errorf("the warning was printed %d times, want once:\n%s", n, out.String())
	}

	c = newFakeEC2Client(t, bpaFake(BPAModeBlockIngress))
	out.Reset()
	cfg := LaunchConfig{Region: pnRegion, SubnetID: "subnet-1", AllowBlockPublicAccess: true}
	if _, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, nil, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Launching anyway (LaunchConfig.AllowBlockPublicAccess)") || !strings.Contains(out.String(), "subnet-1") {
		t.Errorf("the escaped refusal was not printed:\n%s", out.String())
	}

	// A --no-public-ip launch is the subnet check's, not this one's.
	f := bpaFake(BPAModeBlockIngress)
	c = newFakeEC2Client(t, f)
	cfg = LaunchConfig{Region: pnRegion, SubnetID: "subnet-1", NoPublicIP: true}
	if _, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, nil, io.Discard); err != nil || len(f.actions()) != 0 {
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
		if _, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, nil, &out); err != nil {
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

// What BPA blocks of a private subnet's ways out: a NAT gateway only under
// block-bidirectional without an exclusion, a NAT instance and the egress
// proxy (both a public IP through the internet gateway) under either mode
// without allow-bidirectional. VPC endpoints never.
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
		unknown := applyBlockPublicAccess(&n, c.bpa)
		if (n.NATBlocked != "") != c.natBlocked || (n.EgressProxyBlocked != "") != c.pxy || (len(unknown) > 0) != c.unknown {
			t.Errorf("%s: NATBlocked=%q EgressProxyBlocked=%q unknown=%v", c.name, n.NATBlocked, n.EgressProxyBlocked, unknown)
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
	if u := applyBlockPublicAccess(&n, bpaWith(BPAModeBlockIngress, subnetExclusion(BPAExclusionAllowBidirectional, "subnet-pb"))); len(u) != 0 {
		t.Errorf("a partly excluded VPC is a certain verdict now, warned %v", u)
	}
	if len(n.PublicSubnets) != 1 || n.PublicSubnets[0].SubnetID != "subnet-pb" || n.EgressProxyBlocked != "" {
		t.Errorf("public subnets = %+v (blocked %q), want only the excluded subnet-pb", n.PublicSubnets, n.EgressProxyBlocked)
	}
	all := fullPrivateNetwork()
	all.PublicSubnets = public
	applyBlockPublicAccess(&all, bpaWith(BPAModeBlockIngress, vpcExclusion(BPAExclusionAllowBidirectional, "vpc-1")))
	if len(all.PublicSubnets) != 2 {
		t.Errorf("an excluded VPC narrowed its public subnets: %+v", all.PublicSubnets)
	}
}

// A NAT route BPA blocks is no way out, so the check falls back to the VPC
// endpoints, which BPA does not block: with all of them the launch is met;
// without them the missing services say the NAT gateway is blocked.
func TestCheckPrivateNetworkWithABlockedNAT(t *testing.T) {
	n := fullPrivateNetwork()
	n.NATGatewayID = "nat-1"
	n.NATBlocked = "VPC Block Public Access (block-bidirectional) blocks NAT gateway traffic"
	if c := CheckPrivateNetwork(n, privateCfg, nil); !c.OK() {
		t.Errorf("every endpoint present, NAT blocked: missing %v", c.Missing)
	}
	if n.hasWayOut() {
		t.Error("a blocked NAT route counts as a way out")
	}
	bare := PrivateNetwork{Region: pnRegion, SubnetID: "subnet-1", VPCID: "vpc-1", RouteTableID: "rtb-1", NATGatewayID: "nat-1", NATBlocked: n.NATBlocked}
	c := CheckPrivateNetwork(bare, privateCfg, nil)
	if c.OK() || !strings.Contains(strings.Join(c.Missing, "\n"), "0.0.0.0/0 goes to NAT gateway nat-1, but VPC Block Public Access") {
		t.Errorf("no endpoints, NAT blocked: %v", c.Missing)
	}
	// The egress proxy BPA blocks is not offered.
	proxied := fullPrivateNetwork()
	proxied.PublicSubnets = []PublicSubnet{{SubnetID: "subnet-pa"}}
	proxied.EgressProxyBlocked = "VPC Block Public Access (block-ingress) blocks the spawn egress proxy"
	cfg := privateCfg
	cfg.BootstrapEgress = BootstrapEgressProxy
	c = CheckPrivateNetwork(proxied, cfg, []string{"the MPI bootstrap's EFA installer download (efa-installer.amazonaws.com)"})
	if c.OK() || len(c.ViaEgressProxy) != 0 || !strings.Contains(strings.Join(c.Missing, "\n"), "blocks the spawn egress proxy") {
		t.Errorf("a blocked proxy: met %v via proxy %v missing %v", c.Met, c.ViaEgressProxy, c.Missing)
	}
	if c.proxyWouldServe() {
		t.Error("a blocked proxy is still offered as the remedy")
	}
}

// Through the subnet check: block-bidirectional blocks a NAT gateway with no
// exclusion, so a subnet with only a NAT route is refused, naming BPA and the
// exclusion that would let the NAT gateway out; block-ingress lets it
// through.
func TestPreflightNoPublicIPUnderBlockPublicAccess(t *testing.T) {
	f := privateFake("", natRouteXML)
	f.bpaMode = BPAModeBlockBidirectional
	c := newFakeEC2Client(t, f)
	cfg := privateCfg
	_, err := c.PreflightNoPublicIP(context.Background(), &cfg, nil, io.Discard)
	if !errors.Is(err, ErrPrivateNetworkIncomplete) || !errors.Is(err, ErrBlockPublicAccess) {
		t.Fatalf("err = %v, want the subnet refusal and ErrBlockPublicAccess", err)
	}
	for _, want := range []string{"nat-1", "block-bidirectional", "--internet-gateway-exclusion-mode allow-egress",
		"weakens the control", "set LaunchConfig.AllowBlockPublicAccess", BlockPublicAccessDocURL} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal does not say %q:\n%v", want, err)
		}
	}

	f = privateFake("", natRouteXML)
	f.bpaMode = BPAModeBlockIngress
	c = newFakeEC2Client(t, f)
	cfg = privateCfg
	if _, err := c.PreflightNoPublicIP(context.Background(), &cfg, nil, io.Discard); err != nil {
		t.Errorf("block-ingress refused a NAT gateway: %v", err)
	}

	// --allow-block-public-access: the NAT route is trusted, and what BPA
	// blocks is printed.
	f = privateFake("", natRouteXML)
	f.bpaMode = BPAModeBlockBidirectional
	c = newFakeEC2Client(t, f)
	cfg = privateCfg
	cfg.AllowBlockPublicAccess = true
	var out bytes.Buffer
	if _, err := c.PreflightNoPublicIP(context.Background(), &cfg, nil, &out); err != nil {
		t.Errorf("--allow-block-public-access still refused: %v", err)
	}
	if !strings.Contains(out.String(), "launching anyway (LaunchConfig.AllowBlockPublicAccess)") {
		t.Errorf("nothing printed:\n%s", out.String())
	}

	// A failed read leaves the NAT route trusted, with a warning.
	f = privateFake("", natRouteXML)
	f.bpaDenied = true
	c = newFakeEC2Client(t, f)
	cfg = privateCfg
	out.Reset()
	if _, err := c.PreflightNoPublicIP(context.Background(), &cfg, nil, &out); err != nil {
		t.Errorf("a denied BPA read refused: %v", err)
	}
	if !strings.Contains(out.String(), "could not check VPC Block Public Access") {
		t.Errorf("no warning:\n%s", out.String())
	}
}

// A refusal for a reason BPA has no part in does not blame BPA: a blocked
// egress proxy is named only when a need it would have served is missing.
func TestNoPublicIPRefusalNamesBPAOnlyWhenItMatters(t *testing.T) {
	n := PrivateNetwork{Region: pnRegion, SubnetID: "subnet-1", VPCID: "vpc-1", RouteTableID: "rtb-1",
		PublicSubnets: []PublicSubnet{{SubnetID: "subnet-pa"}}, EgressProxyBlocked: "VPC Block Public Access (block-ingress) blocks the spawn egress proxy"}
	if got := CheckPrivateNetwork(n, privateCfg, nil).blockedByBPA(); got.blockedByBPA() {
		t.Errorf("no endpoints, no internet need: the refusal blames BPA (%+v)", got)
	}
	cfg := privateCfg
	cfg.BootstrapEgress = BootstrapEgressProxy
	full := fullPrivateNetwork()
	full.PublicSubnets, full.EgressProxyBlocked = n.PublicSubnets, n.EgressProxyBlocked
	got := CheckPrivateNetwork(full, cfg, []string{"the MPI bootstrap's EFA installer download (efa-installer.amazonaws.com)"}).blockedByBPA()
	if got.EgressProxyBlocked == "" {
		t.Error("a need only the proxy serves is missing because BPA blocks the proxy, and the refusal does not say so")
	}
	if ok := CheckPrivateNetwork(fullPrivateNetwork(), privateCfg, nil).blockedByBPA(); ok.blockedByBPA() {
		t.Error("a check that passed blames BPA")
	}
}

// The remedies for a --no-public-ip launch name the exclusion for what BPA
// blocks: a NAT instance's subnet, a public subnet for the egress proxy, and
// none at all where a declarative policy disallows exclusions.
func TestPrivateRemedies(t *testing.T) {
	inst := PrivateNetwork{VPCID: "vpc-1", NATInstanceID: "i-nat", NATInstanceSubnetID: "subnet-pub", NATBlocked: "blocked"}
	got := privateRemedies(inst, bpaWith(BPAModeBlockIngress))
	for _, want := range []string{"NAT instance i-nat's subnet", "--subnet-id subnet-pub --internet-gateway-exclusion-mode allow-bidirectional",
		"a route to a NAT gateway: block-ingress lets NAT gateway traffic through", "VPC endpoints", "weakens the control"} {
		if !strings.Contains(got, want) {
			t.Errorf("NAT instance remedies do not say %q:\n%s", want, got)
		}
	}
	if w := blockedWaysOut(inst); w != "NAT instance i-nat" {
		t.Errorf("blockedWaysOut = %q", w)
	}
	proxy := PrivateNetwork{VPCID: "vpc-1", PublicSubnets: []PublicSubnet{{SubnetID: "subnet-pa"}}, EgressProxyBlocked: "blocked"}
	got = privateRemedies(proxy, bpaWith(BPAModeBlockIngress))
	if !strings.Contains(got, "for the egress proxy") || !strings.Contains(got, "--subnet-id subnet-pa --internet-gateway-exclusion-mode allow-bidirectional") ||
		!strings.Contains(got, "allow-egress is not enough") {
		t.Errorf("proxy remedies:\n%s", got)
	}
	if w := blockedWaysOut(proxy); w != "the spawn egress proxy" {
		t.Errorf("blockedWaysOut = %q", w)
	}
	notAllowed := bpaWith(BPAModeBlockBidirectional)
	notAllowed.ExclusionsAllowed, notAllowed.ManagedBy = "not-allowed", "declarative-policy"
	got = privateRemedies(PrivateNetwork{VPCID: "vpc-1", NATGatewayID: "nat-1", NATBlocked: "blocked"}, notAllowed)
	if !strings.Contains(got, "declarative policy does not allow") || strings.Contains(got, "create-vpc-block-public-access-exclusion") ||
		!strings.Contains(got, "set by an AWS Organizations declarative policy; exclusions not allowed") {
		t.Errorf("remedies where exclusions are not allowed:\n%s", got)
	}
}

// The one-line verdict for each case doctor can print.
func TestBPACheckSummaryCases(t *testing.T) {
	if s := CheckPublicIPLaunch(bpaWith("block-everything"), pinnedTarget()).Summary(); !strings.Contains(s, "spawn cannot tell") {
		t.Errorf("unknown mode: %s", s)
	}
	notAllowed := bpaWith(BPAModeBlockBidirectional)
	notAllowed.ExclusionsAllowed = "not-allowed"
	s := CheckPublicIPLaunch(notAllowed, defaultTarget("subnet-a")).Summary()
	for _, want := range []string{"exclusions not allowed", "Exclusions are not allowed here", "allow-egress exclusion"} {
		if !strings.Contains(s, want) {
			t.Errorf("summary where exclusions are not allowed does not say %q: %s", want, s)
		}
	}
	partial := CheckPublicIPLaunch(bpaWith(BPAModeBlockIngress, subnetExclusion(BPAExclusionAllowBidirectional, "subnet-b")), defaultTarget("subnet-a", "subnet-b"))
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

// Finding 1: a public-IP launch pinned to a private subnet whose 0.0.0.0/0
// goes to a NAT gateway leaves through the NAT gateway, which block-ingress
// lets through: it is not refused. Under block-bidirectional the NAT gateway
// is blocked too, unless its own subnet (read with DescribeNatGateways) is
// excluded. A subnet whose VPC endpoints serve every need is not refused
// either, unless a need only the internet serves (DNS registration) remains.
// A route spawn cannot read is unknown, not blocked.
func TestPublicIPLaunchIntoASubnetWithAnotherWayOut(t *testing.T) {
	natSubnetExcluded := bpaExclusionXML("exclusion-nat", "arn:aws:ec2:us-west-2:123456789012:subnet/subnet-nat", BPAExclusionAllowEgress, "create-complete")
	cases := []struct {
		name        string
		endpoints   string
		route       string
		mode        string
		exclusions  string
		natSubnet   string
		routeDenied bool
		dns         string
		refused     bool
		wantInErr   []string
		wantOut     string
	}{
		{name: "NAT gateway, block-ingress", route: natRouteXML, mode: BPAModeBlockIngress, wantOut: "through NAT gateway nat-1"},
		// #1691 third review: the route is not to an internet gateway, so
		// not certain: warned, naming the blocked NAT gateway.
		{name: "NAT gateway, block-bidirectional, no exclusion", route: natRouteXML, mode: BPAModeBlockBidirectional, natSubnet: "subnet-nat",
			wantOut: "sends 0.0.0.0/0 to NAT gateway nat-1, and VPC Block Public Access (block-bidirectional) blocks NAT gateway traffic"},
		{name: "NAT gateway, block-bidirectional, its subnet allow-egress", route: natRouteXML, mode: BPAModeBlockBidirectional,
			natSubnet: "subnet-nat", exclusions: natSubnetExcluded, wantOut: "through NAT gateway nat-1"},
		{name: "public subnet, every VPC endpoint", endpoints: allEndpointsXML(), route: igwRouteXML, mode: BPAModeBlockIngress, wantOut: "s3: gateway endpoint vpce-s3"},
		{name: "public subnet, every VPC endpoint, DNS registration", endpoints: allEndpointsXML(), route: igwRouteXML, mode: BPAModeBlockIngress,
			dns: "box", refused: true, wantInErr: []string{"no VPC endpoint serves internet"}},
		// #1691 third review: an unread route is not certain: warned.
		{name: "public subnet, route unreadable", route: igwRouteXML, mode: BPAModeBlockIngress, routeDenied: true,
			wantOut: "the route of subnet subnet-1 could not be read"},
	}
	for _, c := range cases {
		f := privateFake(c.endpoints, c.route)
		f.bpaMode, f.bpaExclusionsXML, f.natGatewaySubnet, f.routeDenied = c.mode, c.exclusions, c.natSubnet, c.routeDenied
		cl := newFakeEC2Client(t, f)
		var out bytes.Buffer
		cfg := LaunchConfig{Region: pnRegion, SubnetID: "subnet-1", AMI: "ami-0123456789abcdef0", DNSName: c.dns}
		_, err := cl.PreflightBlockPublicAccess(context.Background(), &cfg, nil, &out)
		if c.refused != errors.Is(err, ErrBlockPublicAccess) {
			t.Errorf("%s: err = %v, want refused=%v (printed %q)", c.name, err, c.refused, out.String())
			continue
		}
		for _, want := range c.wantInErr {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: refusal does not say %q:\n%v", c.name, want, err)
			}
		}
		if c.wantOut != "" && !strings.Contains(out.String(), c.wantOut) {
			t.Errorf("%s: printed %q, want it to say %q", c.name, out.String(), c.wantOut)
		}
	}
}

// Finding 4: what spawn cannot rule out is held to the target VPC. A subnet
// exclusion on another VPC's subnet does not turn a certain refusal into a
// warning; one whose subnet's VPC is unread, or is the target's, still does.
func TestExclusionGuessesStayInTheTargetVPC(t *testing.T) {
	unlisted := BPATarget{Region: bpaRegion, VPCID: "vpc-def", Unread: "the default subnets of vpc-def (denied)"}
	for _, c := range []struct {
		subnetVPC string
		unknown   bool
	}{{"vpc-other", false}, {"", true}, {"vpc-def", true}} {
		e := subnetExclusion(BPAExclusionAllowBidirectional, "subnet-9")
		e.SubnetVPCID = c.subnetVPC
		got := CheckPublicIPLaunch(bpaWith(BPAModeBlockIngress, e), unlisted)
		if (got.Unknown != "") != c.unknown || got.Blocked == c.unknown {
			t.Errorf("a subnet exclusion in %q: blocked=%v unknown=%q, want unknown=%v", c.subnetVPC, got.Blocked, got.Unknown, c.unknown)
		}
	}
	// A NAT gateway whose subnet is known is judged by that subnet alone.
	n := fullPrivateNetwork()
	n.NATGatewayID, n.NATGatewaySubnetID = "nat-1", "subnet-nat"
	other := subnetExclusion(BPAExclusionAllowEgress, "subnet-other")
	other.SubnetVPCID = "vpc-1"
	if u := applyBlockPublicAccess(&n, bpaWith(BPAModeBlockBidirectional, other)); len(u) != 0 || n.NATBlocked == "" {
		t.Errorf("NAT gateway in subnet-nat, an exclusion on subnet-other: blocked %q, unknown %v; want a certain block", n.NATBlocked, u)
	}
	unread := fullPrivateNetwork()
	unread.NATGatewayID = "nat-1"
	elsewhere := subnetExclusion(BPAExclusionAllowEgress, "subnet-x")
	elsewhere.SubnetVPCID = "vpc-other"
	if u := applyBlockPublicAccess(&unread, bpaWith(BPAModeBlockBidirectional, elsewhere)); len(u) != 0 || unread.NATBlocked == "" {
		t.Errorf("NAT gateway subnet unread, the only exclusion in another VPC: blocked %q, unknown %v; want a certain block", unread.NATBlocked, u)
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
	if c := CheckPublicIPLaunch(bpaWith(BPAModeBlockIngress), tgt); c.Blocked || c.Unknown != "" {
		t.Errorf("no default subnet reported as %+v", c)
	}
}

// Finding 2: the refusal names the override its reader can use: the
// LaunchConfig field for a Go caller, the flag for the CLI, which sets the
// hint at startup.
func TestExplainNamesTheOverrideForItsCaller(t *testing.T) {
	c := CheckPublicIPLaunch(bpaWith(BPAModeBlockIngress), pinnedTarget())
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
// SubnetInAZ's choice in its VPC, not a default subnet EC2 picks. Judged
// there in both directions: an exclusion on the chosen subnet passes (it was
// refused for the default VPC's), and one on the default VPC alone refuses
// (it passed).
func TestMultiEFALaunchIsJudgedWhereItLands(t *testing.T) {
	efa := LaunchConfig{Region: pnRegion, AvailabilityZone: "us-west-2a", VPCID: "vpc-1", EFAEnabled: true, EFAInterfaces: 2, AMI: "ami-0123456789abcdef0"}
	cases := []struct {
		name      string
		exclusion string
		refused   bool
	}{
		{"the chosen subnet excluded", bpaExclusionXML("exclusion-1", "arn:aws:ec2:us-west-2:123456789012:subnet/subnet-1", BPAExclusionAllowBidirectional, "create-complete"), false},
		{"only the default VPC excluded", bpaExclusionXML("exclusion-2", "arn:aws:ec2:us-west-2:123456789012:vpc/vpc-def", BPAExclusionAllowBidirectional, "create-complete"), true},
	}
	for _, c := range cases {
		f := bpaFake(BPAModeBlockIngress)
		f.bpaExclusionsXML = c.exclusion
		cl := newFakeEC2Client(t, f)
		cfg := efa
		_, err := cl.PreflightBlockPublicAccess(context.Background(), &cfg, nil, io.Discard)
		if errors.Is(err, ErrBlockPublicAccess) != c.refused {
			t.Errorf("%s: err = %v, want refused=%v", c.name, err, c.refused)
		}
		if c.refused && (err == nil || !strings.Contains(err.Error(), "subnet subnet-1 in vpc-1")) {
			t.Errorf("%s: the refusal does not name the chosen subnet: %v", c.name, err)
		}
		if cfg.SubnetID != "" {
			t.Errorf("%s: the check pinned the caller's config (%s); the EFA layout does that", c.name, cfg.SubnetID)
		}
	}
}

// Finding 3: --allow-block-public-access leaves the NAT route and the proxy
// unmarked, but still offers the proxy only the excluded public subnets.
func TestOverrideStillNarrowsTheProxySubnets(t *testing.T) {
	f := bpaFake(BPAModeBlockIngress)
	f.bpaExclusionsXML = bpaExclusionXML("exclusion-pb", "arn:aws:ec2:us-west-2:123456789012:subnet/subnet-pb", BPAExclusionAllowBidirectional, "create-complete")
	c := newFakeEC2Client(t, f)
	n := fullPrivateNetwork()
	n.PublicSubnets = []PublicSubnet{{SubnetID: "subnet-pa"}, {SubnetID: "subnet-pb"}}
	c.reportBlockPublicAccess(context.Background(), LaunchConfig{Region: pnRegion, NoPublicIP: true, AllowBlockPublicAccess: true}, &n, io.Discard)
	if len(n.PublicSubnets) != 1 || n.PublicSubnets[0].SubnetID != "subnet-pb" || n.NATBlocked != "" || n.EgressProxyBlocked != "" {
		t.Errorf("network = %+v, want only subnet-pb offered and nothing marked blocked", n)
	}
	none := fullPrivateNetwork()
	none.PublicSubnets = []PublicSubnet{{SubnetID: "subnet-pa"}}
	var out bytes.Buffer
	c.reportBlockPublicAccess(context.Background(), LaunchConfig{Region: pnRegion, NoPublicIP: true, AllowBlockPublicAccess: true}, &none, &out)
	if none.EgressProxyBlocked != "" || len(none.PublicSubnets) != 1 || !strings.Contains(out.String(), "blocks the spawn egress proxy") {
		t.Errorf("no public subnet excluded, overridden: %+v, printed %q", none, out.String())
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
	check, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, nil, &out)
	if err != nil || check.Blocked || !check.Target.NoDefaultSubnet {
		t.Fatalf("check = %+v, %v", check, err)
	}
	if got := out.String(); strings.Contains(got, "is open") || strings.Contains(got, "✓") || !strings.HasPrefix(got, "⚠️  VPC Block Public Access") ||
		!strings.Contains(got, "has no default subnet in us-west-2d") ||
		!strings.Contains(got, "LaunchConfig.SubnetID <subnet-id>") {
		t.Errorf("printed %q", got)
	}
	noVPC := CheckPublicIPLaunch(bpaWith(BPAModeBlockIngress), BPATarget{Region: bpaRegion, NoDefaultVPC: true})
	if s := noVPC.Summary(); strings.Contains(s, "is open") || !strings.Contains(s, "no default VPC") {
		t.Errorf("no default VPC: %q", s)
	}
}

// --- the #1691 third review: refuse only when certain ---

// TestBPARefusesOnlyWhenCertain walks the decision matrix for an instance
// with a public IP in a pinned subnet: BPA's mode, an exclusion on the
// subnet, the subnet's 0.0.0.0/0 route and whether the image is known. A
// refusal only where BPA blocks, nothing opens the subnet, its route goes to
// an internet gateway and nothing BPA allows gets it out; a warning wherever
// spawn cannot be certain; a pass where it gets out.
func TestBPARefusesOnlyWhenCertain(t *testing.T) {
	base := PrivateNetwork{Region: bpaRegion, SubnetID: "subnet-1", VPCID: "vpc-1", AvailabilityZone: "us-west-2a", RouteTableID: "rtb-1"}
	routes := map[string]PrivateNetwork{}
	igw := base
	igw.InternetGatewayID, igw.DefaultRoute = "igw-1", "internet gateway igw-1"
	routes["igw"] = igw
	endpoints := fullPrivateNetwork()
	endpoints.InternetGatewayID, endpoints.DefaultRoute = "igw-1", "internet gateway igw-1"
	routes["igw+endpoints"] = endpoints
	nat := base
	nat.NATGatewayID, nat.NATGatewaySubnetID = "nat-1", "subnet-nat"
	routes["nat"] = nat
	for name, desc := range map[string]string{"tgw": "transit gateway tgw-1", "vgw": "virtual private gateway vgw-1", "pcx": "VPC peering connection pcx-1", "none": ""} {
		r := base
		r.DefaultRoute = desc
		routes[name] = r
	}

	const refuse, warn, pass = "refuse", "warn", "pass"
	outcome := func(mode, exclusion, route string, amiKnown bool) string {
		var ex []BPAExclusion
		if exclusion != "" {
			ex = append(ex, subnetExclusion(exclusion, "subnet-1"))
		}
		b := bpaWith(mode, ex...)
		check := CheckPublicIPLaunch(b, pinnedTarget())
		if check.Blocked {
			var readErr error
			n := routes[route]
			if route == "unread" {
				readErr = errors.New("UnauthorizedOperation")
			}
			check = confirmBlocked(check, []subnetVerdict{judgeSubnet("subnet-1", n, readErr, b, LaunchConfig{Region: bpaRegion}, nil, "", amiKnown)})
		}
		switch {
		case check.Blocked:
			return refuse
		case check.Unknown != "":
			return warn
		}
		return pass
	}
	want := func(mode, exclusion, route string, amiKnown bool) string {
		switch {
		case mode == BPAModeOff, exclusion == BPAExclusionAllowBidirectional:
			return pass
		case route == "igw":
			return refuse
		case route == "igw+endpoints" && amiKnown:
			return pass
		case route == "nat" && mode == BPAModeBlockIngress:
			return pass // block-ingress lets a NAT gateway through
		}
		// A NAT gateway BPA blocks, a route to anything but an internet
		// gateway, an unread route, an image spawn could not check: warn.
		return warn
	}
	n := 0
	for _, mode := range []string{BPAModeOff, BPAModeBlockIngress, BPAModeBlockBidirectional} {
		for _, exclusion := range []string{"", BPAExclusionAllowEgress, BPAExclusionAllowBidirectional} {
			for _, route := range []string{"igw", "igw+endpoints", "nat", "tgw", "vgw", "pcx", "none", "unread"} {
				for _, amiKnown := range []bool{true, false} {
					n++
					if got, w := outcome(mode, exclusion, route, amiKnown), want(mode, exclusion, route, amiKnown); got != w {
						t.Errorf("mode %s, exclusion %q, route %s, image known %v: %s, want %s", mode, exclusion, route, amiKnown, got, w)
					}
				}
			}
		}
	}
	if n != 144 {
		t.Fatalf("walked %d cases", n)
	}
}

// Several subnets EC2 picks among: refused only when every one is certain;
// one that gets out beside one that does not is a warning naming it.
func TestConfirmBlockedAcrossSubnets(t *testing.T) {
	blocked := BPACheck{BPA: bpaWith(BPAModeBlockIngress), Target: defaultTarget("subnet-a", "subnet-b"), Blocked: true}
	certain := func(s string) subnetVerdict { return subnetVerdict{subnet: s, certain: true, route: "igw"} }
	served := func(s string) subnetVerdict { return subnetVerdict{subnet: s, wayOut: "NAT gateway nat-1"} }
	if c := confirmBlocked(blocked, []subnetVerdict{certain("subnet-a"), certain("subnet-b")}); !c.Blocked {
		t.Errorf("every subnet certain: %+v, want refused", c)
	}
	if c := confirmBlocked(blocked, []subnetVerdict{certain("subnet-a"), served("subnet-b")}); c.Blocked || !strings.Contains(c.Unknown, "subnet-b gets out") {
		t.Errorf("one subnet gets out: %+v, want a warning naming it", c)
	}
	if c := confirmBlocked(blocked, []subnetVerdict{served("subnet-a"), served("subnet-b")}); c.Blocked || c.Unknown != "" || c.WayOut == "" {
		t.Errorf("every subnet gets out: %+v, want a pass", c)
	}
	if c := confirmBlocked(blocked, nil); c.Blocked || c.Unknown == "" {
		t.Errorf("no subnet listed: %+v, want a warning", c)
	}
}

// Finding 1 on the wire: a pinned subnet whose 0.0.0.0/0 goes to a transit
// gateway, a virtual private gateway or a peering connection is not refused.
func TestLaunchWithAnotherRouteIsNotRefused(t *testing.T) {
	for _, route := range []string{
		`<item><destinationCidrBlock>0.0.0.0/0</destinationCidrBlock><transitGatewayId>tgw-1</transitGatewayId><state>active</state></item>`,
		`<item><destinationCidrBlock>0.0.0.0/0</destinationCidrBlock><gatewayId>vgw-1</gatewayId><state>active</state></item>`,
		`<item><destinationCidrBlock>0.0.0.0/0</destinationCidrBlock><vpcPeeringConnectionId>pcx-1</vpcPeeringConnectionId><state>active</state></item>`,
	} {
		f := privateFake("", route)
		f.bpaMode = BPAModeBlockIngress
		c := newFakeEC2Client(t, f)
		var out bytes.Buffer
		cfg := LaunchConfig{Region: pnRegion, SubnetID: "subnet-1", AMI: "ami-0123456789abcdef0"}
		if _, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, nil, &out); err != nil {
			t.Errorf("route %s: refused: %v", route, err)
		}
		if !strings.Contains(out.String(), "not to an internet gateway") {
			t.Errorf("route %s: printed %q, want a warning", route, out.String())
		}
	}
}

// A default-VPC launch under BPA reads the routes of the subnets EC2 may
// pick; once one can't be read the verdict is a warning, so the rest aren't
// read and the warning says it once.
func TestDefaultVPCRouteUnreadWarnsOnce(t *testing.T) {
	f := bpaFake(BPAModeBlockIngress)
	f.subnets = append(f.subnets, fakeSubnet{id: "subnet-d2", vpc: "vpc-def", az: "us-west-2b", free: 100},
		fakeSubnet{id: "subnet-d3", vpc: "vpc-def", az: "us-west-2c", free: 100})
	f.routeDenied = true
	c := newFakeEC2Client(t, f)
	var out bytes.Buffer
	cfg := LaunchConfig{Region: pnRegion, AMI: "ami-0123456789abcdef0"}
	if _, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, nil, &out); err != nil {
		t.Fatalf("refused with the routes unread: %v", err)
	}
	if got := strings.Count(out.String(), "could not be read"); got != 1 {
		t.Errorf("printed %q: the unread route %d times, want once", out.String(), got)
	}
	n := 0
	for _, a := range f.actions() {
		if a == "DescribeRouteTables" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("read route tables %d times, want 1 (stop at the first unknown)", n)
	}
}

// Every default subnet getting out (a NAT gateway under block-ingress) is a
// pass naming every subnet.
func TestDefaultVPCEverySubnetServed(t *testing.T) {
	f := privateFake("", `<item><destinationCidrBlock>0.0.0.0/0</destinationCidrBlock><natGatewayId>nat-1</natGatewayId><state>active</state></item>`)
	f.bpaMode, f.defaultVPC, f.natGatewaySubnet = BPAModeBlockIngress, "vpc-def", "subnet-nat"
	f.subnets = append(f.subnets, fakeSubnet{id: "subnet-d1", vpc: "vpc-def", az: "us-west-2a", free: 100},
		fakeSubnet{id: "subnet-d2", vpc: "vpc-def", az: "us-west-2b", free: 100})
	c := newFakeEC2Client(t, f)
	var out bytes.Buffer
	cfg := LaunchConfig{Region: pnRegion, AMI: "ami-0123456789abcdef0"}
	if _, err := c.PreflightBlockPublicAccess(context.Background(), &cfg, nil, &out); err != nil {
		t.Fatalf("refused: %v", err)
	}
	if !strings.Contains(out.String(), "subnet-d1, subnet-d2") || !strings.Contains(out.String(), "nat-1") {
		t.Errorf("printed %q, want a pass naming both subnets and the NAT gateway", out.String())
	}
}

// #1691 third review, finding 5: `spawn egress-proxy upgrade` places the new
// proxy only in a public subnet an exclusion opens, refuses when none does
// (unless allowed), and warns, leaving the network alone, when BPA can't be
// read.
func TestEgressProxyBlockPublicAccess(t *testing.T) {
	publics := func() *PrivateNetwork {
		n := fullPrivateNetwork()
		n.NATGatewayID = "nat-1" // the old proxy's subnet's route: not the proxy's way out
		n.PublicSubnets = []PublicSubnet{{SubnetID: "subnet-pa"}, {SubnetID: "subnet-pb"}}
		return &n
	}
	f := bpaFake(BPAModeBlockIngress)
	f.bpaExclusionsXML = bpaExclusionXML("exclusion-pb", "arn:aws:ec2:us-west-2:123456789012:subnet/subnet-pb", BPAExclusionAllowBidirectional, "create-complete")
	c := newFakeEC2Client(t, f)
	n := publics()
	var out bytes.Buffer
	if err := c.EgressProxyBlockPublicAccess(context.Background(), pnRegion, n, false, &out); err != nil {
		t.Fatalf("one public subnet excluded: %v", err)
	}
	if len(n.PublicSubnets) != 1 || n.PublicSubnets[0].SubnetID != "subnet-pb" || n.NATBlocked != "" || out.Len() != 0 {
		t.Errorf("network = %+v, printed %q; want only subnet-pb offered, quietly", n, out.String())
	}

	f = bpaFake(BPAModeBlockIngress)
	c = newFakeEC2Client(t, f)
	n = publics()
	err := c.EgressProxyBlockPublicAccess(context.Background(), pnRegion, n, false, io.Discard)
	if !errors.Is(err, ErrBlockPublicAccess) {
		t.Fatalf("no public subnet excluded: err = %v, want the refusal", err)
	}
	for _, w := range []string{"blocks the spawn egress proxy", "block-ingress", "create-vpc-block-public-access-exclusion",
		"--subnet-id subnet-pa", "allow-bidirectional", "weakens the control", BlockPublicAccessOverride} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("refusal %q does not say %q", err, w)
		}
	}
	out.Reset()
	if err := c.EgressProxyBlockPublicAccess(context.Background(), pnRegion, publics(), true, &out); err != nil ||
		!strings.Contains(out.String(), "going ahead") {
		t.Errorf("allowed: err %v, printed %q; want it to go ahead, saying so", err, out.String())
	}

	f = bpaFake(BPAModeBlockIngress)
	f.bpaDenied = true
	c = newFakeEC2Client(t, f)
	n = publics()
	out.Reset()
	if err := c.EgressProxyBlockPublicAccess(context.Background(), pnRegion, n, false, &out); err != nil ||
		len(n.PublicSubnets) != 2 || !strings.Contains(out.String(), "could not check VPC Block Public Access") {
		t.Errorf("BPA unreadable: err %v, %d subnets, printed %q; want a warning and the network as it was", err, len(n.PublicSubnets), out.String())
	}

	f = bpaFake(BPAModeOff)
	c = newFakeEC2Client(t, f)
	n = publics()
	if err := c.EgressProxyBlockPublicAccess(context.Background(), pnRegion, n, false, io.Discard); err != nil || len(n.PublicSubnets) != 2 {
		t.Errorf("BPA off: err %v, %d subnets; want both", err, len(n.PublicSubnets))
	}
}
