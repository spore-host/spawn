package aws

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// VPC Block Public Access (BPA, #1691) is an account setting, per region, that
// blocks traffic through internet gateways. New Isengard and Merlon accounts
// are created with it set to block-ingress, and a spore with a public IP in
// the default VPC then cannot reach S3: it retires at boot ("FATAL: no
// verified bootstrap body") after the user has paid for the boot. So a launch
// reads the region's BPA settings before anything is created, and refuses one
// BPA would block, saying what to ask the account owner for. spawn only
// detects and explains: it never creates an exclusion.
//
// What BPA blocks, from the AWS documentation (Amazon VPC User Guide, "Block
// public access to VPCs and subnets", its "Advanced example" scenarios, and
// the API reference for VpcBlockPublicAccessOptions and
// VpcBlockPublicAccessExclusion):
//
//   - block-bidirectional blocks all traffic to and from internet gateways
//     and egress-only internet gateways, except for excluded VPCs and subnets.
//     A NAT gateway's traffic goes through the internet gateway, so it is
//     blocked too (scenario 2).
//   - block-ingress blocks all internet traffic into the VPCs, except for
//     excluded VPCs and subnets. "Only traffic to and from NAT gateways and
//     egress-only internet gateways is allowed because these gateways only
//     allow outbound connections to be established." An instance with a
//     public IP cannot open connections out either: the replies are inbound
//     (scenario 3).
//   - An allow-bidirectional exclusion allows all internet traffic to and
//     from the excluded VPC or subnet, under either mode (scenario 4).
//   - An allow-egress exclusion "only applies when VPC BPA is set to
//     Bidirectional". Under block-ingress it is ignored (scenario 5). Under
//     block-bidirectional it lets out only NAT gateway and egress-only
//     internet gateway traffic, as block-ingress does: an instance with a
//     public IP in an allow-egress subnet still cannot reach the internet
//     (scenario 6; the AWS blog post "Enhancing VPC Security with Amazon VPC
//     Block Public Access": "when you allow an egress-only exclusion, egress
//     traffic from a VPC or subnet is permitted only from NAT Gateways and
//     EIGWs").
//   - "An exclusion for a VPC automatically applies to all subnets in the
//     VPC." The docs say nothing of a VPC exclusion and a subnet exclusion
//     with different modes; spawn takes the more permissive.
//   - Traffic that does not pass through an internet gateway is not blocked:
//     VPC endpoints, transit gateways, Site-to-Site VPN, Cloud WAN.
//   - An exclusion is in effect once its state is create-complete or
//     update-complete. With exclusions not-allowed (set by an AWS
//     Organizations declarative policy) none is.
//
// A NAT gateway's traffic is held to the mode of the NAT gateway's own subnet,
// not the instance's (the blog post's private subnets reach the internet
// through NAT gateways in excluded public subnets).
//
// When spawn refuses, and when it only warns (#1691 fourth review). A wrong
// refusal breaks a launch that works today, and enterprise networks always
// have another shape (endpoints reached over a transit gateway, RAM-shared
// subnets, private NAT gateways, more specific routes), so spawn does not
// try to prove a launch blocked in an arbitrary network. It refuses only
// in the case the tester hit, the default VPC as AWS creates it, where
// nothing but the internet gateway can get the instance out
// (notPristine):
//
//   - a launch with a public IP into the default VPC: no subnet named, or
//     one that is its AZ's default subnet;
//   - a VPC this account owns (the subnets are not shared through AWS RAM);
//   - BPA block-ingress or block-bidirectional, its settings not being
//     updated, and no exclusion, in any state but delete-complete, on the
//     VPC or a subnet in it, except one that provably cannot open the
//     instance's way out (#1702): where exclusions are not allowed, one
//     that is disable-complete; a settled (create-complete or
//     update-complete) allow-egress exclusion under block-ingress, which
//     AWS ignores; one on a subnet that no longer exists; and, for a launch
//     that names its default subnet itself, one on another subnet. An
//     exclusion in transition, or whose last change failed, may be in any
//     mode, so it counts (exclusionTouch);
//   - route tables with only local routes and 0.0.0.0/0 to an internet
//     gateway (no more specific route, prefix list, IPv6 route, or route to
//     anything else);
//   - no VPC endpoints, but for deleted, rejected, failed or expired ones,
//     which carry no traffic.
//
// Everything else that BPA may block is warned about, with the same
// explanation and remedies and how to check (BPACheck.Likely): every custom
// VPC, every other subnet, and any read that fails. A --no-public-ip launch
// is never refused for BPA: its subnet check decides as it did before, and
// BPA only adds warnings, and facts to the check's own refusal.
// TestBPARefusesOnlyInThePristineDefaultVPC holds this.

// The BPA modes, as DescribeVpcBlockPublicAccessOptions reports them.
const (
	BPAModeOff                = "off"
	BPAModeBlockIngress       = "block-ingress"
	BPAModeBlockBidirectional = "block-bidirectional"
)

// The BPA exclusion modes.
const (
	BPAExclusionAllowBidirectional = "allow-bidirectional"
	BPAExclusionAllowEgress        = "allow-egress"
)

// BlockPublicAccessOverride names the override a BPA refusal tells its
// reader to use: the LaunchConfig field for a Go caller (lagotto,
// spore-host-mcp, launcher.Provision), which is the default, and the flag
// for the spawn CLI, whose every launching command registers it and which
// sets this once at startup, as it does CallerVersion.
var BlockPublicAccessOverride = "LaunchConfig.AllowBlockPublicAccess"

// overrideAdvice is how to use BlockPublicAccessOverride: pass a flag, set a
// field.
func overrideAdvice() string {
	if strings.HasPrefix(BlockPublicAccessOverride, "-") {
		return "pass " + BlockPublicAccessOverride
	}
	return "set " + BlockPublicAccessOverride
}

// cliCaller reports whether a BPA message's reader is the spawn CLI, which
// sets BlockPublicAccessOverride to its flag: its remedies name flags, a Go
// caller's name LaunchConfig fields.
func cliCaller() bool { return strings.HasPrefix(BlockPublicAccessOverride, "-") }

// BPARemedies is which ways out of a VPC Block Public Access refusal or
// warning the launching caller can take (#1702), so a message names only
// those. The zero value is every one: a Go caller's LaunchConfig, and
// `spawn launch`, can choose the subnet and drop the public IP.
type BPARemedies struct {
	// NoSubnetChoice: the caller cannot choose the instance's subnet, so a
	// message does not say to launch into an excluded subnet, and asks only
	// for an exclusion on the VPC, which covers wherever EC2 places it
	// (`spawn app launch`, `spawn pool create`, and `spawn image import`'s
	// warm seed, whose --subnet-id is Image Builder's).
	NoSubnetChoice bool
	// PublicIPOnly: the caller cannot launch without a public IP, so the
	// private-subnet remedies (a NAT route, VPC endpoints, the egress proxy)
	// are left out.
	PublicIPOnly bool
	// Also are the caller's own ways out, each a phrase, listed after the
	// account owner's (`spawn image import --no-warm`).
	Also []string
}

// useSubnet is how to launch into subnet.
func useSubnet(subnet string) string {
	if cliCaller() {
		return "--subnet-id " + subnet
	}
	return "LaunchConfig.SubnetID " + subnet
}

// privateInto is how to launch with no public IP into a chosen subnet.
func privateInto() string {
	if cliCaller() {
		return "--no-public-ip --subnet-id <subnet-id>"
	}
	return "LaunchConfig.NoPublicIP and LaunchConfig.SubnetID"
}

