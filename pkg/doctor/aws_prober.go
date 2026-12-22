package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/lifecycle"

	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/awsfault"
	spawnconfig "github.com/spore-host/spawn/pkg/config"
	"github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
	"github.com/spore-host/spawn/pkg/orgaccount"
	"github.com/spore-host/spawn/pkg/sshkey"
	"github.com/spore-host/spawn/pkg/sweep"
	truffleaws "github.com/spore-host/truffle/pkg/aws"
)

// awsProber is the real (read-only) Prober backed by the AWS client. It lives in
// pkg/doctor (not cmd) so the direct AWS SDK service imports it needs stay out of
// the thin cmd layer (the cmd/ SDK-import guard, #326/#327).
type awsProber struct {
	client       *aws.Client
	cfg          awssdk.Config
	spawnVersion string
}

// NewAWSProber builds the real prober. spawnVersion is passed in because the
// version string lives in the cmd package (ldflags-injected), and pkg/ must not
// depend on cmd/.
func NewAWSProber(client *aws.Client, spawnVersion string) Prober {
	return &awsProber{client: client, cfg: client.Config(), spawnVersion: spawnVersion}
}

func (p *awsProber) SpawnVersion() string { return p.spawnVersion }

func (p *awsProber) TruffleAvailable() (string, error) {
	path, err := exec.LookPath("truffle")
	if err != nil {
		return "", fmt.Errorf("truffle not found on PATH")
	}
	out, _ := exec.Command(path, "--version").Output()
	// truffle prints its version, then "Git Commit:" and "Build Date:" lines.
	// Only the first is the detail; the rest read as unmarked checks in the
	// text report (#1140).
	v := firstLine(string(out))
	if v == "" {
		v = path
	}
	return v, nil
}

// firstLine is the first non-blank line of a tool's --version output, trimmed.
func firstLine(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if l := strings.TrimSpace(line); l != "" {
			return l
		}
	}
	return ""
}

func (p *awsProber) AWSCLIAvailable() (string, error) {
	path, err := exec.LookPath("aws")
	if err != nil {
		return "", fmt.Errorf("aws CLI not found on PATH")
	}
	out, _ := exec.Command(path, "--version").Output()
	return firstLine(string(out)), nil
}

func (p *awsProber) SSHKeyPresent() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	// Mirror sshkey.Resolve's default search (id_ed25519 then id_rsa).
	for _, name := range []string{"id_ed25519", "id_rsa", "id_ecdsa"} {
		pub := filepath.Join(home, ".ssh", name+".pub")
		if _, err := os.Stat(pub); err == nil {
			return "~/.ssh/" + name, nil
		}
	}
	// sshkey.Resolve also covers a managed key; treat its absence as a warn.
	if _, err := sshkey.Resolve(home, ""); err == nil {
		return "managed key (~/.spawn/keys)", nil
	}
	return "", fmt.Errorf("no default SSH key in ~/.ssh")
}

func (p *awsProber) Credentials(ctx context.Context) (string, error) {
	return p.client.GetAccountID(ctx)
}

func (p *awsProber) ExpectedAccount() string {
	return spawnconfig.SharedConfig().Account
}

func (p *awsProber) Region(ctx context.Context) (string, error) {
	if p.cfg.Region == "" {
		return "", fmt.Errorf("no region resolved from --region, AWS_REGION, or profile")
	}
	return p.cfg.Region, nil
}

// authorizedOrDryRunOK interprets the result of a DryRun RunInstances. The goal
// is to distinguish "you may launch" from "you may not" without launching:
//   - DryRunOperation → authorized (the canonical dry-run success).
//   - Unauthorized/AccessDenied → the real failure we want to report.
//   - Parameter-validation errors (e.g. InvalidAMIID.*) mean the request reached
//     parameter validation, i.e. it was NOT rejected for authorization — treat as
//     authorized. (We pass a placeholder AMI id to avoid resolving a real one.)
func authorizedOrDryRunOK(err error) error {
	if err == nil {
		return nil
	}
	var apiErr smithy.APIError
	if ok := errors.As(err, &apiErr); ok {
		code := apiErr.ErrorCode()
		switch {
		case code == "DryRunOperation":
			return nil // authorized
		case code == "UnauthorizedOperation" || strings.HasPrefix(code, "AccessDenied"):
			// The SDK error kept in the chain, so doctor can class it.
			return fmt.Errorf("%s: %w", code, err)
		case strings.HasPrefix(code, "InvalidAMIID") || strings.HasPrefix(code, "InvalidParameter") || code == "MissingParameter":
			return nil // reached parameter validation → not an authz rejection
		}
	}
	return err
}

func (p *awsProber) EC2Describe(ctx context.Context) error {
	cli := ec2.NewFromConfig(p.cfg)
	_, err := cli.DescribeInstances(ctx, &ec2.DescribeInstancesInput{MaxResults: awssdk.Int32(5)})
	return err
}

// probeInstanceType is the instance type EC2LaunchPermission's DryRun
// asks for, and probeAltInstanceType the one it retries with when that one
// is refused, to tell an instance-type restriction from a refusal of
// RunInstances itself.
const (
	probeInstanceType    = ec2types.InstanceTypeT3Micro
	probeAltInstanceType = ec2types.InstanceTypeM5Large
)

