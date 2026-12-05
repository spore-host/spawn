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
// The rule every refusal follows (#1691 third review): refuse only when the
// launch is certain to be blocked, and warn otherwise, since a wrong refusal
// breaks a launch that works today. Certain is: BPA's mode is block-ingress
// or block-bidirectional, no exclusion in effect covers any subnet the
// instance may land in, and each of those subnets' 0.0.0.0/0 route provably
// goes to an internet gateway (igw-) with no other way out BPA allows (a NAT
// gateway it lets through, or VPC endpoints serving every need). A route to
// anything else (a transit gateway, a virtual private gateway, a peering
// connection, a NAT gateway BPA blocks, none), a route or input spawn could
// not read, or a launch that may land in an open subnet, is a warning. For
// --no-public-ip the NAT route and the egress proxy are marked blocked only
// when certain too (applyBlockPublicAccess). TestBPARefusesOnlyWhenCertain
// walks the matrix.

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
}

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
// whose subnet's VPC could not be read counts; one on another VPC's subnet
// does not. vpcID "" (unknown) counts every one.
func (b BlockPublicAccess) subnetExclusionCould(vpcID string, open func(BlockPublicAccess, string, string) bool) bool {
	if !b.exclusionsAllowed() {
		return false
	}
	for _, e := range b.Exclusions {
		if !e.inEffect() || e.SubnetID == "" {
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
}

// BPACheck is the verdict on a launch with a public IP (#1691).
type BPACheck struct {
	BPA    BlockPublicAccess
	Target BPATarget
	// Blocked: BPA blocks every way the instance has to S3, EC2 and the
	// bootstrap hosts, so it would retire at boot.
	Blocked bool
	// Unknown is why spawn cannot tell whether BPA blocks the launch; "" when
	// it can.
	Unknown string
	// Open are the target's subnets an exclusion opens, when not all are.
	Open []string
	// By is the exclusion that opens the target, when BPA is on and does not
	// block it.
	By *BPAExclusion
	// WayOut is how a pinned subnet's instance reaches S3 and EC2 when its
	// internet gateway is blocked: a NAT gateway BPA lets through, or VPC
	// endpoints (the --no-public-ip subnet check's verdict on it). "" when
	// it does not, or was not needed.
	WayOut string
	// Route is why a pinned subnet has no such way out: its default route,
	// and what its VPC endpoints do not serve. For the refusal.
	Route string
}

// CheckPublicIPLaunch is the exclusion half of the verdict on an instance
// with a public IP landing in t: whether an exclusion in effect opens its
// internet gateway (S3 for the bootstrap, EC2 for spored, the bootstrap's
// hosts outside AWS). Blocked here means only that none opens any subnet the
// instance may land in; it is certain only once each subnet's own route is
// shown to go to an internet gateway with no other way out BPA allows
// (confirmBlocked, from CheckLaunchBlockPublicAccess). A launch that may land
// in an open subnet or a blocked one is unknown, not blocked: refused only
// when certain (#1691 third review). Pure.
func CheckPublicIPLaunch(b BlockPublicAccess, t BPATarget) BPACheck {
	c := BPACheck{BPA: b, Target: t}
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
		c.Unknown = fmt.Sprintf("an exclusion opens %s but not the other subnets EC2 may pick, so launch into it (%s)",
			strings.Join(c.Open, ", "), useSubnet(c.Open[0]))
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
// its mode here, why this launch cannot reach S3 or EC2, and what to ask the
// account owner for.
func (c BPACheck) Explain() string {
	b, t := c.BPA, c.Target
	var s strings.Builder
	fmt.Fprintf(&s, ": the instance would land in %s, which no exclusion in effect opens, and would retire at boot.\n\n", t.where())
	s.WriteString(b.intro() + "\n\n")
	s.WriteString("This launch gives the instance a public IP, so it reaches S3, EC2 and spawn's bootstrap hosts through the " +
		"VPC's internet gateway, the path BPA blocks: the bootstrap cannot download spored from S3, spored cannot read its tags " +
		"or enforce the TTL through EC2, and the instance retires at boot (\"FATAL: no verified bootstrap body\"). It cannot reach " +
		"EC2 to terminate itself either, so it shuts down, which stops it, and its volumes bill until it is terminated.\n" +
		"(Making such an instance terminate instead is spawn#1695.)\n")
	if c.Route != "" {
		s.WriteString("Nothing else gets it out: " + c.Route + ".\n")
	}
	if notes := c.exclusionNotes(); len(notes) > 0 {
		s.WriteString("\n" + strings.Join(notes, "\n") + "\n")
	}
	if len(c.Open) > 0 {
		fmt.Fprintf(&s, "\nAn exclusion already opens %s: launch into it (%s).\n", strings.Join(c.Open, ", "), useSubnet(c.Open[0]))
	}
	s.WriteString("\nAsk the account owner for one of:\n")
	for _, r := range c.remedies() {
		s.WriteString("  - " + r + "\n")
	}
	s.WriteString("\n" + proxyCaveat() + "\n")
	fmt.Fprintf(&s, "%s to launch anyway. More: %s", capitalize(overrideAdvice()), BlockPublicAccessDocURL)
	return s.String()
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
		switch {
		case !b.exclusionsAllowed():
			out = append(out, fmt.Sprintf("Exclusion %s (%s, %s) is not in effect: exclusions are not allowed here.", e.ID, e.Mode, e.resource()))
		case e.pending():
			out = append(out, fmt.Sprintf("Exclusion %s (%s, %s) is %s, not yet in effect: launch again once it is complete.", e.ID, e.Mode, e.resource(), e.State))
		case !e.inEffect():
			out = append(out, fmt.Sprintf("Exclusion %s (%s, %s) is %s, so not in effect.", e.ID, e.Mode, e.resource(), e.State))
		case e.Mode == BPAExclusionAllowEgress:
			out = append(out, fmt.Sprintf("Exclusion %s on %s is allow-egress, which does not open a public IP's traffic: "+
				"under block-ingress AWS ignores it, and under block-bidirectional it lets out only NAT gateway and egress-only "+
				"internet gateway traffic.", e.ID, e.resource()))
		}
	}
	return out
}

// remedies are the account-side ways out for a public-IP launch, each with
// what it costs.
func (c BPACheck) remedies() []string {
	b, t := c.BPA, c.Target
	region := orRegionFlag(b.Region)
	var out []string
	if b.exclusionsAllowed() {
		subnet := "<subnet-id>"
		if len(t.Subnets) > 0 {
			subnet = t.Subnets[0]
		}
		vpc := t.VPCID
		if vpc == "" {
			vpc = "<vpc-id>"
		}
		which := "the subnet or its VPC"
		if !t.Pinned {
			which = "the VPC, or for one of its subnets (then launch into it: " + useSubnet(subnet) + ")"
		}
		out = append(out, "an allow-bidirectional exclusion for "+which+". It lets that VPC or subnet, and only it, "+
			"reach and be reached from the internet again, which weakens the control the account owner chose:\n"+
			"      "+exclusionCommand(region, vpc, BPAExclusionAllowBidirectional)+"\n"+
			"      "+exclusionCommand(region, subnet, BPAExclusionAllowBidirectional)+"\n"+
			"    allow-egress is not enough for a public IP: under block-ingress AWS ignores it, and under block-bidirectional "+
			"it lets out only NAT gateway and egress-only internet gateway traffic.")
	} else {
		out = append(out, "an exclusion, which an AWS Organizations declarative policy does not allow here: the organization's "+
			"administrator has to allow exclusions first, which weakens the control they chose.")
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
	switch {
	case !b.On():
		return "off in " + orRegion(b.Region)
	case t.NoDefaultVPC:
		return fmt.Sprintf("%s in %s; a launch with no subnet has no default VPC to land in, so pass %s (BPA is checked there)",
			b.Mode, orRegion(b.Region), useSubnet("<subnet-id>"))
	case t.NoDefaultSubnet:
		in := ""
		if t.AvailabilityZone != "" {
			in = " in " + t.AvailabilityZone
		}
		return fmt.Sprintf("%s in %s; the default VPC %s has no default subnet%s for a launch with no subnet, so pass %s (BPA is checked there)",
			b.Mode, orRegion(b.Region), t.VPCID, in, useSubnet("<subnet-id>"))
	case c.Unknown != "":
		return fmt.Sprintf("%s in %s; spawn cannot tell whether it blocks a launch: %s", b.Mode, orRegion(b.Region), c.Unknown)
	case c.Blocked:
		var s strings.Builder
		fmt.Fprintf(&s, "%s in %s blocks a launch with a public IP into %s: the instance cannot reach S3 or EC2 and retires at boot. ",
			b.settings(), orRegion(b.Region), t.where())
		if len(c.Open) > 0 {
			fmt.Fprintf(&s, "An exclusion opens %s: launch into it (%s). ", strings.Join(c.Open, ", "), useSubnet(c.Open[0]))
		}
		vpc := t.VPCID
		if vpc == "" {
			vpc = "<vpc-id>"
		}
		if b.exclusionsAllowed() {
			fmt.Fprintf(&s, "Ask the account owner for an allow-bidirectional exclusion, which weakens the control they chose (`%s`), ",
				exclusionCommand(b.Region, vpc, BPAExclusionAllowBidirectional))
		} else {
			s.WriteString("Exclusions are not allowed here (a declarative policy); ask the organization's administrator, ")
		}
		if b.Mode == BPAModeBlockBidirectional {
			s.WriteString("or launch with " + privateInto() + " into a subnet with VPC endpoints, or behind a NAT gateway whose subnet has an allow-egress exclusion. ")
		} else {
			s.WriteString("or launch with " + privateInto() + " into a subnet behind a NAT gateway or with VPC endpoints. ")
		}
		s.WriteString(proxyCaveat() + " " + BlockPublicAccessDocURL)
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
// filter, not SubnetIds, so a deleted subnet is not an error. Best effort: one
// it cannot read keeps "" and counts as any VPC's.
func readExclusionSubnetVPCs(ctx context.Context, api bpaAPI, ex []BPAExclusion) {
	var ids []string
	for _, e := range ex {
		if e.SubnetID != "" {
			ids = append(ids, e.SubnetID)
		}
	}
	vpcOf := map[string]string{}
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
				break
			}
			for _, sn := range page.Subnets {
				vpcOf[aws.ToString(sn.SubnetId)] = aws.ToString(sn.VpcId)
			}
		}
	}
	for i := range ex {
		if ex[i].SubnetID != "" {
			ex[i].SubnetVPCID = vpcOf[ex[i].SubnetID]
		}
	}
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
	t.VPCID = aws.ToString(vpcs.Vpcs[0].VpcId)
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
// A read is reused for bpaCacheTTL; a failed one is not kept.
func (c *Client) BlockPublicAccess(ctx context.Context, region string) (BlockPublicAccess, error) {
	if region == "" {
		region = c.cfg.Region
	}
	if v, ok := bpaLoad(&c.bpa, region); ok {
		return v.(BlockPublicAccess), nil
	}
	b, err := describeBlockPublicAccess(ctx, c.regionalEC2(region), region)
	if err == nil {
		bpaStore(&c.bpa, region, b)
	}
	return b, err
}

// CheckLaunchBlockPublicAccess is the BPA verdict on a launch of cfg with a
// public IP: where it lands, and whether BPA blocks it there. Blocked only
// when certain (the rule above): when no exclusion opens the subnets the
// instance may land in, each one's route is read, and the launch is refused
// only if every one sends 0.0.0.0/0 to an internet gateway with no other way
// out, as the --no-public-ip subnet check would count one (a NAT gateway BPA
// lets through, or VPC endpoints): internet are needs only a NAT route meets
// beyond what cfg names, and a cfg with no AMI leaves the image's aws CLI
// need unknown. The error is a failed BPA read only, which leaves the
// verdict unknown.
func (c *Client) CheckLaunchBlockPublicAccess(ctx context.Context, cfg LaunchConfig, internet []string) (BPACheck, error) {
	if cfg.Region == "" {
		cfg.Region = c.cfg.Region
	}
	b, err := c.BlockPublicAccess(ctx, cfg.Region)
	if err != nil || !b.On() {
		return BPACheck{BPA: b}, err
	}
	// A multi-EFA launch naming no subnet launches every interface into
	// SubnetInAZ's choice (prepareLaunch's EFA layout, the CLI's
	// resolveEFASubnet), not into a default subnet EC2 picks: judge that
	// subnet (#1691 review). The choice is deterministic (most free IPs,
	// ties to the lowest ID), so it is the one the launch makes.
	if multiEFAWithoutSubnet(cfg) {
		choice, err := c.SubnetInAZ(ctx, cfg.Region, cfg.AvailabilityZone, cfg.VPCID)
		if err == nil {
			cfg.SubnetID = choice.SubnetID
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
	check := CheckPublicIPLaunch(b, t)
	if check.Blocked {
		// Certain only once every subnet the instance may land in is shown
		// to route 0.0.0.0/0 to an internet gateway with no other way out.
		cliNeed, amiKnown := "", cfg.AMI != ""
		if amiKnown {
			cliNeed = c.imageAWSCLINeed(ctx, cfg).need
		}
		var verdicts []subnetVerdict
		for _, subnet := range t.Subnets {
			n, err := c.DescribePrivateNetwork(ctx, cfg.Region, subnet)
			need := ""
			if err == nil && !n.hasWayOut() {
				need = cliNeed
			}
			v := judgeSubnet(subnet, n, err, check.BPA, cfg, internet, need, amiKnown)
			verdicts = append(verdicts, v)
			if v.unknown != "" {
				break // the verdict is unknown now, whatever the rest say
			}
		}
		check = confirmBlocked(check, verdicts)
	}
	return check, nil
}

// multiEFAWithoutSubnet reports whether cfg is a launch with more than one
// EFA interface, an AZ and no subnet: its subnet is SubnetInAZ's choice.
func multiEFAWithoutSubnet(cfg LaunchConfig) bool {
	return cfg.SubnetID == "" && cfg.EFAEnabled && cfg.EFAInterfaces > 1 && cfg.AvailabilityZone != ""
}

// subnetVerdict is what one subnet's own network says about an instance
// with a public IP in it that no exclusion opens: certainly blocked, served
// anyway, or unknown.
type subnetVerdict struct {
	subnet  string
	certain bool   // 0.0.0.0/0 goes to an internet gateway, and nothing BPA allows gets it out
	route   string // why, when certain
	wayOut  string // how it gets out anyway
	unknown string // why spawn cannot tell
}

// judgeSubnet decides for subnet, whose network is n (readErr when it could
// not be read). Certain only when its 0.0.0.0/0 provably goes to an igw-
// and neither a NAT gateway BPA lets through nor VPC endpoints serve every
// need (CheckPrivateNetwork on the network BPA has marked); cliNeed is the
// image's AWS CLI download need, and amiKnown false means the image could
// not be judged (a rebuilt config), which leaves an endpoint-only way out
// unknown rather than counted. Anything else (a route to a transit gateway,
// a virtual private gateway, a peering connection, an instance, none, or an
// unread one) is not BPA's path to judge: unknown at most. Pure.
func judgeSubnet(subnet string, n PrivateNetwork, readErr error, b BlockPublicAccess, cfg LaunchConfig, needs []string, cliNeed string, amiKnown bool) subnetVerdict {
	v := subnetVerdict{subnet: subnet}
	if readErr != nil {
		v.unknown = fmt.Sprintf("the route of subnet %s could not be read (ec2:DescribeRouteTables, ec2:DescribeVpcEndpoints: %v)", subnet, readErr)
		return v
	}
	marked := n
	notes := applyBlockPublicAccess(&marked, b)
	marked.PublicSubnets, marked.EgressProxyBlocked = nil, "" // no proxy without --no-public-ip
	if n.InternetGatewayID == "" {
		switch {
		case (n.NATGatewayID != "" || n.NATInstanceID != "") && marked.NATBlocked != "":
			v.unknown = fmt.Sprintf("subnet %s sends 0.0.0.0/0 to %s, and %s", subnet, natTarget(n), marked.NATBlocked)
		case len(notes) > 0:
			v.unknown = strings.Join(notes, "; ")
		case n.NATGatewayID != "" || (n.NATInstanceID != "" && n.NATInstanceProblem == ""):
			v.wayOut = "subnet " + subnet + " leaves through " + natTarget(n)
		case n.DefaultRoute != "":
			v.unknown = fmt.Sprintf("subnet %s sends 0.0.0.0/0 to %s, not to an internet gateway, so BPA is not on that path; "+
				"spawn cannot tell whether it reaches S3 and EC2", subnet, n.DefaultRoute)
		default:
			v.unknown = fmt.Sprintf("subnet %s's route table %s has no 0.0.0.0/0 route, so the instance reaches only what VPC endpoints "+
				"serve; BPA is not on that path", subnet, orNone(n.RouteTableID))
		}
		return v
	}
	all := append([]string(nil), needs...)
	if cliNeed != "" {
		all = append(all, cliNeed)
	}
	pc := CheckPrivateNetwork(marked, cfg, all)
	switch {
	case pc.OK() && !amiKnown:
		v.unknown = fmt.Sprintf("subnet %s's VPC endpoints serve S3 and EC2, but spawn could not check the image for an aws CLI, "+
			"which it would download through the blocked internet gateway", subnet)
	case pc.OK():
		v.wayOut = strings.Join(pc.Met, "; ")
	case len(notes) > 0:
		v.unknown = strings.Join(notes, "; ")
	default:
		v.certain, v.route = true, routeNote(marked, pc)
	}
	return v
}

// natTarget names a network's NAT gateway or NAT instance.
func natTarget(n PrivateNetwork) string {
	if n.NATGatewayID != "" {
		return "NAT gateway " + n.NATGatewayID
	}
	return "NAT instance " + n.NATInstanceID
}

// confirmBlocked settles a check CheckPublicIPLaunch found Blocked (no
// exclusion opens any subnet the instance may land in) with each subnet's
// own verdict: blocked only when every one is certain (#1691 third review).
// One that gets out anyway, beside one that does not, is unknown (EC2
// picks); every one getting out passes. With no subnets to judge it is
// unknown. Pure.
func confirmBlocked(check BPACheck, verdicts []subnetVerdict) BPACheck {
	if !check.Blocked {
		return check
	}
	if len(verdicts) == 0 {
		check.Blocked = false
		check.Unknown = "spawn could not list the subnets the instance may land in, so it cannot show their routes go to an internet gateway BPA blocks"
		return check
	}
	var unknown, ways, served, blocked []string
	for _, v := range verdicts {
		switch {
		case v.unknown != "":
			unknown = append(unknown, v.unknown)
		case v.certain:
			blocked = append(blocked, v.subnet)
		default:
			ways = append(ways, v.wayOut)
			served = append(served, v.subnet)
		}
	}
	switch {
	case len(unknown) > 0:
		check.Blocked = false
		check.Unknown = strings.Join(unknown, "; ")
	case len(blocked) == 0:
		check.Blocked = false
		check.WayOut = strings.Join(ways, "; ")
	case len(served) > 0:
		check.Blocked = false
		check.Unknown = fmt.Sprintf("BPA blocks %s, but %s gets out (%s), and EC2 picks among them: launch into it (%s)",
			strings.Join(blocked, ", "), strings.Join(served, ", "), strings.Join(ways, "; "), useSubnet(served[0]))
	default:
		check.Route = verdicts[0].route
	}
	return check
}

// routeNote says why a pinned subnet has no way out but its blocked internet
// gateway: its default route, and what its VPC endpoints do not serve.
func routeNote(n PrivateNetwork, pc PrivateCheck) string {
	var parts []string
	switch {
	case n.NATBlocked != "" && n.NATGatewayID != "":
		parts = append(parts, fmt.Sprintf("subnet %s's route table %s sends 0.0.0.0/0 to NAT gateway %s, but %s",
			n.SubnetID, orNone(n.RouteTableID), n.NATGatewayID, n.NATBlocked))
	case n.NATBlocked != "":
		parts = append(parts, fmt.Sprintf("subnet %s's route table %s sends 0.0.0.0/0 to %s, but %s",
			n.SubnetID, orNone(n.RouteTableID), n.DefaultRoute, n.NATBlocked))
	case n.DefaultRoute != "":
		parts = append(parts, fmt.Sprintf("subnet %s's route table %s sends 0.0.0.0/0 to %s", n.SubnetID, orNone(n.RouteTableID), n.DefaultRoute))
	default:
		parts = append(parts, fmt.Sprintf("subnet %s's route table %s has no 0.0.0.0/0 route", n.SubnetID, orNone(n.RouteTableID)))
	}
	var missing []string
	for _, m := range pc.Missing {
		missing = append(missing, strings.SplitN(m, ":", 2)[0])
	}
	if len(missing) > 0 {
		parts = append(parts, "and no VPC endpoint serves "+strings.Join(missing, ", "))
	}
	return strings.Join(parts, ", ")
}

// PreflightBlockPublicAccess checks, before anything is created, that VPC
// Block Public Access lets a launch with a public IP reach S3 and EC2 (#1691).
// It refuses one BPA blocks, wrapping ErrBlockPublicAccess, unless
// cfg.AllowBlockPublicAccess, which prints the refusal instead. internet are
// needs only a NAT route meets beyond what cfg names, for a pinned subnet's
// other ways out (CheckLaunchBlockPublicAccess). A failed read
// is unknown, not blocked: it is warned about and the launch goes on. A
// --no-public-ip launch is checked by [Client.PreflightNoPublicIP], with its
// subnet's network. A line this client has already written is not written
// again.
func (c *Client) PreflightBlockPublicAccess(ctx context.Context, cfg *LaunchConfig, internet []string, out io.Writer) (BPACheck, error) {
	if cfg.NoPublicIP {
		return BPACheck{}, nil
	}
	check, err := c.CheckLaunchBlockPublicAccess(ctx, *cfg, internet)
	region := cfg.Region
	if region == "" {
		region = c.cfg.Region
	}
	region = orRegion(region)
	switch {
	case err != nil:
		c.reportPreflightOnce(out, "⚠️  could not check VPC Block Public Access in %s (%v). If it blocks this launch, the instance "+
			"cannot reach S3 or EC2 and retires at boot. More: %s\n", region, err, BlockPublicAccessDocURL)
	case check.Unknown != "":
		c.reportPreflightOnce(out, "⚠️  VPC Block Public Access is %s in %s, and %s. If it blocks this launch, the instance "+
			"cannot reach S3 or EC2 and retires at boot. More: %s\n", check.BPA.Mode, region, check.Unknown, BlockPublicAccessDocURL)
	case check.Blocked && cfg.AllowBlockPublicAccess:
		c.reportPreflightOnce(out, "⚠️  %v%s\nLaunching anyway (%s): the instance will likely retire at boot.\n",
			ErrBlockPublicAccess, check.Explain(), BlockPublicAccessOverride)
	case check.Blocked:
		return check, fmt.Errorf("%w%s", ErrBlockPublicAccess, check.Explain())
	case check.BPA.On() && (check.Target.NoDefaultVPC || check.Target.NoDefaultSubnet):
		c.reportPreflightOnce(out, "⚠️  VPC Block Public Access: %s\n", check.Summary())
	case check.WayOut != "":
		c.reportPreflightOnce(out, "✓ VPC Block Public Access is %s in %s and blocks the internet gateway of subnet %s, but it is "+
			"served without one: %s\n", check.BPA.Mode, region, strings.Join(check.Target.Subnets, ", "), check.WayOut)
	case check.BPA.On():
		c.reportPreflightOnce(out, "✓ VPC Block Public Access: %s\n", check.Summary())
	}
	return check, nil
}

// applyBlockPublicAccess marks what BPA blocks of n's ways out for a
// --no-public-ip launch (#1691): its NAT gateway or NAT instance
// (NATBlocked), and the egress proxy (EgressProxyBlocked), each of which
// reaches the internet through an internet gateway. VPC endpoints are not
// blocked. Where only some of the VPC's public subnets are excluded,
// PublicSubnets is narrowed to them, so an egress proxy is placed, or
// reused, only where it can reach the internet. Returns what spawn cannot
// tell, for a warning. Pure.
func applyBlockPublicAccess(n *PrivateNetwork, b BlockPublicAccess) (unknown []string) {
	if !b.On() {
		return nil
	}
	if !b.knownMode() {
		return []string{fmt.Sprintf("VPC Block Public Access in %s is %q, a mode spawn does not know the effect of", orRegion(b.Region), b.Mode)}
	}
	mode := b.settings()
	switch {
	case n.NATGatewayID != "":
		// The NAT gateway's own subnet is what BPA judges
		// (ec2:DescribeNatGateways); when it could not be read, its VPC
		// alone, and what a subnet of that VPC could change.
		switch {
		case b.natGatewayOpen(n.VPCID, n.NATGatewaySubnetID):
		case n.NATGatewaySubnetID == "" && b.subnetExclusionCould(n.VPCID, natOpen):
			unknown = append(unknown, fmt.Sprintf("VPC Block Public Access is %s in %s: NAT gateway %s reaches the internet only if "+
				"its subnet has an exclusion, and spawn could not read which subnet it is in (ec2:DescribeNatGateways)", mode, orRegion(b.Region), n.NATGatewayID))
		default:
			n.NATBlocked = fmt.Sprintf("VPC Block Public Access (%s) blocks NAT gateway traffic through the internet gateway, "+
				"and no exclusion covers %s", mode, natGatewayScope(*n))
		}
	case n.NATInstanceID != "" && n.NATInstanceProblem == "":
		switch {
		case b.internetGatewayOpen(n.VPCID, n.NATInstanceSubnetID):
		case n.NATInstanceSubnetID == "" && b.subnetExclusionCould(n.VPCID, igwOpen):
			unknown = append(unknown, fmt.Sprintf("VPC Block Public Access is %s in %s: NAT instance %s reaches the internet only if "+
				"its subnet has an allow-bidirectional exclusion, and spawn could not tell which subnet it is in", mode, orRegion(b.Region), n.NATInstanceID))
		default:
			n.NATBlocked = fmt.Sprintf("VPC Block Public Access (%s) blocks the NAT instance's traffic through the internet gateway: "+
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
			n.EgressProxyBlocked = fmt.Sprintf("VPC Block Public Access (%s) blocks the spawn egress proxy, which reaches the "+
				"internet through the internet gateway: no allow-bidirectional exclusion covers %s or its public subnets", mode, orVPC(n.VPCID))
		}
	}
	return unknown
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

// blockedWaysOut names what BPA blocks of n, for a message.
func blockedWaysOut(n PrivateNetwork) string {
	var out []string
	switch {
	case n.NATBlocked != "" && n.NATGatewayID != "":
		out = append(out, "NAT gateway "+n.NATGatewayID)
	case n.NATBlocked != "":
		out = append(out, "NAT instance "+n.NATInstanceID)
	}
	if n.EgressProxyBlocked != "" {
		out = append(out, "the spawn egress proxy")
	}
	return strings.Join(out, " and ")
}

// privateRemedies are the account-side ways out for a --no-public-ip launch
// whose NAT route or egress proxy BPA blocks.
func privateRemedies(n PrivateNetwork, b BlockPublicAccess) string {
	region := orRegionFlag(b.Region)
	var s strings.Builder
	s.WriteString(b.intro() + "\n")
	s.WriteString("Ask the account owner for one of these. An exclusion weakens the control the account owner chose, for one VPC or subnet only:\n")
	switch {
	case !b.exclusionsAllowed():
		s.WriteString("  - an exclusion, which an AWS Organizations declarative policy does not allow here: the organization's administrator has to allow exclusions first\n")
	case n.NATBlocked != "" && n.NATGatewayID != "":
		subnet := n.NATGatewaySubnetID
		if subnet == "" {
			subnet = "<nat-gateway-subnet-id>"
		}
		fmt.Fprintf(&s, "  - an allow-egress exclusion for the subnet NAT gateway %s is in (or for %s):\n      %s\n",
			n.NATGatewayID, orVPC(n.VPCID), exclusionCommand(region, subnet, BPAExclusionAllowEgress))
	case n.NATBlocked != "":
		subnet := n.NATInstanceSubnetID
		if subnet == "" {
			subnet = "<nat-instance-subnet-id>"
		}
		fmt.Fprintf(&s, "  - an allow-bidirectional exclusion for NAT instance %s's subnet:\n      %s\n",
			n.NATInstanceID, exclusionCommand(region, subnet, BPAExclusionAllowBidirectional))
	}
	if n.EgressProxyBlocked != "" && b.exclusionsAllowed() {
		subnet := "<public-subnet-id>"
		if len(n.PublicSubnets) > 0 {
			subnet = n.PublicSubnets[0].SubnetID
		}
		fmt.Fprintf(&s, "  - for the egress proxy, an allow-bidirectional exclusion for a public subnet of %s (allow-egress is not enough "+
			"for an instance with a public IP):\n      %s\n", orVPC(n.VPCID), exclusionCommand(region, subnet, BPAExclusionAllowBidirectional))
	}
	if b.Mode == BPAModeBlockIngress && n.NATGatewayID == "" {
		s.WriteString("  - a route to a NAT gateway: block-ingress lets NAT gateway traffic through\n")
	}
	s.WriteString("  - VPC endpoints for what the list names: endpoint traffic does not use the internet gateway, so BPA does not block it\n")
	fmt.Fprintf(&s, "More: %s", BlockPublicAccessDocURL)
	return s.String()
}

// EgressProxyBlockPublicAccess applies VPC Block Public Access to n, the
// network an egress proxy is about to be placed in outside a launch
// (`spawn egress-proxy upgrade`, #1691 third review), as a --no-public-ip
// launch's subnet check does: PublicSubnets is narrowed to those an
// allow-bidirectional exclusion opens, so the proxy is placed, or reused,
// only where it reaches the internet. When none does, the proxy certainly
// cannot (it has a public IP in a subnet that routes to the internet
// gateway), and it is refused, wrapping ErrBlockPublicAccess, unless allow,
// which prints why instead. A failed read, or what spawn cannot tell, is
// warned about on out and leaves n as it was.
func (c *Client) EgressProxyBlockPublicAccess(ctx context.Context, region string, n *PrivateNetwork, allow bool, out io.Writer) error {
	b, err := c.BlockPublicAccess(ctx, region)
	if err != nil {
		fmt.Fprintf(out, "⚠️  could not check VPC Block Public Access in %s (%v). If it is on, it blocks the egress proxy's "+
			"traffic through the internet gateway unless an exclusion covers its subnet. More: %s\n", orRegion(region), err, BlockPublicAccessDocURL)
		return nil
	}
	marked := *n
	// Only the proxy is placed here: the subnet's own NAT route is not used.
	marked.NATGatewayID, marked.NATInstanceID, marked.NATGatewaySubnetID, marked.NATInstanceSubnetID = "", "", "", ""
	for _, u := range applyBlockPublicAccess(&marked, b) {
		fmt.Fprintf(out, "⚠️  %s. More: %s\n", u, BlockPublicAccessDocURL)
	}
	n.PublicSubnets = marked.PublicSubnets
	if marked.EgressProxyBlocked == "" {
		return nil
	}
	if allow {
		fmt.Fprintf(out, "⚠️  %s; going ahead (%s): the proxy will not reach the internet. More: %s\n",
			marked.EgressProxyBlocked, BlockPublicAccessOverride, BlockPublicAccessDocURL)
		return nil
	}
	var s strings.Builder
	if b.exclusionsAllowed() {
		subnet := "<public-subnet-id>"
		if len(marked.PublicSubnets) > 0 {
			subnet = marked.PublicSubnets[0].SubnetID
		}
		fmt.Fprintf(&s, "Ask the account owner for an allow-bidirectional exclusion for a public subnet of %s (allow-egress is not "+
			"enough for an instance with a public IP). It weakens the control the account owner chose, for that subnet only:\n    %s\n",
			orVPC(n.VPCID), exclusionCommand(orRegionFlag(region), subnet, BPAExclusionAllowBidirectional))
	} else {
		s.WriteString("An AWS Organizations declarative policy does not allow exclusions here: the organization's administrator has to allow them first.\n")
	}
	fmt.Fprintf(&s, "To go ahead anyway, %s. More: %s", overrideAdvice(), BlockPublicAccessDocURL)
	return fmt.Errorf("%w: %s.\n%s\n%s", ErrBlockPublicAccess, marked.EgressProxyBlocked, b.intro(), s.String())
}

// reportBlockPublicAccess reads cfg's region's BPA settings and marks what
// they block of n (applyBlockPublicAccess), warning on out about what spawn
// cannot tell, and about a failed read, which leaves n as it is. With
// cfg.AllowBlockPublicAccess nothing is marked: what BPA blocks is warned
// about instead. Returns the settings read.
func (c *Client) reportBlockPublicAccess(ctx context.Context, cfg LaunchConfig, n *PrivateNetwork, out io.Writer) BlockPublicAccess {
	b, err := c.BlockPublicAccess(ctx, cfg.Region)
	if err != nil {
		if n.hasWayOut() || cfg.BootstrapEgress == BootstrapEgressProxy {
			c.reportPreflightOnce(out, "⚠️  --no-public-ip: could not check VPC Block Public Access in %s (%v). If it is on, it blocks "+
				"NAT and egress proxy traffic through the internet gateway. More: %s\n", orRegion(cfg.Region), err, BlockPublicAccessDocURL)
		}
		return b
	}
	marked := *n
	for _, u := range applyBlockPublicAccess(&marked, b) {
		c.reportPreflightOnce(out, "⚠️  --no-public-ip: %s. More: %s\n", u, BlockPublicAccessDocURL)
	}
	if !cfg.AllowBlockPublicAccess {
		*n = marked
		return b
	}
	// The override trusts the NAT route and the proxy BPA blocks, but where
	// only some public subnets are excluded the proxy still goes in one of
	// those: that narrowing costs nothing and gets it out (#1691 review).
	n.PublicSubnets = marked.PublicSubnets
	for _, why := range []string{marked.NATBlocked, marked.EgressProxyBlocked} {
		if why != "" {
			c.reportPreflightOnce(out, "⚠️  --no-public-ip: %s; launching anyway (%s). More: %s\n", why, BlockPublicAccessOverride, BlockPublicAccessDocURL)
		}
	}
	return b
}