// proxyCaveat is what the egress proxy does under BPA: it has a public IP,
// so it gets out only from an excluded subnet.
func proxyCaveat() string {
	what := "--no-public-ip with --bootstrap-egress proxy"
	if !cliCaller() {
		what = "LaunchConfig.NoPublicIP with LaunchConfig.BootstrapEgress \"proxy\""
	}
	return what + " does not avoid BPA on its own: the egress proxy reaches the internet through the internet gateway too, " +
		"so it works only where an allow-bidirectional exclusion covers its public subnet or the VPC."
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// BlockPublicAccessDocURL is spawn's page on BPA: what it is, how a launch
// meets it, and what to ask the account owner for.
const BlockPublicAccessDocURL = "https://github.com/spore-host/spawn/blob/main/docs/account-prerequisites.md#vpc-block-public-access"

// ErrBlockPublicAccess is wrapped by a launch refused because VPC Block Public
// Access blocks the way its instance reaches S3 and EC2 (#1691).
var ErrBlockPublicAccess = errors.New("VPC Block Public Access blocks this launch")

// BlockPublicAccess is a region's VPC Block Public Access settings.
type BlockPublicAccess struct {
	Region string
	// Mode is the InternetGatewayBlockMode: off, block-ingress or
	// block-bidirectional.
	Mode string
	// State is default-state, update-in-progress or update-complete.
	State string
	// ExclusionsAllowed is allowed or not-allowed (an AWS Organizations
	// declarative policy can disallow them).
	ExclusionsAllowed string
	// ManagedBy is account or declarative-policy.
	ManagedBy string
	// Exclusions are the region's exclusions, in every state. Read only
	// when Mode is not off.
	Exclusions []BPAExclusion
}

// BPAExclusion is one VPC or subnet exclusion.
type BPAExclusion struct {
	ID string
	// Mode is allow-bidirectional or allow-egress.
	Mode string
	// State is create-in-progress, create-complete, update-complete and so on.
	State string
	// ResourceARN is the excluded VPC's or subnet's ARN; VPCID or SubnetID is
	// its ID.
	ResourceARN     string
	VPCID, SubnetID string
	// SubnetVPCID is a subnet exclusion's subnet's VPC, read with
	// ec2:DescribeSubnets so a guess about one VPC is not swayed by another's
	// exclusions; "" when it could not be read, which counts as any VPC.
	SubnetVPCID string
	// SubnetVPCUnread is why SubnetVPCID could not be read (#1702): a read
	// that failed, which is not cached. "" when it was read, or the subnet
	// is gone.
	SubnetVPCUnread string
	// SubnetGone: the read succeeded and found no such subnet, so it was
	// deleted, and the exclusion is on no VPC (#1702). An exclusion is
	// created by the account that owns its subnet, which DescribeSubnets
	// always shows. The AWS documentation does not say what state an
	// exclusion is left in when its subnet is deleted, so spawn does not
	// rely on it.
	SubnetGone bool
}

// onNoSubnet reports whether e is on a subnet that no longer exists.
func (e BPAExclusion) onNoSubnet() bool { return e.SubnetID != "" && e.SubnetGone }

// On reports whether BPA blocks anything in the region. A mode spawn does
// not know counts as on.
func (b BlockPublicAccess) On() bool {
	return b.Mode != "" && b.Mode != BPAModeOff
}

// knownMode reports whether Mode is one spawn knows the effect of.
func (b BlockPublicAccess) knownMode() bool {
	switch b.Mode {
	case BPAModeOff, BPAModeBlockIngress, BPAModeBlockBidirectional:
		return true
	}
	return false
}

// exclusionsAllowed reports whether exclusions can be in effect.
func (b BlockPublicAccess) exclusionsAllowed() bool {
	return b.ExclusionsAllowed != string(types.VpcBlockPublicAccessExclusionsAllowedNotAllowed)
}

// inEffect reports whether the exclusion applies now.
func (e BPAExclusion) inEffect() bool {
	switch types.VpcBlockPublicAccessExclusionState(e.State) {
	case types.VpcBlockPublicAccessExclusionStateCreateComplete, types.VpcBlockPublicAccessExclusionStateUpdateComplete:
		return true
	}
	return false
}

// pending reports whether the exclusion is on its way to being in effect.
func (e BPAExclusion) pending() bool {
	switch types.VpcBlockPublicAccessExclusionState(e.State) {
	case types.VpcBlockPublicAccessExclusionStateCreateInProgress, types.VpcBlockPublicAccessExclusionStateUpdateInProgress:
		return true
	}
	return false
}

// covers reports whether the exclusion is on vpcID or on subnetID.
func (e BPAExclusion) covers(vpcID, subnetID string) bool {
	return (e.VPCID != "" && e.VPCID == vpcID) || (e.SubnetID != "" && e.SubnetID == subnetID)
}

// resource names the excluded VPC or subnet.
func (e BPAExclusion) resource() string {
	switch {
	case e.SubnetID != "":
		return "subnet " + e.SubnetID
	case e.VPCID != "":
		return "VPC " + e.VPCID
	}
	return e.ResourceARN
}

// effectiveMode is the BPA mode the traffic of subnetID, in vpcID, is held to: the
// region's mode, relaxed by any exclusion in effect on the VPC or the subnet.
// allow-bidirectional lifts it (off); allow-egress makes block-bidirectional
// behave as block-ingress, and leaves block-ingress as it is. Either ID may be
// "" (unknown).
func (b BlockPublicAccess) effectiveMode(vpcID, subnetID string) string {
	if !b.On() {
		return BPAModeOff
	}
	mode, _ := b.modeFor(vpcID, subnetID)
	return mode
}

// modeFor is effectiveMode and the exclusion that relaxed it, if any.
func (b BlockPublicAccess) modeFor(vpcID, subnetID string) (string, *BPAExclusion) {
	mode := b.Mode
	if !b.exclusionsAllowed() {
		return mode, nil
	}
	var by *BPAExclusion
	for i, e := range b.Exclusions {
		if !e.inEffect() || !e.covers(vpcID, subnetID) {
			continue
		}
		switch e.Mode {
		case BPAExclusionAllowBidirectional:
			return BPAModeOff, &b.Exclusions[i]
		case BPAExclusionAllowEgress:
			if b.Mode == BPAModeBlockBidirectional {
				mode, by = BPAModeBlockIngress, &b.Exclusions[i]
			}
		}
	}
	return mode, by
}

// internetGatewayOpen reports whether an instance with a public IP in
// subnetID reaches the internet through the internet gateway: only where
// nothing is blocked. block-ingress drops the replies to the connections it
// opens.
func (b BlockPublicAccess) internetGatewayOpen(vpcID, subnetID string) bool {
	return b.effectiveMode(vpcID, subnetID) == BPAModeOff
}

// natGatewayOpen reports whether a NAT gateway in subnetID reaches the
// internet: under block-ingress it does, under block-bidirectional it does
// not.
func (b BlockPublicAccess) natGatewayOpen(vpcID, subnetID string) bool {
	switch b.effectiveMode(vpcID, subnetID) {
	case BPAModeOff, BPAModeBlockIngress:
		return true
	}
	return false
}

// subnetExclusionCould reports whether some subnet exclusion in effect, on a
// subnet of vpcID, would open a path, judged by open: what spawn cannot rule
// out about a gateway in vpcID whose subnet it does not know. An exclusion
// whose subnet's VPC could not be read counts; one on another VPC's subnet,
// or on a subnet that no longer exists, does not. vpcID "" (unknown) counts
// every other one.
func (b BlockPublicAccess) subnetExclusionCould(vpcID string, open func(BlockPublicAccess, string, string) bool) bool {
	if !b.exclusionsAllowed() {
		return false
	}
	for _, e := range b.Exclusions {
		if !e.inEffect() || e.SubnetID == "" || e.onNoSubnet() {
			continue
		}
		if vpcID != "" && e.SubnetVPCID != "" && e.SubnetVPCID != vpcID {
			continue
		}
		if open(b, vpcID, e.SubnetID) {
			return true
		}
	}
	return false
}

// vpcExclusionCould is subnetExclusionCould for VPC exclusions: what spawn
// cannot rule out about a subnet whose VPC it does not know, so every VPC
// counts.
func (b BlockPublicAccess) vpcExclusionCould(open func(BlockPublicAccess, string, string) bool) bool {
	if !b.exclusionsAllowed() {
		return false
	}
	for _, e := range b.Exclusions {
		if e.inEffect() && e.VPCID != "" && open(b, e.VPCID, "") {
			return true
		}
	}
	return false
}

func igwOpen(b BlockPublicAccess, vpc, subnet string) bool { return b.internetGatewayOpen(vpc, subnet) }
func natOpen(b BlockPublicAccess, vpc, subnet string) bool { return b.natGatewayOpen(vpc, subnet) }

// describeMode is what Mode does, for a message.
func (b BlockPublicAccess) describeMode() string {
	switch b.Mode {
	case BPAModeBlockIngress:
		return "it drops all internet traffic into the region's VPCs, the replies to connections an instance opens included, " +
			"except in excluded VPCs and subnets; only NAT gateways and egress-only internet gateways get through, because they " +
			"only let connections out"
	case BPAModeBlockBidirectional:
		return "it blocks all traffic to and from the region's internet gateways and egress-only internet gateways, a NAT " +
			"gateway's included, except in excluded VPCs and subnets"
	}
	return "spawn does not know the effect of this mode"
}

// settings is the mode and how it is set, for a message.
func (b BlockPublicAccess) settings() string {
	var parts []string
	if b.ManagedBy == string(types.ManagedByDeclarativePolicy) {
		parts = append(parts, "set by an AWS Organizations declarative policy")
	}
	if !b.exclusionsAllowed() {
		parts = append(parts, "exclusions not allowed")
	}
	if b.State == string(types.VpcBlockPublicAccessStateUpdateInProgress) {
		parts = append(parts, "an update in progress")
	}
	s := b.Mode
	if len(parts) > 0 {
		s += " (" + strings.Join(parts, "; ") + ")"
	}
	return s
}

// intro is the paragraph every BPA message starts with: what BPA is, and the
// region's setting.
func (b BlockPublicAccess) intro() string {
	return fmt.Sprintf("VPC Block Public Access (BPA) is an account setting, per region, that blocks traffic through internet "+
		"gateways. In %s it is %s: %s.", orRegion(b.Region), b.settings(), b.describeMode())
}

func orRegion(r string) string {
	if r == "" {
		return "this region"
	}
	return r
}

// exclusionCommand is the AWS CLI command that creates a BPA exclusion of mode
// for a VPC (vpc-…) or a subnet (subnet-…) in region.
func exclusionCommand(region, resourceID, mode string) string {
	flag := "--vpc-id"
	if strings.HasPrefix(resourceID, "subnet-") || (strings.HasPrefix(resourceID, "<") && strings.Contains(resourceID, "subnet")) {
		flag = "--subnet-id"
	}
	return fmt.Sprintf("aws ec2 create-vpc-block-public-access-exclusion --region %s %s %s --internet-gateway-exclusion-mode %s",
		orRegionFlag(region), flag, resourceID, mode)
}

func orRegionFlag(r string) string {
	if r == "" {
		return "<region>"
	}
	return r
}

// BPATarget is where a launch's instance lands, as far as spawn can tell
// before RunInstances.
type BPATarget struct {
	Region string
	// VPCID is the instance's VPC: the subnet's, or the default VPC's. ""
	// when it could not be read.
	VPCID string
	// Subnets are where the instance may land: the subnet the launch names,
	// or, with none, the default VPC's default subnets (in its AZ), which
	// EC2 chooses among. Sorted. Empty when they could not be listed.
	Subnets []string
	// Pinned is a launch that names its subnet.
	Pinned bool
	// chosen: spawn chose the pinned subnet (a multi-EFA launch naming no
	// subnet, SubnetInAZ's choice), not the caller (#1702 review). An
	// exclusion on another subnet is one the caller could have launched
	// into, so it still counts against an untouched default VPC.
	chosen bool
	// AvailabilityZone is the launch's AZ, if it names one.
	AvailabilityZone string
	// Unread is what spawn could not read about the target, and why.
	Unread string
	// NoDefaultVPC: the launch names no subnet and the region has no default
	// VPC, so RunInstances fails whatever BPA says.
	NoDefaultVPC bool
	// NoDefaultSubnet: the launch names no subnet and the default VPC has no
	// default subnet (in its AZ), so RunInstances fails whatever BPA says.
	NoDefaultSubnet bool
	// DefaultVPC: the instance lands in the default VPC's default subnets
	// (it names no subnet, or names its AZ's default subnet, which only the
	// default VPC has). Only then can a launch be refused.
	DefaultVPC bool
}

// BPACheck is the verdict on a launch with a public IP (#1691).
type BPACheck struct {
	BPA    BlockPublicAccess
	Target BPATarget
	// Blocked: the launch is refused. BPA blocks the instance's internet
	// gateway, no exclusion opens it, and it lands in the default VPC as AWS
	// creates it, where nothing else gets it to S3, EC2 and the bootstrap
	// hosts, so it would retire at boot.
	Blocked bool
	// Likely: no exclusion in effect opens the instance's internet gateway,
	// so BPA probably blocks it, but the network is not the untouched
	// default VPC, so spawn cannot be sure: a warning, with the
	// explanation, the remedies and how to check (Warning). Unknown says
	// why spawn cannot be sure.
	Likely bool
	// Unknown is why spawn cannot tell whether BPA blocks the launch; "" when
	// it can.
	Unknown string
	// Open are the target's subnets an exclusion opens, when not all are.
	Open []string
	// By is the exclusion that opens the target, when BPA is on and does not
	// block it.
	By *BPAExclusion
	// Remedies is which ways out the messages name, Unknown's included:
	// the launch's LaunchConfig.BlockPublicAccessRemedies (#1702).
	Remedies BPARemedies
}

// exclusionVerdict is the exclusion half of the verdict on an instance with
// a public IP landing in t: whether an exclusion in effect opens its internet
// gateway (S3 for the bootstrap, EC2 for spored, the bootstrap's hosts
// outside AWS). Blocked here means only that none opens any subnet the
// instance may land in; CheckLaunchBlockPublicAccess keeps it a refusal only
// in the untouched default VPC, and makes it Likely, a warning, anywhere
// else. A launch that may land in an open subnet or a blocked one is
// unknown. Pure.
func exclusionVerdict(b BlockPublicAccess, t BPATarget, r BPARemedies) BPACheck {
	c := BPACheck{BPA: b, Target: t, Remedies: r}
	switch {
	case !b.On() || t.NoDefaultVPC || t.NoDefaultSubnet:
		return c
	case !b.knownMode():
		c.Unknown = fmt.Sprintf("its mode is %q, which spawn does not know the effect of", b.Mode)
		return c
	}
	if len(t.Subnets) == 0 {
		// EC2 chooses the subnet and spawn could not list the choices: only
		// a VPC exclusion settles it.
		if t.VPCID != "" && b.internetGatewayOpen(t.VPCID, "") {
			_, c.By = b.modeFor(t.VPCID, "")
			return c
		}
		if b.subnetExclusionCould(t.VPCID, igwOpen) || (t.VPCID == "" && b.vpcExclusionCould(igwOpen)) {
			c.Unknown = "spawn could not read " + orUnread(t.Unread) + ", and an exclusion in effect could cover it"
			return c
		}
		c.Blocked = true
		return c
	}
	for _, s := range t.Subnets {
		if b.internetGatewayOpen(t.VPCID, s) {
			c.Open = append(c.Open, s)
		}
	}
	if len(c.Open) == len(t.Subnets) {
		_, c.By = b.modeFor(t.VPCID, t.Subnets[0])
		c.Open = nil
		return c
	}
	if len(c.Open) > 0 {
		c.Unknown = fmt.Sprintf("an exclusion opens %s but not the other subnets EC2 may pick", strings.Join(c.Open, ", "))
		if !r.NoSubnetChoice {
			c.Unknown += fmt.Sprintf(", so launch into it (%s)", useSubnet(c.Open[0]))
		}
		return c
	}
	if t.VPCID == "" && b.vpcExclusionCould(igwOpen) {
		c.Unknown = "spawn could not read " + orUnread(t.Unread) + ", and an exclusion in effect on a VPC could cover it"
		c.Open = nil
		return c
	}
	c.Blocked = true
	return c
}

func orUnread(s string) string {
	if s == "" {
		return "the subnet the instance lands in"
	}
	return s
}

// where names the target, for a message.
func (t BPATarget) where() string {
	switch {
	case t.Pinned && len(t.Subnets) == 1 && t.VPCID == "":
		return "subnet " + t.Subnets[0]
	case t.Pinned && len(t.Subnets) == 1:
		return fmt.Sprintf("subnet %s in %s", t.Subnets[0], t.VPCID)
	case len(t.Subnets) > 0:
		in := ""
		if t.AvailabilityZone != "" {
			in = " in " + t.AvailabilityZone
		}
		return fmt.Sprintf("a default subnet of the default VPC %s that EC2 picks%s (%s)", t.VPCID, in, strings.Join(t.Subnets, ", "))
	case t.VPCID != "":
		return "a default subnet of the default VPC " + t.VPCID
	}
	return "a default subnet of the default VPC"
}

// Explain is the refusal's text after ErrBlockPublicAccess: what BPA is and
// its mode here, why this launch cannot reach S3 or EC2, what to ask the
// account owner for, and how to launch anyway.
func (c BPACheck) Explain() string { return c.explain(false) }

// explain is Explain; overridden, for a launch going ahead past the refusal,
// it does not say how to launch anyway (#1702).
func (c BPACheck) explain(overridden bool) string {
	b, t := c.BPA, c.Target
	var s strings.Builder
	fmt.Fprintf(&s, ": the instance would land in %s, which no exclusion in effect opens, and would retire at boot.\n\n", t.where())
	s.WriteString(b.intro() + "\n\n")
	s.WriteString("This launch gives the instance a public IP, so it reaches S3, EC2 and spawn's bootstrap hosts through the " +
		"VPC's internet gateway, the path BPA blocks: the bootstrap cannot download spored from S3, spored cannot read its tags " +
		"or enforce the TTL through EC2, and the instance retires at boot (\"FATAL: no verified bootstrap body\"). It cannot reach " +
		"EC2 to terminate itself either, so it shuts down. When its lifecycle ends in terminate (a TTL alone, an on-complete or " +
		"idle terminate), spawn launches it to terminate on a shutdown, so that ends it; when its lifecycle stops or hibernates (an " +
		"idle or on-complete stop or hibernate, spawn launch's 1h idle default among them, or hibernation), the shutdown stops it, " +
		"and its volumes bill until it is terminated.\n")
	if c.Blocked {
		fmt.Fprintf(&s, "Nothing else gets it out: %s is the default VPC as AWS creates it, with only local routes and 0.0.0.0/0 to "+
			"its internet gateway, no VPC endpoints and no exclusion that can open it. This is the one case spawn refuses; in any "+
			"other network it only warns.\n", orVPC(t.VPCID))
	}
	if notes := c.exclusionNotes(); len(notes) > 0 {
		s.WriteString("\n" + strings.Join(notes, "\n") + "\n")
	}
	if len(c.Open) > 0 && !c.Remedies.NoSubnetChoice {
		fmt.Fprintf(&s, "\nAn exclusion already opens %s: launch into it (%s).\n", strings.Join(c.Open, ", "), useSubnet(c.Open[0]))
	}
	s.WriteString("\nAsk the account owner for one of:\n")
	c.writeRemedies(&s)
	if overridden {
		fmt.Fprintf(&s, "More: %s", BlockPublicAccessDocURL)
	} else {
		fmt.Fprintf(&s, "%s to launch anyway. More: %s", capitalize(overrideAdvice()), BlockPublicAccessDocURL)
	}
	return s.String()
}

// writeRemedies writes the remedies as a list, then the caller's own ways
// out, then a blank line and, when the caller can launch without a public
// IP, the egress proxy caveat.
func (c BPACheck) writeRemedies(s *strings.Builder) {
	for _, r := range c.remedies() {
		s.WriteString("  - " + r + "\n")
	}
	if len(c.Remedies.Also) > 0 {
		s.WriteString("Or, without the account owner:\n")
		for _, r := range c.Remedies.Also {
			s.WriteString("  - " + r + "\n")
		}
	}
	s.WriteString("\n")
	if !c.Remedies.PublicIPOnly {
		s.WriteString(proxyCaveat() + "\n")
	}
}

// Warning is the warning for a Likely check: what BPA probably blocks, why
// spawn cannot be sure, how to check, and what to ask the account owner for
// if it is blocked. Nothing to override: the launch goes ahead.
func (c BPACheck) Warning() string {
	b, t := c.BPA, c.Target
	region := orRegionFlag(b.Region)
	var s strings.Builder
	fmt.Fprintf(&s, "VPC Block Public Access may block this launch: the instance would land in %s, which no exclusion in effect "+
		"opens. spawn refuses only in the default VPC as AWS creates it, and here %s, so it cannot be sure. If nothing else gets the "+
		"instance to S3 and EC2, it retires at boot.\n\n", t.where(), c.Unknown)
	s.WriteString(b.intro() + "\n\n")
	if notes := c.exclusionNotes(); len(notes) > 0 {
		s.WriteString(strings.Join(notes, "\n") + "\n\n")
	}
	subnet := "<subnet-id>"
	if len(t.Subnets) > 0 {
		subnet = t.Subnets[0]
	}
	vpc := orPlaceholder(t.VPCID, "<vpc-id>")
	s.WriteString("To check: an instance with a public IP gets out only through something BPA does not block, such as a route to a " +
		"NAT gateway (under block-ingress), or VPC endpoints for s3, ec2, ssm, ssmmessages and ec2messages. The subnet's route " +
		"table is the one the first command finds or, when it finds none, the VPC's main route table, which the second finds " +
		"(every default subnet uses the main one):\n")
	fmt.Fprintf(&s, "    aws ec2 describe-route-tables --region %s --filters Name=association.subnet-id,Values=%s\n", region, subnet)
	fmt.Fprintf(&s, "    aws ec2 describe-route-tables --region %s --filters Name=vpc-id,Values=%s Name=association.main,Values=true\n", region, vpc)
	fmt.Fprintf(&s, "    aws ec2 describe-vpc-endpoints --region %s --filters Name=vpc-id,Values=%s\n", region, vpc)
	fmt.Fprintf(&s, "    aws ec2 describe-vpc-block-public-access-exclusions --region %s --max-results 100\n", region)
	s.WriteString("\nIf it is blocked, ask the account owner for one of:\n")
	c.writeRemedies(&s)
	fmt.Fprintf(&s, "More: %s", BlockPublicAccessDocURL)
	return s.String()
}

func orPlaceholder(s, placeholder string) string {
	if s == "" {
		return placeholder
	}
	return s
}

// exclusionNotes are the exclusions on the target that do not open it, and
// why: not yet in effect, or allow-egress.
func (c BPACheck) exclusionNotes() []string {
	b, t := c.BPA, c.Target
	var out []string
	for _, e := range b.Exclusions {
		on := e.VPCID != "" && e.VPCID == t.VPCID
		for _, sn := range t.Subnets {
			on = on || (e.SubnetID != "" && e.SubnetID == sn)
		}
		if !on {
			continue
		}
		// An allow-egress exclusion never opens a public IP's traffic, so
		// waiting for one being created does not help (#1702); one being
		// updated may be changing its mode, and one whose update failed
		// may be in its earlier mode.
		state := types.VpcBlockPublicAccessExclusionState(e.State)
		allowEgress := e.Mode == BPAExclusionAllowEgress && state != types.VpcBlockPublicAccessExclusionStateUpdateInProgress &&
			state != types.VpcBlockPublicAccessExclusionStateUpdateFailed
		switch {
		case !b.exclusionsAllowed():
			out = append(out, fmt.Sprintf("Exclusion %s (%s, %s) is not in effect: exclusions are not allowed here.", e.ID, e.Mode, e.resource()))
		case allowEgress && e.inEffect():
			out = append(out, fmt.Sprintf("Exclusion %s on %s is allow-egress, which does not open a public IP's traffic: "+
				"under block-ingress AWS ignores it, and under block-bidirectional it lets out only NAT gateway and egress-only "+
				"internet gateway traffic.", e.ID, e.resource()))
		case allowEgress && e.pending():
			out = append(out, fmt.Sprintf("Exclusion %s on %s is %s, and allow-egress, which does not open a public IP's traffic "+
				"once it is complete either.", e.ID, e.resource(), e.State))
		case e.pending():
			out = append(out, fmt.Sprintf("Exclusion %s (%s, %s) is %s, not yet in effect: launch again once it is complete.", e.ID, e.Mode, e.resource(), e.State))
		case state == types.VpcBlockPublicAccessExclusionStateUpdateFailed:
			out = append(out, fmt.Sprintf("Exclusion %s (%s, %s) is update-failed: a failed update may leave it in its earlier mode, so spawn "+
				"cannot tell whether it is in effect.", e.ID, e.Mode, e.resource()))
		case !e.inEffect():
			out = append(out, fmt.Sprintf("Exclusion %s (%s, %s) is %s, so not in effect.", e.ID, e.Mode, e.resource(), e.State))
		}
	}
	return out
}

// remedies are the account-side ways out for a public-IP launch, each with
// what it costs: those the caller can take (Remedies).
func (c BPACheck) remedies() []string {
	b, t := c.BPA, c.Target
	region := orRegionFlag(b.Region)
	var out []string
	const allowEgressNote = "    allow-egress is not enough for a public IP: under block-ingress AWS ignores it, and under " +
		"block-bidirectional it lets out only NAT gateway and egress-only internet gateway traffic."
	vpc := orPlaceholder(t.VPCID, "<vpc-id>")
	switch {
	case !b.exclusionsAllowed():
		out = append(out, "an exclusion, which an AWS Organizations declarative policy does not allow here: the organization's "+
			"administrator has to allow exclusions first, which weakens the control they chose.")
	case c.Remedies.NoSubnetChoice:
		// The VPC's exclusion is the one that covers whichever subnet EC2
		// places the instance in.
		out = append(out, "an allow-bidirectional exclusion for the VPC: this command cannot choose the subnet, so only the "+
			"VPC's exclusion covers wherever the instance lands. It lets that VPC, and only it, reach and be reached from the "+
			"internet again, which weakens the control the account owner chose:\n"+
			"      "+exclusionCommand(region, vpc, BPAExclusionAllowBidirectional)+"\n"+allowEgressNote)
	default:
		subnet := "<subnet-id>"
		if len(t.Subnets) > 0 {
			subnet = t.Subnets[0]
		}
		which := "the subnet or its VPC"
		if !t.Pinned {
			which = "the VPC, or for one of its subnets (then launch into it: " + useSubnet(subnet) + ")"
		}
		out = append(out, "an allow-bidirectional exclusion for "+which+". It lets that VPC or subnet, and only it, "+
			"reach and be reached from the internet again, which weakens the control the account owner chose:\n"+
			"      "+exclusionCommand(region, vpc, BPAExclusionAllowBidirectional)+"\n"+
			"      "+exclusionCommand(region, subnet, BPAExclusionAllowBidirectional)+"\n"+allowEgressNote)
	}
	if c.Remedies.PublicIPOnly {
		return out
	}
	switch b.Mode {
	case BPAModeBlockBidirectional:
		nat := "a private subnet whose route table sends 0.0.0.0/0 to a NAT gateway, launched into with " + privateInto() + ". " +
			"block-bidirectional blocks a NAT gateway's traffic too, unless the NAT gateway's subnet has an exclusion; allow-egress is enough for it"
		if b.exclusionsAllowed() {
			nat += ":\n      " + exclusionCommand(region, "<nat-gateway-subnet-id>", BPAExclusionAllowEgress)
		}
		out = append(out, nat)
	default:
		out = append(out, "a private subnet whose route table sends 0.0.0.0/0 to a NAT gateway, launched into with "+
			privateInto()+": block-ingress lets NAT gateway traffic through.")
	}
	out = append(out, "a private subnet with VPC endpoints for s3 (gateway), ec2, ssm, ssmmessages and ec2messages (interface, "+
		"private DNS enabled), launched into with "+privateInto()+": endpoint traffic does not use the internet "+
		"gateway, so BPA does not block it. An image with no aws CLI (stock Ubuntu) also needs a NAT route.")
	return out
}

// Summary is the verdict on one line, for `spawn doctor`.
func (c BPACheck) Summary() string {
	b, t := c.BPA, c.Target
	r := c.Remedies
	passSubnet := ""
	if !r.NoSubnetChoice {
		passSubnet = fmt.Sprintf(", so pass %s (BPA is checked there)", useSubnet("<subnet-id>"))
	}
	switch {
	case !b.On():
		return "off in " + orRegion(b.Region)
	case t.NoDefaultVPC:
		return fmt.Sprintf("%s in %s; a launch with no subnet has no default VPC to land in%s", b.Mode, orRegion(b.Region), passSubnet)
	case t.NoDefaultSubnet:
		in := ""
		if t.AvailabilityZone != "" {
			in = " in " + t.AvailabilityZone
		}
		return fmt.Sprintf("%s in %s; the default VPC %s has no default subnet%s for a launch with no subnet%s",
			b.Mode, orRegion(b.Region), t.VPCID, in, passSubnet)
	case c.Likely:
		return fmt.Sprintf("%s in %s; no exclusion opens %s, so it may block a launch with a public IP there, but spawn cannot be "+
			"sure: %s. To check, see that subnet's route table (or the VPC's main one, which default subnets use) and the VPC's "+
			"endpoints and exclusions. %s",
			b.settings(), orRegion(b.Region), t.where(), c.Unknown, BlockPublicAccessDocURL)
	case c.Unknown != "":
		return fmt.Sprintf("%s in %s; spawn cannot tell whether it blocks a launch: %s", b.Mode, orRegion(b.Region), c.Unknown)
	case c.Blocked:
		var s strings.Builder
		fmt.Fprintf(&s, "%s in %s blocks a launch with a public IP into %s: the instance cannot reach S3 or EC2 and retires at boot. ",
			b.settings(), orRegion(b.Region), t.where())
		if len(c.Open) > 0 && !r.NoSubnetChoice {
			fmt.Fprintf(&s, "An exclusion opens %s: launch into it (%s). ", strings.Join(c.Open, ", "), useSubnet(c.Open[0]))
		}
		vpc := orPlaceholder(t.VPCID, "<vpc-id>")
		if b.exclusionsAllowed() {
			fmt.Fprintf(&s, "Ask the account owner for an allow-bidirectional exclusion, which weakens the control they chose (`%s`)",
				exclusionCommand(b.Region, vpc, BPAExclusionAllowBidirectional))
		} else {
			s.WriteString("Exclusions are not allowed here (a declarative policy); ask the organization's administrator")
		}
		switch {
		case r.PublicIPOnly:
			s.WriteString(". ")
		case b.Mode == BPAModeBlockBidirectional:
			s.WriteString(", or launch with " + privateInto() + " into a subnet with VPC endpoints, or behind a NAT gateway whose subnet has an allow-egress exclusion. ")
		default:
			s.WriteString(", or launch with " + privateInto() + " into a subnet behind a NAT gateway or with VPC endpoints. ")
		}
		for _, also := range r.Also {
			s.WriteString("Or " + also + ". ")
		}
		if !r.PublicIPOnly {
			s.WriteString(proxyCaveat() + " ")
		}
		s.WriteString(BlockPublicAccessDocURL)
		return s.String()
	case c.By != nil:
		return fmt.Sprintf("%s in %s; %s is excluded (%s, %s)", b.Mode, orRegion(b.Region), c.By.resource(), c.By.Mode, c.By.ID)
	}
	return fmt.Sprintf("%s in %s; %s is open", b.Mode, orRegion(b.Region), t.where())
}

// bpaAPI is the slice of EC2 the BPA read makes: the two BPA reads, and
// DescribeSubnets for the VPC of each excluded subnet.
type bpaAPI interface {
	DescribeVpcBlockPublicAccessOptions(ctx context.Context, in *ec2.DescribeVpcBlockPublicAccessOptionsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVpcBlockPublicAccessOptionsOutput, error)
	DescribeVpcBlockPublicAccessExclusions(ctx context.Context, in *ec2.DescribeVpcBlockPublicAccessExclusionsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVpcBlockPublicAccessExclusionsOutput, error)
	DescribeSubnets(ctx context.Context, in *ec2.DescribeSubnetsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error)
}

// bpaTargetAPI is the slice of EC2 resolveBPATarget reads, all of which the
// launch path already calls.
type bpaTargetAPI interface {
	DescribeSubnets(ctx context.Context, in *ec2.DescribeSubnetsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error)
	DescribeVpcs(ctx context.Context, in *ec2.DescribeVpcsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVpcsOutput, error)
}

// bpaExclusionsPage is DescribeVpcBlockPublicAccessExclusions' page size: the
// call requires MaxResults or ExclusionIds, and allows 5 to 1000.
const bpaExclusionsPage = 1000

// describeBlockPublicAccess reads region's BPA settings: the options, and,
// when BPA is on, every exclusion, with each excluded subnet's VPC. Read-only
// (ec2:DescribeVpcBlockPublicAccessOptions,
// ec2:DescribeVpcBlockPublicAccessExclusions, ec2:DescribeSubnets).
func describeBlockPublicAccess(ctx context.Context, api bpaAPI, region string) (BlockPublicAccess, error) {
	b := BlockPublicAccess{Region: region}
	out, err := api.DescribeVpcBlockPublicAccessOptions(ctx, &ec2.DescribeVpcBlockPublicAccessOptionsInput{})
	if err != nil {
		return b, fmt.Errorf("ec2:DescribeVpcBlockPublicAccessOptions: %w", err)
	}
	o := out.VpcBlockPublicAccessOptions
	if o == nil || o.InternetGatewayBlockMode == "" {
		return b, errors.New("ec2:DescribeVpcBlockPublicAccessOptions returned no mode")
	}
	b.Mode, b.State = string(o.InternetGatewayBlockMode), string(o.State)
	b.ExclusionsAllowed, b.ManagedBy = string(o.ExclusionsAllowed), string(o.ManagedBy)
	if !b.On() {
		return b, nil
	}
	seen := map[string]bool{}
	var token *string
	for {
		page, err := api.DescribeVpcBlockPublicAccessExclusions(ctx, &ec2.DescribeVpcBlockPublicAccessExclusionsInput{
			MaxResults: aws.Int32(bpaExclusionsPage), NextToken: token,
		})
		if err != nil {
			return b, fmt.Errorf("VPC Block Public Access is %s in %s, and its exclusions could not be read "+
				"(ec2:DescribeVpcBlockPublicAccessExclusions: %w)", b.Mode, orRegion(region), err)
		}
		for _, e := range page.VpcBlockPublicAccessExclusions {
			b.Exclusions = append(b.Exclusions, exclusionFrom(e))
		}
		next := aws.ToString(page.NextToken)
		if next == "" {
			break
		}
		if seen[next] {
			return b, fmt.Errorf("ec2:DescribeVpcBlockPublicAccessExclusions returned page token %q twice", next)
		}
		seen[next] = true
		token = aws.String(next)
	}
	sort.SliceStable(b.Exclusions, func(i, j int) bool { return b.Exclusions[i].ID < b.Exclusions[j].ID })
	readExclusionSubnetVPCs(ctx, api, b.Exclusions)
	return b, nil
}

// bpaSubnetChunk is how many excluded subnets one DescribeSubnets asks about.
const bpaSubnetChunk = 100

// readExclusionSubnetVPCs fills each subnet exclusion's SubnetVPCID. A subnet
// filter, not SubnetIds, so a deleted subnet is not an error: one the read
// does not return is SubnetGone. Best effort: one whose read fails keeps ""
// and counts as any VPC's, with the failure in SubnetVPCUnread (#1702), which
// keeps the settings from being cached.
func readExclusionSubnetVPCs(ctx context.Context, api bpaAPI, ex []BPAExclusion) {
	var ids []string
	for _, e := range ex {
		if e.SubnetID != "" {
			ids = append(ids, e.SubnetID)
		}
	}
	vpcOf := map[string]string{}
	unread := map[string]string{}
	for len(ids) > 0 {
		chunk := ids
		if len(chunk) > bpaSubnetChunk {
			chunk = chunk[:bpaSubnetChunk]
		}
		ids = ids[len(chunk):]
		p := ec2.NewDescribeSubnetsPaginator(api, &ec2.DescribeSubnetsInput{
			Filters: []types.Filter{{Name: aws.String("subnet-id"), Values: chunk}},
		})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if err != nil {
				// What this chunk's pages have not returned yet may be on
				// the page that failed.
				for _, id := range chunk {
					if _, ok := vpcOf[id]; !ok {
						unread[id] = "ec2:DescribeSubnets: " + err.Error()
					}
				}
				break
			}
			for _, sn := range page.Subnets {
				vpcOf[aws.ToString(sn.SubnetId)] = aws.ToString(sn.VpcId)
			}
		}
	}
	for i := range ex {
		id := ex[i].SubnetID
		if id == "" {
			continue
		}
		vpc, read := vpcOf[id]
		switch {
		case read:
			ex[i].SubnetVPCID = vpc
		case unread[id] != "":
			ex[i].SubnetVPCUnread = unread[id]
		default:
			ex[i].SubnetGone = true
		}
	}
}