// ErrInstanceTypeRestricted is wrapped by EC2LaunchPermission when
// RunInstances is refused for the probe's instance type but allowed for
// another: an instance-type restriction, and the type a launch asks for may
// be allowed, so a warning, not a failure (#1699 targeted check).
var ErrInstanceTypeRestricted = errors.New("RunInstances is restricted by instance type")

func (p *awsProber) EC2LaunchPermission(ctx context.Context) error {
	cli := ec2.NewFromConfig(p.cfg)
	// DryRun RunInstances: AWS validates permissions without launching anything.
	// An authorized caller gets DryRunOperation; an unauthorized one gets
	// UnauthorizedOperation. We pass a syntactically-valid but never-executed request.
	dryRun := func(t ec2types.InstanceType) error {
		_, err := cli.RunInstances(ctx, &ec2.RunInstancesInput{
			DryRun:       awssdk.Bool(true),
			MaxCount:     awssdk.Int32(1),
			MinCount:     awssdk.Int32(1),
			InstanceType: t,
			ImageId:      awssdk.String("ami-00000000000000000"),
		})
		return authorizedOrDryRunOK(err)
	}
	return launchPermissionVerdict(dryRun)
}

// launchPermissionVerdict is EC2LaunchPermission's reading of its DryRuns:
// the probe's type authorized is a pass; refused for it but authorized for
// another, an instance-type restriction (ErrInstanceTypeRestricted, a
// warning naming the type); refused for both, the refusal. Pure but for
// dryRun.
func launchPermissionVerdict(dryRun func(ec2types.InstanceType) error) error {
	err := dryRun(probeInstanceType)
	if err == nil || awsfault.Classify(err) != awsfault.Permissions {
		return err
	}
	if dryRun(probeAltInstanceType) == nil {
		return fmt.Errorf("%w: refused for %s, the probe's type, but allowed for %s, so a policy restricts which types these "+
			"credentials may launch; the type you launch may be allowed (%v)", ErrInstanceTypeRestricted, probeInstanceType,
			probeAltInstanceType, err)
	}
	return err
}

func (p *awsProber) IAMInstanceProfileAccess(ctx context.Context) error {
	cli := iam.NewFromConfig(p.cfg)
	// The launch's first IAM read (ensureSporedProfile): its instance
	// profile by name. Missing is fine (the launch creates it); a refusal is
	// the launch's refusal too (#1699 targeted check).
	_, err := cli.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: awssdk.String(aws.SporedInstanceProfileName)})
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchEntity" {
		return nil
	}
	return err
}

func (p *awsProber) SporedRolePresent(ctx context.Context) (string, error) {
	cli := iam.NewFromConfig(p.cfg)
	_, err := cli.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{
		InstanceProfileName: awssdk.String("spored-instance-profile"),
	})
	if err != nil {
		return "", fmt.Errorf("not found (spawn creates it on first launch)")
	}
	return "spored-instance-profile", nil
}

// sweepRoleManagementAccount is a seam over orgaccount for the prober.
var sweepRoleManagementAccount = func(ctx context.Context, cfg awssdk.Config) (string, error) {
	return orgaccount.ManagementAccount(ctx, orgaccount.New(cfg))
}

func (p *awsProber) SweepCrossAccountRole(ctx context.Context) (string, error) {
	acct, err := p.client.GetAccountID(ctx)
	if err != nil {
		return "", fmt.Errorf("could not resolve the account: %w", err)
	}
	cfg := p.cfg
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	st, err := aws.InspectSweepCrossAccountRole(ctx, aws.NewSweepRoleIAM(cfg))
	return sweepRoleVerdict(ctx, acct, st, err, func(ctx context.Context) (string, error) {
		return sweepRoleManagementAccount(ctx, cfg)
	})
}

// sweepRoleVerdict is the sweep role check's result from what was found.
func sweepRoleVerdict(ctx context.Context, acct string, st aws.SweepRoleState, inspectErr error, mgmt aws.ManagementAccountLookup) (string, error) {
	// The orchestrator's account is not known here (it is the infra
	// credentials'); the account itself is checked as both ends.
	refusal := aws.CheckSweepRoleAccounts(ctx, acct, acct, mgmt, func(string) {})
	if inspectErr != nil {
		return "", fmt.Errorf("could not read %s (%v); detached sweeps check it again, and create it if it is missing", sweep.CrossAccountRoleName, inspectErr)
	}
	switch {
	case refusal != nil && st.Exists:
		return "", fmt.Errorf("%w: %s exists in account %s, where spawn never creates it (%v). Delete it with 'spawn sweep teardown'",
			ErrMustRemove, sweep.CrossAccountRoleName, acct, refusal)
	case refusal != nil:
		return "", fmt.Errorf("detached sweeps cannot run in this account, so spawn will not create %s here (%v); "+
			"use --no-detach, or a compute profile in a member account", sweep.CrossAccountRoleName, refusal)
	case !st.Exists:
		return "", fmt.Errorf("%s not created yet: the first detached sweep (or 'spawn sweep setup') creates it", sweep.CrossAccountRoleName)
	}
	trust := "trusts " + strings.Join(st.Principals, ", ")
	mine := aws.SweepRolePolicySchema()
	switch {
	case st.Schema > mine:
		return fmt.Sprintf("%s, policy v%d (written by a newer spawn; this one writes v%d), %s", sweep.CrossAccountRoleName, st.Schema, mine, trust), nil
	case st.Schema == mine && !st.Legacy:
		return fmt.Sprintf("%s, policy v%d (current), %s", sweep.CrossAccountRoleName, st.Schema, trust), nil
	case st.Schema == 0:
		return "", fmt.Errorf("%s has the policy the setup script wrote, not spawn's v%d; the next detached sweep "+
			"(or 'spawn sweep setup') updates it", sweep.CrossAccountRoleName, mine)
	default:
		return "", fmt.Errorf("%s has policy v%d, older than this spawn's v%d; the next detached sweep (or 'spawn sweep setup') updates it",
			sweep.CrossAccountRoleName, st.Schema, mine)
	}
}