// subnetVPCsUnread reports whether some exclusion's subnet's VPC could not be
// read: a failed read, which is not cached.
func (b BlockPublicAccess) subnetVPCsUnread() bool {
	for _, e := range b.Exclusions {
		if e.SubnetVPCUnread != "" {
			return true
		}
	}
	return false
}

// exclusionFrom maps an exclusion off the wire, reading the VPC or subnet ID
// from its resource ARN (arn:<partition>:ec2:<region>:<account>:vpc/vpc-…).
func exclusionFrom(e types.VpcBlockPublicAccessExclusion) BPAExclusion {
	x := BPAExclusion{
		ID: aws.ToString(e.ExclusionId), Mode: string(e.InternetGatewayExclusionMode),
		State: string(e.State), ResourceARN: aws.ToString(e.ResourceArn),
	}
	res := x.ResourceARN
	if i := strings.LastIndexByte(res, ':'); i >= 0 {
		res = res[i+1:]
	}
	if kind, id, ok := strings.Cut(res, "/"); ok {
		switch kind {
		case "vpc":
			x.VPCID = id
		case "subnet":
			x.SubnetID = id
		}
	}
	return x
}

// resolveBPATarget is where a public-IP launch of cfg lands: its subnet and
// that subnet's VPC, or, naming no subnet, the default VPC and its default
// subnets (in cfg's AZ), which EC2 chooses among. What it cannot read is in
// Unread, not an error: the verdict decides what an unread part leaves open.
func resolveBPATarget(ctx context.Context, api bpaTargetAPI, cfg LaunchConfig) BPATarget {
	t := BPATarget{Region: cfg.Region, AvailabilityZone: cfg.AvailabilityZone}
	if cfg.SubnetID != "" {
		t.Pinned, t.Subnets = true, []string{cfg.SubnetID}
		out, err := api.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: []string{cfg.SubnetID}})
		switch {
		case err != nil:
			t.Unread = fmt.Sprintf("the VPC of subnet %s (ec2:DescribeSubnets: %v)", cfg.SubnetID, err)
		case len(out.Subnets) == 0:
			t.Unread = fmt.Sprintf("the VPC of subnet %s (not found)", cfg.SubnetID)
		default:
			t.VPCID = aws.ToString(out.Subnets[0].VpcId)
			// Only the default VPC has default subnets.
			t.DefaultVPC = aws.ToBool(out.Subnets[0].DefaultForAz)
		}
		return t
	}
	// No subnet: RunInstances launches into the default VPC's default
	// subnet for the AZ, whatever VPCID says.
	vpcs, err := api.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{Filters: []types.Filter{{Name: aws.String("is-default"), Values: []string{"true"}}}})
	if err != nil {
		t.Unread = fmt.Sprintf("the default VPC (ec2:DescribeVpcs: %v)", err)
		return t
	}
	if len(vpcs.Vpcs) == 0 {
		t.NoDefaultVPC = true
		return t
	}
	t.VPCID, t.DefaultVPC = aws.ToString(vpcs.Vpcs[0].VpcId), true
	filters := []types.Filter{
		{Name: aws.String("vpc-id"), Values: []string{t.VPCID}},
		{Name: aws.String("default-for-az"), Values: []string{"true"}},
	}
	if cfg.AvailabilityZone != "" {
		filters = append(filters, types.Filter{Name: aws.String("availability-zone"), Values: []string{cfg.AvailabilityZone}})
	}
	p := ec2.NewDescribeSubnetsPaginator(api, &ec2.DescribeSubnetsInput{Filters: filters})
	var subnets []string
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			t.Unread = fmt.Sprintf("the default subnets of %s (ec2:DescribeSubnets: %v)", t.VPCID, err)
			return t
		}
		for _, s := range page.Subnets {
			if id := aws.ToString(s.SubnetId); id != "" {
				subnets = append(subnets, id)
			}
		}
	}
	sort.Strings(subnets)
	t.Subnets = subnets
	t.NoDefaultSubnet = len(subnets) == 0
	return t
}