func (p *awsProber) VPCAndSubnet(ctx context.Context) (string, error) {
	region := p.cfg.Region
	vpcID, err := p.client.GetDefaultVPC(ctx, region)
	if err != nil && awsfault.Classify(err) != awsfault.None {
		// A read that failed, not a region with no default VPC: doctor
		// classes it (#1699 targeted check).
		return "", fmt.Errorf("could not read the default VPC in %s: %w", region, err)
	}
	if err != nil || vpcID == "" {
		// Without a default VPC a launch needs --subnet-id; whether that can
		// work depends on there being any subnet at all (#1161).
		out, serr := ec2.NewFromConfig(p.cfg).DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{MaxResults: awssdk.Int32(5)})
		if serr == nil && len(out.Subnets) > 0 {
			return "", fmt.Errorf("%w in %s (subnets exist, e.g. %s)", ErrNoDefaultVPC, region, awssdk.ToString(out.Subnets[0].SubnetId))
		}
		if serr != nil {
			return "", fmt.Errorf("no default VPC in %s, and its subnets could not be listed: %w", region, serr)
		}
		return "", fmt.Errorf("%w: no default VPC and no subnet found in %s", ErrNoSubnet, region)
	}
	subnets, err := p.client.GetSubnets(ctx, region, vpcID)
	switch {
	case err != nil:
		return "", fmt.Errorf("could not list the subnets of %s: %w", vpcID, err)
	case len(subnets) == 0:
		return "", fmt.Errorf("%w: VPC %s has no usable subnet", ErrNoSubnet, vpcID)
	}
	return fmt.Sprintf("%s / %d subnet(s)", vpcID, len(subnets)), nil
}

// PermissionsBoundary checks the account's spawn-instance boundary, which
// `spawn setup-account` provisions (#1699), and, when it is missing, whether
// these credentials may create it, as a default launch would.
func (p *awsProber) PermissionsBoundary(ctx context.Context) (string, error) {
	s, err := p.client.PermissionsBoundaryStatus(ctx)
	var creatable *bool
	why := ""
	if err == nil && !s.Exists {
		creatable, why = p.client.BoundaryCreatable(ctx)
	}
	return boundaryVerdict(s, err, creatable, why)
}

// boundaryVerdict is the PermissionsBoundary probe's result. A missing
// boundary blocks a default launch only when these credentials are known not
// to be able to create it: a launch that may creates it itself. Pure.
func boundaryVerdict(s aws.BoundaryStatus, err error, creatable *bool, why string) (string, error) {
	detail, verdict := boundaryFinding(s, err, creatable, why)
	if s.Partition == "" || s.Partition == "aws" || errors.Is(verdict, ErrBoundaryMissing) || errors.Is(verdict, ErrBoundaryUnreadable) {
		// In aws, or a certain blocker, which wins outside it too, as in the
		// dry run (#1699 targeted check).
		return detail, verdict
	}
	// The ARN read is the launch's, in the caller's partition (#1780), but
	// most of the launch's other IAM ARNs are in the aws partition only
	// (#1701): whatever else it says, a launch here is not supported yet.
	note := fmt.Errorf("these credentials are in the %s partition, and spawn still builds most of its launches' IAM ARNs in "+
		"the aws partition only, so launches here are not supported yet (%s)", s.Partition, aws.ForeignPartitionIssue)
	if verdict != nil {
		note = fmt.Errorf("%w. Also, %v", verdict, note)
	}
	return detail, unverified(foreignPartitionReason, note)
}

// foreignPartitionReason is the verdict's reason for credentials outside the
// aws partition.
const foreignPartitionReason = "launches outside the aws partition are not supported yet (" + aws.ForeignPartitionIssue + ")"