// bpaCacheTTL is how long a BPA read, and where a launch lands, are reused
// (#1691): long enough that the check the CLI makes before creating anything
// serves Launch's repeat of it and a job array's members, short enough that a
// long-lived caller (spore-host-mcp, lagotto) sees an exclusion created, or
// BPA turned on, within a minute. A failed read is never cached.
const bpaCacheTTL = time.Minute

// bpaNow is the clock the BPA cache reads; a seam for tests.
var bpaNow = time.Now

// bpaCached is one cached BPA read or target, and when it was read.
type bpaCached struct {
	at  time.Time
	val any
}

func bpaLoad(m *sync.Map, key string) (any, bool) {
	v, ok := m.Load(key)
	if !ok {
		return nil, false
	}
	c := v.(bpaCached)
	if bpaNow().Sub(c.at) >= bpaCacheTTL {
		m.Delete(key)
		return nil, false
	}
	return c.val, true
}

func bpaStore(m *sync.Map, key string, val any) {
	m.Store(key, bpaCached{at: bpaNow(), val: val})
}

// BlockPublicAccess reads region's VPC Block Public Access settings (the
// client's region when ""): read-only, through
// ec2:DescribeVpcBlockPublicAccessOptions and, when BPA is on,
// ec2:DescribeVpcBlockPublicAccessExclusions and ec2:DescribeSubnets (#1691).
// A read is reused for bpaCacheTTL; a failed one is not kept, nor one that
// could not read an excluded subnet's VPC (#1702).
func (c *Client) BlockPublicAccess(ctx context.Context, region string) (BlockPublicAccess, error) {
	if region == "" {
		region = c.cfg.Region
	}
	if v, ok := bpaLoad(&c.bpa, region); ok {
		return v.(BlockPublicAccess), nil
	}
	b, err := describeBlockPublicAccess(ctx, c.regionalEC2(region), region)
	if err == nil && !b.subnetVPCsUnread() {
		bpaStore(&c.bpa, region, b)
	}
	return b, err
}