// boundaryFinding is boundaryVerdict's judgment of the boundary itself.
// Pure.
func boundaryFinding(s aws.BoundaryStatus, err error, creatable *bool, why string) (string, error) {
	switch {
	case err != nil && (awsfault.Classify(err) == awsfault.Permissions || awsfault.Classify(err) == awsfault.Credentials):
		// A launch reads it before it creates or updates a role, and is
		// refused the same way (#1699 third review).
		return "", fmt.Errorf("%w (%v). A launch that creates or updates an instance role (every launch without "+
			"--instance-profile) reads it first and is refused the same way: grant iam:GetPolicy on it (see the IAM baseline)",
			ErrBoundaryUnreadable, err)
	case err != nil:
		return "", unverified("the spawn permissions boundary could not be read", fmt.Errorf("could not read it (%v). Every role "+
			"spawn creates is capped with it, and without it a launch that creates or updates an instance role is refused unless "+
			"the caller may create it", err))
	case !s.Exists && creatable != nil && !*creatable:
		return "", fmt.Errorf("%w: %s does not exist and these credentials may not create it, so a launch that creates or updates "+
			"an instance role (every launch without --instance-profile) is refused. An administrator runs `spawn setup-account` "+
			"once per account", ErrBoundaryMissing, s.ARN)
	case !s.Exists && creatable != nil:
		return "", fmt.Errorf("%w: %s does not exist. These credentials may create IAM policies, so this identity's first launch "+
			"creates it; `spawn setup-account` provisions it for everyone else", ErrSetupMissing, s.ARN)
	case !s.Exists:
		return "", unverified("spawn could not tell whether these credentials may create the missing permissions boundary",
			fmt.Errorf("%w: %s does not exist, and spawn could not tell whether these credentials may create it (%s). If they "+
				"may not, a launch that creates or updates an instance role is refused: an administrator runs `spawn setup-account` "+
				"once per account", ErrSetupMissing, s.ARN, why))
	case s.Matches == nil:
		// Unknown, not current (#1699 third review): a warning.
		return s.ARN + " exists", fmt.Errorf("spawn could not tell whether it is this spawn's: %s. If an older spawn wrote it, "+
			"an administrator runs `spawn setup-account` to update it", s.Unread)
	case s.Newer():
		// Not account setup: this spawn's setup-account leaves a newer
		// boundary as it is, so the fix is a newer spawn.
		return fmt.Sprintf("newer than this spawn's (schema v%d; this spawn's is v%d)", s.Schema, aws.SpawnInstanceBoundarySchema()),
			fmt.Errorf("%s was written by a newer spawn (schema v%d; this spawn's is v%d). Launches use it as it is, and this "+
				"spawn's `spawn setup-account` will not replace it with an older one. Upgrade spawn", s.ARN, s.Schema,
				aws.SpawnInstanceBoundarySchema())
	case !*s.Matches:
		return "differs from this spawn's", fmt.Errorf("%w: %s's document differs from this spawn's. If an older spawn wrote it, "+
			"an administrator runs `spawn setup-account` to update it", ErrSetupMissing, s.ARN)
	}
	return s.ARN + " (current)", nil
}

// UserLifecyclePolicy checks the account's user lifecycle policy, which
// `spawn setup-account` provisions, and whether it reaches this identity
// (#1699).
func (p *awsProber) UserLifecyclePolicy(ctx context.Context) (string, error) {
	s, err := p.client.UserLifecyclePolicyStatus(ctx)
	return lifecyclePolicyVerdict(s, err)
}