// CheckLaunchBlockPublicAccess is the BPA verdict on a launch of cfg with a
// public IP: where it lands, and whether BPA blocks it there. Blocked, a
// refusal, only in the untouched default VPC (notPristine); where no
// exclusion opens the instance's internet gateway in any other network it
// is Likely, a warning. The error is a failed BPA read only, which leaves
// the verdict unknown.
func (c *Client) CheckLaunchBlockPublicAccess(ctx context.Context, cfg LaunchConfig) (BPACheck, error) {
	if cfg.Region == "" {
		cfg.Region = c.cfg.Region
	}
	b, err := c.BlockPublicAccess(ctx, cfg.Region)
	if err != nil || !b.On() {
		return BPACheck{BPA: b, Remedies: cfg.BlockPublicAccessRemedies}, err
	}
	// A multi-EFA launch naming no subnet launches every interface into
	// SubnetInAZ's choice (prepareLaunch's EFA layout, the CLI's
	// resolveEFASubnet), not into a default subnet EC2 picks: judge that
	// subnet (#1691 review). The choice is deterministic (most free IPs,
	// ties to the lowest ID), so it is the one the launch makes.
	// A subnet spawn chose, here or in the CLI's resolvers (useSubnetChoice).
	chosen := cfg.SubnetChosen
	if multiEFAWithoutSubnet(cfg) {
		choice, err := c.SubnetInAZ(ctx, cfg.Region, cfg.AvailabilityZone, cfg.VPCID)
		if err == nil {
			cfg.SubnetID, chosen = choice.SubnetID, true
		}
	}
	key := strings.Join([]string{cfg.Region, cfg.SubnetID, cfg.AvailabilityZone}, "|")
	var t BPATarget
	if v, ok := bpaLoad(&c.bpaTargets, key); ok {
		t = v.(BPATarget)
	} else {
		t = resolveBPATarget(ctx, c.regionalEC2(cfg.Region), cfg)
		if t.Unread == "" {
			bpaStore(&c.bpaTargets, key, t)
		}
	}
	t.chosen = chosen
	check := exclusionVerdict(b, t, cfg.BlockPublicAccessRemedies)
	if check.Blocked {
		if why := c.notPristine(ctx, b, t); why != "" {
			check.Blocked, check.Likely, check.Unknown = false, true, why
		}
	}
	return check, nil
}

// multiEFAWithoutSubnet reports whether cfg is a launch with more than one
// EFA interface, an AZ and no subnet: its subnet is SubnetInAZ's choice.
func multiEFAWithoutSubnet(cfg LaunchConfig) bool {
	return cfg.SubnetID == "" && cfg.EFAEnabled && cfg.EFAInterfaces > 1 && cfg.AvailabilityZone != ""
}

// pristineNet is what notPristine reads of a VPC, three calls for all its
// subnets: each subnet's owner and route table's other routes, and the
// VPC's endpoints.
type pristineNet struct {
	owners      map[string]string   // subnet -> owner account
	otherRoutes map[string][]string // subnet -> otherRoutes of its route table
	endpoints   []pristineEndpoint  // every VPC endpoint, in any state
}

// pristineEndpoint is one VPC endpoint and its state.
type pristineEndpoint struct{ id, state string }

// carries reports whether the endpoint can carry traffic, or soon may: any
// state but deleted, rejected, failed or expired (#1702). pending,
// pendingAcceptance, deleting, partial and a state spawn does not know
// count, so they keep the VPC from being untouched.
func (e pristineEndpoint) carries() bool {
	for _, dead := range []types.State{types.StateDeleted, types.StateRejected, types.StateFailed, types.StateExpired} {
		if strings.EqualFold(e.state, string(dead)) {
			return false
		}
	}
	return true
}

// pristineAPI is the slice of EC2 readPristine reads, all of which the
// --no-public-ip subnet check already makes.
type pristineAPI interface {
	DescribeSubnets(ctx context.Context, in *ec2.DescribeSubnetsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error)
	DescribeRouteTables(ctx context.Context, in *ec2.DescribeRouteTablesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeRouteTablesOutput, error)
	DescribeVpcEndpoints(ctx context.Context, in *ec2.DescribeVpcEndpointsInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVpcEndpointsOutput, error)
}

// readPristine reads what notPristine judges of vpcID's subnets
// (ec2:DescribeSubnets, ec2:DescribeRouteTables, ec2:DescribeVpcEndpoints).
func readPristine(ctx context.Context, api pristineAPI, vpcID string, subnets []string) (pristineNet, error) {
	p := pristineNet{owners: map[string]string{}, otherRoutes: map[string][]string{}}
	vpc := []types.Filter{{Name: aws.String("vpc-id"), Values: []string{vpcID}}}
	sp := ec2.NewDescribeSubnetsPaginator(api, &ec2.DescribeSubnetsInput{Filters: vpc})
	for sp.HasMorePages() {
		page, err := sp.NextPage(ctx)
		if err != nil {
			return p, fmt.Errorf("ec2:DescribeSubnets: %w", err)
		}
		for _, sn := range page.Subnets {
			p.owners[aws.ToString(sn.SubnetId)] = aws.ToString(sn.OwnerId)
		}
	}
	var tables []types.RouteTable
	rp := ec2.NewDescribeRouteTablesPaginator(api, &ec2.DescribeRouteTablesInput{Filters: vpc})
	for rp.HasMorePages() {
		page, err := rp.NextPage(ctx)
		if err != nil {
			return p, fmt.Errorf("ec2:DescribeRouteTables: %w", err)
		}
		tables = append(tables, page.RouteTables...)
	}
	for _, sn := range subnets {
		if rt := subnetRouteTable(tables, sn); rt != nil {
			p.otherRoutes[sn] = otherRoutes(*rt)
		} else {
			p.otherRoutes[sn] = []string{"no route table"}
		}
	}
	ep := ec2.NewDescribeVpcEndpointsPaginator(api, &ec2.DescribeVpcEndpointsInput{Filters: vpc})
	for ep.HasMorePages() {
		page, err := ep.NextPage(ctx)
		if err != nil {
			return p, fmt.Errorf("ec2:DescribeVpcEndpoints: %w", err)
		}
		for _, e := range page.VpcEndpoints {
			p.endpoints = append(p.endpoints, pristineEndpoint{id: aws.ToString(e.VpcEndpointId), state: string(e.State)})
		}
	}
	return p, nil
}

// bpaCallerAccount is the caller's account, which owns the VPC in the
// refusal case: read once per client (accountIDCached, #1702). A seam for
// tests.
var bpaCallerAccount = func(ctx context.Context, c *Client) (string, error) { return c.accountIDCached(ctx) }

// accountIDCached is GetAccountID, kept on the client once STS answers: the
// account a client's credentials belong to does not change, and the BPA
// check reads it for every refusal and every job array member, where one
// throttled read would turn the refusal into a warning (#1702). A failed
// read is not kept, nor the IMDS fallback's answer, which is the host's
// account and need not be the credentials' (#1702 review).
func (c *Client) accountIDCached(ctx context.Context) (string, error) {
	if v, ok := c.callerAccount.Load("id"); ok {
		return v.(string), nil
	}
	id, fromSTS, err := c.accountID(ctx)
	if err == nil && fromSTS && id != "" {
		c.callerAccount.Store("id", id)
	}
	return id, err
}

// notPristine is why t is not the default VPC as AWS creates it, the one
// case a launch is refused in (the rule above), or "" when it is. Anything
// spawn cannot read is a reason: it then cannot be sure.
func (c *Client) notPristine(ctx context.Context, b BlockPublicAccess, t BPATarget) string {
	if why := pristineReason(b, t, "", nil, pristineNet{}, nil, false); why != "" {
		return why // settled without reading the network
	}
	caller, callerErr := bpaCallerAccount(ctx, c)
	p, readErr := c.pristineNetwork(ctx, t.Region, t.VPCID, t.Subnets)
	return pristineReason(b, t, caller, callerErr, p, readErr, true)
}

// pristineNetwork is readPristine, cached for bpaCacheTTL; a failed read is
// not.
func (c *Client) pristineNetwork(ctx context.Context, region, vpcID string, subnets []string) (pristineNet, error) {
	if region == "" {
		region = c.cfg.Region
	}
	key := region + "|" + vpcID + "|" + strings.Join(subnets, ",")
	if v, ok := bpaLoad(&c.bpaTargets, "pristine|"+key); ok {
		return v.(pristineNet), nil
	}
	p, err := readPristine(ctx, c.regionalEC2(region), vpcID, subnets)
	if err == nil {
		bpaStore(&c.bpaTargets, "pristine|"+key, p)
	}
	return p, err
}

// pristineReason judges t, where no exclusion in effect opens the
// instance's internet gateway, against the rule above: the target read, and
// the default VPC's default subnets; no exclusion on its VPC or a subnet in
// it (or a subnet whose VPC could not be read) but one that cannot open it
// (exclusionTouch); then, when read, the caller's account, each subnet's
// owner and route table, and the VPC's endpoints. "" when every condition
// holds. Pure.
func pristineReason(b BlockPublicAccess, t BPATarget, caller string, callerErr error, p pristineNet, readErr error, read bool) string {
	switch {
	case t.VPCID == "" || len(t.Subnets) == 0:
		return "spawn could not read " + orUnread(t.Unread)
	case !t.DefaultVPC && t.Pinned:
		return fmt.Sprintf("subnet %s is not a default subnet of the default VPC", t.Subnets[0])
	case !t.DefaultVPC:
		return orVPC(t.VPCID) + " is not the default VPC"
	}
	// Settings being updated may be changing the mode, or whether
	// exclusions are allowed: in transition, so not certain (#1702 review).
	if b.State == string(types.VpcBlockPublicAccessStateUpdateInProgress) {
		return fmt.Sprintf("VPC Block Public Access in %s is being updated (update-in-progress), so its mode may be changing", orRegion(b.Region))
	}
	for _, e := range b.Exclusions {
		if why := exclusionTouch(b, t, e); why != "" {
			return why
		}
	}
	if !read {
		return ""
	}
	switch {
	case callerErr != nil:
		return fmt.Sprintf("spawn could not read this account's ID (%v)", callerErr)
	case readErr != nil:
		return fmt.Sprintf("spawn could not read %s's subnets, route tables and endpoints (%v)", orVPC(t.VPCID), readErr)
	}
	for _, sn := range t.Subnets {
		switch owner := p.owners[sn]; {
		case owner == "":
			return fmt.Sprintf("spawn could not read who owns subnet %s", sn)
		case owner != caller:
			return fmt.Sprintf("subnet %s is owned by account %s and shared with this one (%s)", sn, owner, caller)
		}
		if others := p.otherRoutes[sn]; len(others) > 0 {
			return fmt.Sprintf("subnet %s's route table has more than local routes and 0.0.0.0/0 to an internet gateway (%s)",
				sn, strings.Join(others, "; "))
		}
	}
	var live []string
	for _, e := range p.endpoints {
		if e.carries() {
			live = append(live, e.id)
		}
	}
	if len(live) > 0 {
		return fmt.Sprintf("%s has VPC endpoints (%s)", orVPC(t.VPCID), strings.Join(live, ", "))
	}
	return ""
}