// lifecyclePolicyVerdict is the UserLifecyclePolicy probe's result. Pure.
// Launches never depend on the policy: without it the account's lease is
// not marked, so the idle teardown never judges the account (spawn#1654).
// Whether this identity's launches can mark the lease is IAM's simulator's
// answer on the lease actions (CanMark), not the policy's attachment, which
// AdministratorAccess, an inline policy or a permission set can stand in
// for; when the simulator cannot say, the wording says what else could
// grant them (#1699 final review).
func lifecyclePolicyVerdict(s aws.LifecyclePolicyStatus, err error) (string, error) {
	if err == nil && s.Partition != "" && s.Partition != "aws" {
		// Not read: setup-account's ARN is in the aws partition only (#1701).
		return s.ARN, unverified(foreignPartitionReason, fmt.Errorf("these credentials are in the %s partition, and %s is "+
			"in the aws partition only, so spawn did not read it; launches here are not supported yet (%s)", s.Partition, s.ARN,
			aws.ForeignPartitionIssue))
	}
	canMark := s.CanMark != nil && *s.CanMark
	cannotMark := s.CanMark != nil && !*s.CanMark
	unlessOther := fmt.Sprintf("unless another policy grants the lease actions (spawn could not tell: %s)", orUnknown(s.MarkUnknown))
	switch {
	case err != nil:
		return "", fmt.Errorf("could not read it (%v). Launches do not depend on it; it lets them mark the account's lifecycle lease", err)
	case s.Account == footprintspawn.InfraAccountID:
		// setup-account does not create it there, on purpose (spawn#1672).
		return "not used in spore.host's infra account", nil
	case !s.Exists && canMark:
		return "", fmt.Errorf("%w: %s does not exist. This identity's policies allow every lease action, so its own launches "+
			"mark the account's lifecycle lease, but other users' launches need the policy. An administrator runs `spawn setup-account`, "+
			"which creates it", ErrSetupMissing, s.ARN)
	case !s.Exists && cannotMark:
		return "", fmt.Errorf("%w: %s does not exist. Launches still work, but this identity's launches cannot mark the account's "+
			"lifecycle lease, so the idle teardown never judges the account. An administrator runs `spawn setup-account`, which "+
			"creates it", ErrSetupMissing, s.ARN)
	case !s.Exists:
		return "", fmt.Errorf("%w: %s does not exist. Launches still work, but %s they cannot mark the account's lifecycle "+
			"lease, so the idle teardown never judges the account. An administrator runs `spawn setup-account`, which creates it",
			ErrSetupMissing, s.ARN, unlessOther)
	case canMark && s.Attached != nil && *s.Attached:
		return fmt.Sprintf("%s, attached to %s", s.ARN, s.Principal), nil
	case canMark:
		return fmt.Sprintf("%s exists; this identity's policies allow every lease action, so its launches mark the lifecycle lease", s.ARN), nil
	case cannotMark && s.Attached != nil && *s.Attached:
		return "", fmt.Errorf("%s is attached to %s, but IAM's policy simulator denies it some lease actions (a permissions "+
			"boundary or an explicit deny), so its launches cannot mark the lifecycle lease", s.ARN, s.Principal)
	case cannotMark && s.Attached != nil:
		return "", fmt.Errorf("%w: %s exists but is not attached to %s or its groups, and no other policy grants the lease "+
			"actions, so this identity's launches cannot mark the lifecycle lease. An administrator attaches it (spawn "+
			"setup-account prints how)", ErrSetupMissing, s.ARN, s.Principal)
	case s.Attached != nil && *s.Attached:
		return fmt.Sprintf("%s, attached to %s", s.ARN, s.Principal), nil
	case s.Attached != nil:
		return "", fmt.Errorf("%w: %s exists but is not attached to %s or its groups, so %s this identity's launches cannot "+
			"mark the lifecycle lease. An administrator attaches it (spawn setup-account prints how)", ErrSetupMissing, s.ARN,
			s.Principal, unlessOther)
	}
	// Unknown, not attached (#1699 third review): a warning.
	return s.ARN + " exists", fmt.Errorf("spawn could not tell whether it reaches this identity: %s. Without it, %s, this "+
		"identity's launches cannot mark the lifecycle lease", orUnknown(s.Unknown), unlessOther)
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// BlockPublicAccess checks the region's VPC Block Public Access against a
// default launch: a public IP in a default subnet of the default VPC (#1691).
func (p *awsProber) BlockPublicAccess(ctx context.Context) (string, error) {
	check, err := p.client.CheckLaunchBlockPublicAccess(ctx, aws.LaunchConfig{Region: p.cfg.Region})
	return bpaVerdict(check, err)
}

// bpaVerdict is the BlockPublicAccess probe's result for check, read with
// err. Pure.
func bpaVerdict(check aws.BPACheck, err error) (string, error) {
	switch {
	case err != nil:
		return "", unverified("VPC Block Public Access could not be read", fmt.Errorf("could not read it (%v). If it is on, a "+
			"launch it blocks cannot reach S3 or EC2 and retires at boot (spawn launch warns and goes on); the IAM baseline grants "+
			"ec2:DescribeVpcBlockPublicAccessOptions and ec2:DescribeVpcBlockPublicAccessExclusions. %s", err, aws.BlockPublicAccessDocURL))
	case check.Blocked:
		return check.BPA.Mode + " in " + check.BPA.Region, fmt.Errorf("%w: %s", ErrBlocksDefaultLaunch, check.Summary())
	case check.Unknown != "":
		return check.BPA.Mode + " in " + check.BPA.Region, unverified("spawn could not tell whether VPC Block Public Access blocks a default launch",
			errors.New(check.Summary()))
	case check.BPA.On() && (check.Target.NoDefaultVPC || check.Target.NoDefaultSubnet):
		what := "no default VPC"
		if check.Target.NoDefaultSubnet {
			what = "no default subnet in the default VPC " + check.Target.VPCID
		}
		return check.BPA.Mode + " in " + check.BPA.Region, fmt.Errorf("%s in %s and %s: a launch with a public IP works only "+
			"in a subnet an allow-bidirectional exclusion covers, or one behind a NAT gateway or VPC endpoints BPA does not block. %s",
			check.BPA.Mode, check.BPA.Region, what, aws.BlockPublicAccessDocURL)
	}
	return check.Summary(), nil
}

func (p *awsProber) SSMAvailable(ctx context.Context) (string, error) {
	cli := ssm.NewFromConfig(p.cfg)
	// A cheap read that confirms the SSM endpoint is reachable and callable.
	_, err := cli.DescribeInstanceInformation(ctx, &ssm.DescribeInstanceInformationInput{
		MaxResults: awssdk.Int32(5),
	})
	if err != nil {
		return "", err
	}
	return "reachable", nil
}

func (p *awsProber) IdleTeardownLease(ctx context.Context) (string, error) {
	return idleTeardownLease(ctx, p.cfg.Region, p.client.GetCallerIdentityInfo, func(region string) lifecycle.API {
		c := p.cfg.Copy()
		c.Region = region
		return dynamodb.NewFromConfig(c)
	})
}

// idleTeardownLease is the idle-teardown check in region for the identity
// that identity resolves (its account and ARN), through api's per-region
// DynamoDB clients (probeLease).
//
// spore.host's infra account is answered first, with a region or without
// one: nothing there is ever marked, so there is nothing to check
// (spawn#1682; a missing region used to make it "not checked"). A missing
// region comes next: without one every probe fails, and that would read as
// a refusal (spawn#1672). STS needs a region, so without one the identity
// resolves only from the instance's metadata, and a failure to resolve it
// says nothing either: the check then says what to set.
func idleTeardownLease(ctx context.Context, region string, identity func(context.Context) (string, string, error),
	api func(region string) lifecycle.API) (string, error) {
	acct, principal, err := identity(ctx)
	switch {
	case err == nil && acct == footprintspawn.InfraAccountID:
		return "not used in spore.host's infra account", nil
	case region == "":
		return "", leaseNotChecked("no region configured (pass --region or set AWS_REGION, then run `spawn doctor` again)")
	case err != nil:
		return "", fmt.Errorf("could not resolve this identity to check the %s lease table: %v", lifecycle.TableName, err)
	}
	return probeLease(ctx, acct, principal, region, api)
}

// probeLease is the idle-teardown check for acct's identity principal in
// region, through api's per-region DynamoDB clients. It passes only when every
// mark a launch here makes would be written, and the idle teardown can then
// judge the account (spawn#1672):
//
//   - Outside the aws partition it does not pass. Mark never marks ScopeGlobal
//     there (its table is in ControlRegion, which those credentials cannot
//     reach: lifecyclemark.GlobalReachable), so the global scope is never
//     judged (the sweep skips a scope no creator has marked, and the
//     reaper's own teardown needs the global scope's verdict: pkg/reaperdeploy
//     LeaseIdleness), and its IAM is never idle-torn-down.
//   - The region's table and, for any other region, ControlRegion's are both
//     probed with the mark's own transaction (lifecyclemark.Probe): a launch
//     marks the global scope too, and an identity refused there (an SCP that
//     allows only the launch region, say) leaves the account unjudgeable.
//   - A table that does not exist yet passes nothing: its first mark creates
//     it, which needs dynamodb:CreateTable and dynamodb:TagResource, and
//     neither can be checked without creating the table (DynamoDB has no dry
//     run; a CreateTable that IAM allows creates it). That a table is absent
//     proves nothing either: DynamoDB tells anyone holding DescribeTable,
//     which any read-only identity does.
//   - A probe that proved nothing (lifecyclemark.ErrInconclusive) is "not
//     checked", never a refusal that sends an administrator to a policy.
//   - A refusal the policy cannot lift (an SCP, an explicit deny, rejected
//     credentials: denyCause) says so, rather than sending anyone to it.
func probeLease(ctx context.Context, acct, principal, region string, api func(region string) lifecycle.API) (string, error) {
	if !lifecyclemark.GlobalReachable(region) {
		return "", fmt.Errorf("idle teardown unavailable outside the aws partition: spawn's global lease scope is in %s, "+
			"which credentials for %s cannot reach, so it is never marked, and the idle teardown cannot judge an account "+
			"without it; launches are unaffected", lifecyclemark.ControlRegion, region)
	}
	unchecked := func(r string) string {
		return fmt.Sprintf("there is no %s table in %s yet, and the dynamodb:CreateTable and dynamodb:TagResource its "+
			"first mark needs cannot be checked without creating it", lifecycle.TableName, r)
	}
	setup := fmt.Sprintf("run `spawn setup-account`, which creates the %s table, then `spawn doctor` again", lifecyclemark.ControlRegion)

	var notes []string // what this region's probe left unchecked
	switch err := lifecyclemark.Probe(ctx, api(region)); {
	case err == nil:
	case errors.Is(err, lifecyclemark.ErrNoTable):
		notes = append(notes, unchecked(region))
	case errors.Is(err, lifecyclemark.ErrInconclusive):
		return "", leaseNotChecked(fmt.Sprintf("in %s, %v", region, err))
	default:
		return "", leaseUnavailable(acct, principal, fmt.Errorf("in %s: %w", region, err))
	}
	if region == lifecyclemark.ControlRegion {
		if len(notes) > 0 {
			return "", leaseNotChecked(notes[0] + "; " + setup)
		}
		return fmt.Sprintf("%s is writable in %s, which also holds the global scope", lifecycle.TableName, region), nil
	}

	where := fmt.Sprintf("in %s, the global scope's table, which every launch marks", lifecyclemark.ControlRegion)
	switch err := lifecyclemark.Probe(ctx, api(lifecyclemark.ControlRegion)); {
	case err == nil:
		if len(notes) > 0 {
			// Nothing to act on (spawn#1682): this region's table appears
			// with its first launch, and the check can pass from then.
			return "", leaseNotChecked(fmt.Sprintf("%s; the mark's writes are allowed on the %s table. Nothing to do "+
				"yet: the first launch in %s creates the table there (%s grants what that takes), and this check "+
				"passes once it exists", notes[0], lifecyclemark.ControlRegion, region, lifecyclemark.UserPolicy))
		}
		return fmt.Sprintf("%s is writable in %s and in %s (the global scope's)", lifecycle.TableName, region,
			lifecyclemark.ControlRegion), nil
	case errors.Is(err, lifecyclemark.ErrNoTable):
		return "", leaseNotChecked(strings.Join(append(notes, unchecked(lifecyclemark.ControlRegion+" (the global scope's)")), "; ") +
			"; " + setup)
	case errors.Is(err, lifecyclemark.ErrInconclusive):
		return "", leaseNotChecked(strings.Join(append(notes, fmt.Sprintf("%s, %v", where, err)), "; "))
	default:
		return "", leaseUnavailable(acct, principal, fmt.Errorf("%s: %w", where, err))
	}
}

// leaseNotChecked is the idle-teardown check's Warn when it could not tell
// whether the lease is writable. It claims neither a pass nor a refusal.
func leaseNotChecked(why string) error {
	return fmt.Errorf("idle teardown not checked: %s", why)
}

// leaseUnavailable is the idle-teardown check's Warn: the lease table is not
// writable by principal, so its launches cannot mark the lease, and nothing
// holds off an idle teardown of a scope another creator marked while they
// launch (`spawn setup-account` marks the global one; since spawn#1743 no
// region left unmarked holds that back). What protects their instances then
// is only the teardown's check for live instances right before each delete
// (pkg/teardown). It points at the policy `spawn setup-account` provisions
// for exactly this (spawn#1666), unless the refusal is one the policy
// cannot lift (denyCause): then it says what refused it, and who can.
func leaseUnavailable(acct, principal string, err error) error {
	unfenced := fmt.Sprintf("launches not fenced against idle teardown: the %s lease table isn't writable by %s (%v). "+
		"Launches still work, but they can't mark the lease, so nothing holds off an idle teardown of this account "+
		"while they launch: only the teardown's check for live instances right before each delete protects what they start. ",
		lifecycle.TableName, principal, err)
	if cause := denyCause(err); cause != "" {
		return fmt.Errorf("%s%s. Attaching the policy %s cannot lift that", unfenced, cause, lifecyclemark.UserPolicy)
	}
	return fmt.Errorf("%sAttach the policy %s (arn:aws:iam::%s:policy/%s, created by `spawn setup-account`) to this identity's "+
		"group or role, or ask an administrator to; it grants %s on %s", unfenced, lifecyclemark.UserPolicy, acct,
		lifecyclemark.UserPolicy, strings.Join(lifecyclemark.UserActions(), ", "), lifecyclemark.TableARNPattern)
}

// denyCause is what refused the lease table when it is something attaching
// lifecyclemark.UserPolicy cannot lift, as AWS's error says it, or "" when it
// is not (no policy allows the action: what the policy is for) or the error
// does not say (spawn#1682). AWS names the policy type in its AccessDenied
// message: "with an explicit deny in a service control policy", "because no
// permissions boundary allows the dynamodb:UpdateItem action". An explicit
// deny wins over any allow, and an AWS Organizations policy, a permissions
// boundary, a session policy or a VPC endpoint policy caps every policy in
// the account, so attaching one lifts none of them.
func denyCause(err error) string {
	switch rejected, regionOnly := lifecyclemark.CredentialsRejected(err); {
	case regionOnly:
		return "this region rejected these credentials themselves: it does not know them, which no policy fixes. It may be an " +
			"opt-in region this account has not enabled (enable it, or use another region), the credentials may carry a " +
			"session token from the global STS endpoint, which opt-in regions do not accept (get them from a regional STS " +
			"endpoint), or they may be another partition's"
	case rejected:
		return "AWS rejected these credentials themselves (expired, or not signed as their key signs), which no policy " +
			"fixes: renew them (`aws login`, or your usual sign-in), then run `spawn doctor` again"
	}
	actions := strings.Join(lifecyclemark.UserActions(), ", ") + " on " + lifecyclemark.TableARNPattern
	s := err.Error()
	switch {
	case strings.Contains(s, "service control policy"), strings.Contains(s, "resource control policy"):
		return "it is refused by an AWS Organizations policy (a service or resource control policy), which no policy in " +
			"this account can override: an administrator of the organization must allow " + actions + " for this account " +
			"and region"
	case strings.Contains(s, "explicit deny"):
		return "it is refused by an explicit deny (in an identity-based or resource-based policy, a permissions boundary, " +
			"a session policy or a VPC endpoint policy), which no allow overrides: whoever manages that deny must lift it " +
			"for " + actions
	case strings.Contains(s, "no permissions boundary allows"):
		return "this identity's permissions boundary does not allow it, and a boundary caps every policy attached: whoever " +
			"manages the boundary must allow " + actions
	case strings.Contains(s, "no session policy allows"):
		return "the session policy these credentials were issued with does not allow it: sign in with a session that allows " +
			actions + ", or without a session policy"
	case strings.Contains(s, "VPC endpoint policy"):
		return "the policy of the DynamoDB VPC endpoint this host reaches AWS through does not allow it: whoever manages the " +
			"endpoint must allow " + actions
	}
	return ""
}

func (p *awsProber) ReaperConfigured(ctx context.Context) (string, error) {
	// This used to be a hardcoded "not detected" (spawn#624), on the reasoning that a
	// launch account cannot see a reaper that lives elsewhere. The effect was a check
	// that printed the SAME warning in every account — including accounts the reaper
	// does cover — so it carried no information, and a warning that always fires is
	// one users learn to scroll past. An account with a genuinely absent reaper read
	// exactly like one with a healthy one.
	//
	// Coverage does leave local evidence; see aws.DetectReaperCoverage.
	c := aws.DetectReaperCoverage(ctx, p.cfg)
	switch {
	case c.Covered:
		return c.How, nil
	case c.Determined:
		return "", fmt.Errorf("no reaper runs in this account and no %s role grants one access — "+
			"TTL is enforced only from inside the instance by spored, which cannot act on a STOPPED "+
			"instance and does nothing if it dies. Deploy one here with 'spawn reaper deploy' "+
			"(spawn#625); it lands in dry-run until you arm it", aws.ReaperCoverageRoleName)
	default:
		return "", fmt.Errorf("could not determine coverage (%s)", c.Why)
	}
}

// NitroCoverage summarises the resolved region's Nitro fleet by generation.
//
// The generation itself comes from truffle, which is the suite's capability
// authority — and it has to come from a table, because EC2's Hypervisor field
// distinguishes nitro from xen and carries no version. AWS publishes the version
// only in documentation. truffle's table is kept honest against AWS by its own
// `make nitro-census`.
//
// Why this is a doctor check and not a launch line. Coverage is an ENVIRONMENT
// fact and it varies a lot: us-east-1 offers 163 Nitro families (44 of them v6)
// against us-west-1's 70 (9 v6). That constrains what you can run in a region,
// which is the same shape as doctor's other checks — is there a usable subnet, is
// SSM reachable, does a reaper cover this account.
//
// It is deliberately NOT on `launch`. The capabilities that matter at launch time
// — EFA, cluster placement, hibernation — are already checked from their own
// authoritative API fields in preflightInstanceConstraints, which is better than
// inferring them from a generation. And an ordinary launch makes no
// GetCapabilities call at all, so a generation line would add an API round-trip
// to every launch for something most launches do not act on.
func (p *awsProber) NitroCoverage(ctx context.Context) (string, error) {
	// PAGINATED. DescribeInstanceTypes returns one page by default, and the first
	// version of this reported 85 Nitro types for us-east-1 against a real 163 —
	// numbers that reflected a page boundary rather than the region, and differed
	// between regions for the same reason. A count that looks plausible and is
	// wrong is worse than no count.
	// Counted by FAMILY, not by instance type. A family is what you choose
	// between — c7g versus c8g — while the sizes inside one are a scaling
	// decision, so "1149 Nitro instance types" is a number nobody can act on
	// where "163 Nitro families" is. It also matches how truffle keys its table.
	seen := map[string]bool{}
	byGen := map[int]int{}
	nitro, unclassified := 0, 0
	pager := ec2.NewDescribeInstanceTypesPaginator(ec2.NewFromConfig(p.cfg),
		&ec2.DescribeInstanceTypesInput{})
	for pager.HasMorePages() {
		out, err := pager.NextPage(ctx)
		if err != nil {
			return "", fmt.Errorf("could not list instance types: %w", err)
		}
		for _, it := range out.InstanceTypes {
			if it.Hypervisor != ec2types.InstanceTypeHypervisorNitro {
				continue
			}
			fam := truffleaws.InstanceFamily(string(it.InstanceType))
			if seen[fam] {
				continue
			}
			seen[fam] = true
			nitro++
			switch g := truffleaws.NitroGeneration(string(it.InstanceType)); g {
			case 0:
				// truffle's table does not classify this family. Counted rather
				// than guessed — a fabricated generation is indistinguishable
				// from a real one downstream, and an unclassified family is also
				// the signal that a new Nitro card may have shipped (truffle's
				// coverage gate).
				unclassified++
			default:
				byGen[g]++
			}
		}
	}
	if nitro == 0 {
		return "", errors.New("no Nitro instance families found in this region, which is unexpected — check the region is correct")
	}

	// Newest first: what you can reach matters more than what you cannot.
	var parts []string
	newest := 0
	for g := 6; g >= 2; g-- {
		if byGen[g] > 0 {
			parts = append(parts, fmt.Sprintf("v%d:%d", g, byGen[g]))
			if g > newest {
				newest = g
			}
		}
	}
	detail := fmt.Sprintf("%d Nitro families (%s)", nitro, strings.Join(parts, " "))
	if unclassified > 0 {
		detail += fmt.Sprintf(", %d unclassified", unclassified)
	}

	// Warn only when the region has nothing current. v4 is the floor worth
	// flagging: it is where ENA Express and RDMA arrive, so a region without it
	// cannot run the networking-sensitive workloads spawn is often used for.
	if newest < 4 {
		return "", fmt.Errorf("this region's newest Nitro generation is v%d — no ENA Express or RDMA here, and no current-generation instance types (%s)", newest, detail)
	}
	return detail, nil
}

func (p *awsProber) Route53Available(ctx context.Context) (string, error) {
	cli := route53.NewFromConfig(p.cfg)
	out, err := cli.ListHostedZones(ctx, &route53.ListHostedZonesInput{MaxItems: awssdk.Int32(5)})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d hosted zone(s) visible", len(out.HostedZones)), nil
}