// exclusionTouch is why exclusion e keeps t, a launch into the default VPC,
// from being the network as AWS creates it, or "" when e is on neither its
// VPC nor a subnet in it, or provably cannot open its internet gateway
// (#1702). Only a settled exclusion is provable; one in transition, or one
// whose last change failed, may be in any mode, so it counts (#1702 review):
//
//   - delete-complete: it is gone;
//   - where exclusions are not allowed (a declarative policy),
//     disable-complete: AWS has disabled it. In any other state it may
//     still apply, so it counts;
//   - an allow-egress exclusion under block-ingress, which AWS ignores,
//     when settled (create-complete or update-complete). A failed update
//     may have left it in its earlier mode, allow-bidirectional among them;
//   - on a subnet the read found no longer exists;
//   - for a launch that names its subnet, on any other subnet: the
//     instance's traffic leaves through its own subnet, whose route table
//     has only the internet gateway. Not when spawn chose the subnet
//     (BPATarget.chosen): the other subnet is one the caller could launch
//     into.
//
// Any other exclusion on a subnet whose VPC could not be read counts, with
// why it could not be read.
func exclusionTouch(b BlockPublicAccess, t BPATarget, e BPAExclusion) string {
	state := types.VpcBlockPublicAccessExclusionState(e.State)
	settled := state == types.VpcBlockPublicAccessExclusionStateCreateComplete || state == types.VpcBlockPublicAccessExclusionStateUpdateComplete
	switch {
	case state == types.VpcBlockPublicAccessExclusionStateDeleteComplete:
		return ""
	case !b.exclusionsAllowed() && state == types.VpcBlockPublicAccessExclusionStateDisableComplete:
		return ""
	case b.Mode == BPAModeBlockIngress && e.Mode == BPAExclusionAllowEgress && settled:
		return ""
	}
	why := exclusionOnTarget(t, e)
	if why != "" && !b.exclusionsAllowed() {
		why += fmt.Sprintf("; exclusions are not allowed here, but it is %s, not disable-complete, so it may still apply", e.State)
	}
	return why
}

// exclusionOnTarget is why e is on t's VPC or a subnet that could carry its
// traffic (exclusionTouch), or "" when it is not.
func exclusionOnTarget(t BPATarget, e BPAExclusion) string {
	on := fmt.Sprintf("exclusion %s (%s, %s) is on %s", e.ID, e.Mode, e.State, e.resource())
	if e.VPCID != "" {
		if e.VPCID == t.VPCID {
			return on
		}
		return ""
	}
	if e.SubnetID == "" {
		return ""
	}
	for _, sn := range t.Subnets {
		if e.SubnetID == sn {
			return on
		}
	}
	switch {
	case t.Pinned && !t.chosen, e.onNoSubnet():
		return ""
	case e.SubnetVPCID == t.VPCID:
		return on
	case e.SubnetVPCID != "":
		return "" // another VPC's subnet
	case e.SubnetVPCUnread != "":
		return fmt.Sprintf("%s, whose VPC spawn could not read (%s)", on, e.SubnetVPCUnread)
	}
	return on + ", whose VPC spawn did not read"
}

// PreflightBlockPublicAccess checks, before anything is created, whether VPC
// Block Public Access blocks a launch with a public IP from reaching S3 and
// EC2 (#1691). It refuses, wrapping ErrBlockPublicAccess, only in the
// untouched default VPC (CheckLaunchBlockPublicAccess), unless
// cfg.AllowBlockPublicAccess, which prints the refusal instead. Anywhere
// else what BPA may block is warned about, with the explanation and how to
// check, and the launch goes on; so is a failed read. A --no-public-ip
// launch is checked by [Client.PreflightNoPublicIP], which only warns about
// BPA. A line this client has already written is not written again.
func (c *Client) PreflightBlockPublicAccess(ctx context.Context, cfg *LaunchConfig, out io.Writer) (BPACheck, error) {
	if cfg.NoPublicIP {
		return BPACheck{}, nil
	}
	check, err := c.CheckLaunchBlockPublicAccess(ctx, *cfg)
	region := cfg.Region
	if region == "" {
		region = c.cfg.Region
	}
	region = orRegion(region)
	switch {
	case err != nil:
		c.reportPreflightOnce(out, "⚠️  could not check VPC Block Public Access in %s (%v). If it blocks this launch, the instance "+
			"cannot reach S3 or EC2 and retires at boot. More: %s\n", region, err, BlockPublicAccessDocURL)
	case check.Blocked && cfg.AllowBlockPublicAccess:
		// Not the advice to use the override that is in use (#1702).
		c.reportPreflightOnce(out, "⚠️  %v%s\nLaunching anyway (%s): the instance will likely retire at boot.\n",
			ErrBlockPublicAccess, check.explain(true), BlockPublicAccessOverride)
	case check.Blocked:
		return check, fmt.Errorf("%w%s", ErrBlockPublicAccess, check.Explain())
	case check.Likely:
		c.reportPreflightOnce(out, "⚠️  %s\n", check.Warning())
	case check.Unknown != "":
		c.reportPreflightOnce(out, "⚠️  VPC Block Public Access is %s in %s, and %s. If it blocks this launch, the instance "+
			"cannot reach S3 or EC2 and retires at boot. More: %s\n", check.BPA.Mode, region, check.Unknown, BlockPublicAccessDocURL)
	case check.BPA.On() && (check.Target.NoDefaultVPC || check.Target.NoDefaultSubnet):
		c.reportPreflightOnce(out, "⚠️  VPC Block Public Access: %s\n", check.Summary())
	case check.BPA.On():
		c.reportPreflightOnce(out, "✓ VPC Block Public Access: %s\n", check.Summary())
	}
	return check, nil
}

// bpaBlocks is what VPC Block Public Access may block of a subnet's ways
// out for an instance with no public IP (#1691): its NAT gateway or NAT
// instance (nat), and the egress proxy (proxy), each of which reaches the
// internet through an internet gateway, and why. "" for one it does not
// block. Facts for warnings and messages only: the subnet check never
// counts them (#1691 fourth review).
type bpaBlocks struct {
	nat, proxy string
	// natGateway, natInstance and natSubnet are the NAT the route goes to
	// and the subnet BPA judges it by; vpc and publicSubnet are for the
	// proxy's exclusion command.
	natGateway, natInstance, natSubnet, vpc, publicSubnet string
}

// reliedOn are the reasons, among b, for ways out check counted on: the NAT
// route when it met everything, the egress proxy when a need went through
// it.
func (b bpaBlocks) reliedOn(check PrivateCheck) []string {
	var out []string
	if b.nat != "" && check.Network.hasWayOut() {
		out = append(out, b.nat)
	}
	if b.proxy != "" && len(check.ViaEgressProxy) > 0 {
		out = append(out, b.proxy)
	}
	return out
}

// applyBlockPublicAccess is what BPA may block of n's ways out for a
// --no-public-ip launch (bpaBlocks), and what spawn cannot tell, for a
// warning. Where only some of the VPC's public subnets are excluded,
// n.PublicSubnets is narrowed to them, so an egress proxy is placed, or
// reused, only where it can reach the internet: that only helps, and never
// refuses. Pure but for that narrowing.
func applyBlockPublicAccess(n *PrivateNetwork, b BlockPublicAccess) (blocks bpaBlocks, unknown []string) {
	blocks.vpc = n.VPCID
	if len(n.PublicSubnets) > 0 {
		blocks.publicSubnet = n.PublicSubnets[0].SubnetID
	}
	if !b.On() {
		return blocks, nil
	}
	if !b.knownMode() {
		return blocks, []string{fmt.Sprintf("VPC Block Public Access in %s is %q, a mode spawn does not know the effect of", orRegion(b.Region), b.Mode)}
	}
	mode := b.settings()
	switch {
	case n.NATGatewayID != "":
		// The NAT gateway's own subnet is what BPA judges
		// (ec2:DescribeNatGateways); when it could not be read, its VPC
		// alone, and what a subnet of that VPC could change.
		blocks.natGateway, blocks.natSubnet = n.NATGatewayID, n.NATGatewaySubnetID
		switch {
		case b.natGatewayOpen(n.VPCID, n.NATGatewaySubnetID):
		case n.NATGatewaySubnetID == "" && b.subnetExclusionCould(n.VPCID, natOpen):
			unknown = append(unknown, fmt.Sprintf("VPC Block Public Access is %s in %s: NAT gateway %s reaches the internet only if "+
				"its subnet has an exclusion, and spawn could not read which subnet it is in (ec2:DescribeNatGateways)", mode, orRegion(b.Region), n.NATGatewayID))
		default:
			blocks.nat = fmt.Sprintf("VPC Block Public Access (%s) blocks NAT gateway traffic through the internet gateway, "+
				"and no exclusion covers %s", mode, natGatewayScope(*n))
		}
	case n.NATInstanceID != "" && n.NATInstanceProblem == "":
		blocks.natInstance, blocks.natSubnet = n.NATInstanceID, n.NATInstanceSubnetID
		switch {
		case b.internetGatewayOpen(n.VPCID, n.NATInstanceSubnetID):
		case n.NATInstanceSubnetID == "" && b.subnetExclusionCould(n.VPCID, igwOpen):
			unknown = append(unknown, fmt.Sprintf("VPC Block Public Access is %s in %s: NAT instance %s reaches the internet only if "+
				"its subnet has an allow-bidirectional exclusion, and spawn could not tell which subnet it is in", mode, orRegion(b.Region), n.NATInstanceID))
		default:
			blocks.nat = fmt.Sprintf("VPC Block Public Access (%s) blocks the NAT instance's traffic through the internet gateway: "+
				"it needs an allow-bidirectional exclusion on %s", mode, natInstanceScope(*n))
		}
	}
	if len(n.PublicSubnets) > 0 {
		// The egress proxy is an instance with a public IP in one of these:
		// only an excluded one gets it out, so only those are offered to it
		// (deploy.PickSubnet chooses among them, and a proxy found elsewhere
		// is not reused).
		var open []PublicSubnet
		for _, s := range n.PublicSubnets {
			if b.internetGatewayOpen(n.VPCID, s.SubnetID) {
				open = append(open, s)
			}
		}
		switch {
		case len(open) == len(n.PublicSubnets):
		case len(open) > 0:
			n.PublicSubnets = open
		default:
			blocks.proxy = fmt.Sprintf("VPC Block Public Access (%s) blocks the spawn egress proxy, which reaches the "+
				"internet through the internet gateway: no allow-bidirectional exclusion covers %s or its public subnets", mode, orVPC(n.VPCID))
		}
	}
	return blocks, unknown
}

// natGatewayScope names what an exclusion for a NAT gateway would cover.
func natGatewayScope(n PrivateNetwork) string {
	if n.NATGatewaySubnetID != "" {
		return fmt.Sprintf("its subnet %s or %s", n.NATGatewaySubnetID, orVPC(n.VPCID))
	}
	return orVPC(n.VPCID) + " or a subnet in it"
}

// natInstanceScope names where a NAT instance's exclusion goes.
func natInstanceScope(n PrivateNetwork) string {
	if n.NATInstanceSubnetID != "" {
		return fmt.Sprintf("its subnet %s or %s", n.NATInstanceSubnetID, orVPC(n.VPCID))
	}
	return "its subnet or " + orVPC(n.VPCID)
}

// privateRemedies are the account-side ways out for a --no-public-ip launch
// whose NAT route or egress proxy BPA may block.
func privateRemedies(n bpaBlocks, b BlockPublicAccess) string {
	region := orRegionFlag(b.Region)
	var s strings.Builder
	s.WriteString(b.intro() + "\n")
	s.WriteString("If it does, ask the account owner for one of these. An exclusion weakens the control the account owner chose, for one VPC or subnet only:\n")
	switch {
	case !b.exclusionsAllowed():
		s.WriteString("  - an exclusion, which an AWS Organizations declarative policy does not allow here: the organization's administrator has to allow exclusions first\n")
	case n.nat != "" && n.natGateway != "":
		subnet := n.natSubnet
		if subnet == "" {
			subnet = "<nat-gateway-subnet-id>"
		}
		fmt.Fprintf(&s, "  - an allow-egress exclusion for the subnet NAT gateway %s is in (or for %s):\n      %s\n",
			n.natGateway, orVPC(n.vpc), exclusionCommand(region, subnet, BPAExclusionAllowEgress))
	case n.nat != "":
		subnet := n.natSubnet
		if subnet == "" {
			subnet = "<nat-instance-subnet-id>"
		}
		fmt.Fprintf(&s, "  - an allow-bidirectional exclusion for NAT instance %s's subnet:\n      %s\n",
			n.natInstance, exclusionCommand(region, subnet, BPAExclusionAllowBidirectional))
	}
	if n.proxy != "" && b.exclusionsAllowed() {
		subnet := n.publicSubnet
		if subnet == "" {
			subnet = "<public-subnet-id>"
		}
		fmt.Fprintf(&s, "  - for the egress proxy, an allow-bidirectional exclusion for a public subnet of %s (allow-egress is not enough "+
			"for an instance with a public IP):\n      %s\n", orVPC(n.vpc), exclusionCommand(region, subnet, BPAExclusionAllowBidirectional))
	}
	if b.Mode == BPAModeBlockIngress && n.natGateway == "" {
		s.WriteString("  - a route to a NAT gateway: block-ingress lets NAT gateway traffic through\n")
	}
	s.WriteString("  - VPC endpoints for s3 (gateway), ec2, ssm, ssmmessages and ec2messages: endpoint traffic does not use the internet gateway, so BPA does not block it\n")
	fmt.Fprintf(&s, "More: %s", BlockPublicAccessDocURL)
	return s.String()
}

// EgressProxyBlockPublicAccess applies VPC Block Public Access to n, the
// network an egress proxy is about to be placed in outside a launch
// (`spawn egress-proxy upgrade`, #1691), as a --no-public-ip launch's
// subnet check does: PublicSubnets is narrowed to those an
// allow-bidirectional exclusion opens, so the proxy is placed, or reused,
// only where it reaches the internet. When none does, it is refused,
// wrapping ErrBlockPublicAccess (unless allow, which prints why instead),
// only in the untouched default VPC (#1691 fourth review: the same case a
// launch is refused in); anywhere else it is warned about. A failed read,
// or what spawn cannot tell, is warned about on out and leaves n as it was.
func (c *Client) EgressProxyBlockPublicAccess(ctx context.Context, region string, n *PrivateNetwork, allow bool, out io.Writer) error {
	b, err := c.BlockPublicAccess(ctx, region)
	if err != nil {
		fmt.Fprintf(out, "⚠️  could not check VPC Block Public Access in %s (%v). If it is on, it blocks the egress proxy's "+
			"traffic through the internet gateway unless an exclusion covers its subnet. More: %s\n", orRegion(region), err, BlockPublicAccessDocURL)
		return nil
	}
	marked := *n
	// Only the proxy is placed here: the subnet's own NAT route is not used.
	marked.NATGatewayID, marked.NATInstanceID = "", ""
	blocks, unknown := applyBlockPublicAccess(&marked, b)
	for _, u := range unknown {
		fmt.Fprintf(out, "⚠️  %s. More: %s\n", u, BlockPublicAccessDocURL)
	}
	n.PublicSubnets = marked.PublicSubnets
	if blocks.proxy == "" {
		return nil
	}
	var subnets []string
	for _, ps := range n.PublicSubnets {
		subnets = append(subnets, ps.SubnetID)
	}
	t := BPATarget{Region: region, VPCID: n.VPCID, Subnets: subnets}
	var why string
	if def, err := c.isDefaultVPC(ctx, region, n.VPCID); err != nil {
		why = fmt.Sprintf("spawn could not read whether %s is the default VPC (%v)", orVPC(n.VPCID), err)
	} else {
		t.DefaultVPC = def
		why = c.notPristine(ctx, b, t)
	}
	remedy := egressProxyRemedy(b, region, n.VPCID, blocks.publicSubnet)
	switch {
	case why != "":
		fmt.Fprintf(out, "⚠️  VPC Block Public Access may block the new egress proxy: %s. spawn refuses only in an untouched default "+
			"VPC, and %s, so it cannot be sure: if nothing else gets the proxy out, it will not reach the internet. To check, see the "+
			"exclusions (aws ec2 describe-vpc-block-public-access-exclusions --region %s --max-results 100) and the public subnets' "+
			"route tables.\n%s\n", blocks.proxy, why, orRegionFlag(region), remedy)
		return nil
	case allow:
		fmt.Fprintf(out, "⚠️  %s; going ahead (%s): the proxy will not reach the internet. More: %s\n",
			blocks.proxy, BlockPublicAccessOverride, BlockPublicAccessDocURL)
		return nil
	}
	return fmt.Errorf("%w: %s, in the default VPC %s as AWS creates it, where nothing else gets the proxy out.\n%s\n%s\nTo go ahead anyway, %s",
		ErrBlockPublicAccess, blocks.proxy, n.VPCID, b.intro(), remedy, overrideAdvice())
}

// isDefaultVPC reports whether vpcID is region's default VPC
// (ec2:DescribeVpcs).
func (c *Client) isDefaultVPC(ctx context.Context, region, vpcID string) (bool, error) {
	if vpcID == "" {
		return false, errors.New("no VPC")
	}
	out, err := c.regionalEC2(region).DescribeVpcs(ctx, &ec2.DescribeVpcsInput{VpcIds: []string{vpcID}})
	if err != nil {
		return false, fmt.Errorf("ec2:DescribeVpcs: %w", err)
	}
	for _, v := range out.Vpcs {
		if aws.ToString(v.VpcId) == vpcID {
			return aws.ToBool(v.IsDefault), nil
		}
	}
	return false, fmt.Errorf("%s not found", vpcID)
}

// egressProxyRemedy is what to ask the account owner for when BPA blocks
// the egress proxy in vpc.
func egressProxyRemedy(b BlockPublicAccess, region, vpc, subnet string) string {
	if !b.exclusionsAllowed() {
		return "An AWS Organizations declarative policy does not allow exclusions here: the organization's administrator has to allow them first. More: " +
			BlockPublicAccessDocURL
	}
	if subnet == "" {
		subnet = "<public-subnet-id>"
	}
	return fmt.Sprintf("Ask the account owner for an allow-bidirectional exclusion for a public subnet of %s (allow-egress is not "+
		"enough for an instance with a public IP). It weakens the control the account owner chose, for that subnet only:\n    %s\nMore: %s",
		orVPC(vpc), exclusionCommand(orRegionFlag(region), subnet, BPAExclusionAllowBidirectional), BlockPublicAccessDocURL)
}

// reportBlockPublicAccess reads cfg's region's BPA settings and works out
// what they may block of n (applyBlockPublicAccess), narrowing the proxy's
// subnets, and warning on out about what spawn cannot tell and about a
// failed read, which leaves n as it is. Returns the settings read and what
// they may block, for the caller's warnings and messages, whether the
// settings were read, and what it warned (#1699).
func (c *Client) reportBlockPublicAccess(ctx context.Context, cfg LaunchConfig, n *PrivateNetwork, out io.Writer) (BlockPublicAccess, bpaBlocks, bool, []string) {
	b, err := c.BlockPublicAccess(ctx, cfg.Region)
	if err != nil {
		var warned []string
		if n.hasWayOut() || cfg.BootstrapEgress == BootstrapEgressProxy {
			w := fmt.Sprintf("could not check VPC Block Public Access in %s (%v). If it is on, it may block NAT and egress proxy "+
				"traffic through the internet gateway", orRegion(cfg.Region), err)
			warned = append(warned, w)
			c.reportPreflightOnce(out, "⚠️  --no-public-ip: %s. More: %s\n", w, BlockPublicAccessDocURL)
		}
		return b, bpaBlocks{}, false, warned
	}
	blocks, unknown := applyBlockPublicAccess(n, b)
	for _, u := range unknown {
		c.reportPreflightOnce(out, "⚠️  --no-public-ip: %s. More: %s\n", u, BlockPublicAccessDocURL)
	}
	return b, blocks, true, unknown
}
