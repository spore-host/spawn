package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/sweep"
)

// --no-public-ip on a detached resume (#1468).
//
// A detached sweep's --no-public-ip members had their subnets checked at
// --detach (detachedSubnetCheck) and pinned in their launch settings. The
// orchestrator cannot repeat the check (it needs VPC reads its role has not
// got), and `spawn sweep resume --detach` only re-invokes it, so a VPC
// endpoint or NAT route removed since the detach would go unnoticed: the
// remaining members would launch where spored cannot enforce their TTL or cost
// limit. So the resume re-runs the check, with the caller's credentials, for
// the subnets the orchestrator will launch into, before re-invoking it. The
// params are read, never rewritten: the orchestrator still launches what was
// uploaded.
//
// The override is resume's own --allow-missing-endpoints: the uploaded
// settings do not record the launch's, and an override given at --detach was
// given for the subnets as they were then.

// resumeAllowMissingEndpoints is resume's --allow-missing-endpoints.
var resumeAllowMissingEndpoints bool

// downloadDetachedParams reads a detached sweep's uploaded params. A seam so
// tests need no AWS.
var downloadDetachedParams = func(ctx context.Context, infra awssdk.Config, rec *sweep.SweepRecord) (*ParamFileFormat, error) {
	pf, err := sweep.DownloadParamsFromS3(ctx, infra, rec.S3ParamsKey)
	if err != nil {
		return nil, err
	}
	return &ParamFileFormat{Defaults: pf.Defaults, Params: pf.Params}, nil
}

// detachedResumeRecheck reads a detached sweep's uploaded params and re-runs
// recheckDetachedNoPublicIP on them. The read is best-effort: no policy
// spore.host provisions for users grants s3:GetObject on spawn-sweeps-*
// (only the orchestrator's and scheduler's roles have it), and the launch
// needed only PutObject, so a resume must not depend on it. When the params
// cannot be read, for any reason, the re-check is skipped with a warning and
// the resume proceeds. That fails open safely: a --no-public-ip member whose
// subnet has lost its endpoints or NAT route cannot write spawn:last-heartbeat
// (no route to EC2), and the orchestrator terminates every member whose spored
// is not heard from within its budget (5 min Linux, 10 min Windows):
// terminateUnverifiedMembers / sporedOverdue in
// lambda/sweep-orchestrator/spored.go (#1313), run on each poll of both the
// single- and multi-region paths. A missing object (NoSuchKey) is the
// orchestrator's to report: it re-reads the params on every invocation.
//
// It returns the params it read, nil when they could not be read, so the
// resume marks the regions they name in the lifecycle lease without reading
// them twice (spawn#1675).
func detachedResumeRecheck(ctx context.Context, infra awssdk.Config, rec *sweep.SweepRecord, allow bool,
	newClient func(context.Context) (*aws.Client, error), out io.Writer) (*ParamFileFormat, error) {
	pf, err := downloadDetachedParams(ctx, infra, rec)
	if err != nil {
		why := "could not be read"
		var apiErr smithy.APIError
		var respErr *smithyhttp.ResponseError
		switch {
		case errors.As(err, &apiErr) && (apiErr.ErrorCode() == "AccessDenied" || apiErr.ErrorCode() == "Forbidden"),
			errors.As(err, &respErr) && respErr.HTTPStatusCode() == 403:
			why = "could not be read: your credentials lack s3:GetObject on it"
		case errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchKey",
			errors.As(err, &respErr) && respErr.HTTPStatusCode() == 404:
			why = "was not found (the orchestrator, which reads it on every invocation, will report it)"
		}
		fmt.Fprintf(out, "⚠️  skipped re-checking this sweep's subnets (--no-public-ip and VPC Block Public Access): its uploaded params %s %s (%v).\n"+
			"   Resuming anyway. If the sweep used --no-public-ip and a subnet has lost its VPC endpoints or NAT route, "+
			"its new members' spored cannot report in, and the orchestrator terminates them after its spored budget (5-10 min).\n",
			orUnknown(rec.S3ParamsKey), why, err)
		warnDetachedRegionBlockPublicAccess(ctx, rec, newClient, out)
		return nil, nil
	}
	if err := recheckDetachedNoPublicIP(ctx, rec, pf, allow, newClient, out); err != nil {
		return nil, err
	}
	// The launch's --allow-block-public-access, recorded, or resume's own
	// (#1691).
	if err := recheckDetachedBlockPublicAccess(ctx, rec, pf, allowBlockPublicAccess, newClient, out); err != nil {
		return nil, err
	}
	return pf, nil
}

// readRegionBlockPublicAccess reads a region's VPC Block Public Access
// settings. A seam so tests need no AWS.
var readRegionBlockPublicAccess = func(ctx context.Context, client *aws.Client, region string) (aws.BlockPublicAccess, error) {
	return client.BlockPublicAccess(ctx, region)
}

// warnDetachedRegionBlockPublicAccess is what a resume whose params could
// not be read can still say about VPC Block Public Access (#1691 third
// review): the params name the subnets, so no member can be judged, but the
// record names the regions its pending members launch in, and a region
// whose BPA is on is warned about, naming it. Never refuses: nothing says
// the members have a public IP, or where they land. A failed read is
// skipped quietly, as the params' was already warned about.
func warnDetachedRegionBlockPublicAccess(ctx context.Context, rec *sweep.SweepRecord, newClient func(context.Context) (*aws.Client, error), out io.Writer) {
	regions := detachedPendingRegions(rec)
	if len(regions) == 0 {
		return
	}
	client, err := newClient(ctx)
	if err != nil {
		return
	}
	for _, region := range regions {
		b, err := readRegionBlockPublicAccess(ctx, client, region)
		if err != nil || !b.On() {
			continue
		}
		fmt.Fprintf(out, "⚠️  VPC Block Public Access is %s in %s, and without the params spawn cannot tell which subnets this "+
			"sweep's members land in. A member with a public IP in a subnet no allow-bidirectional exclusion opens cannot reach "+
			"S3 or EC2 and retires at boot. More: %s\n", b.Mode, region, aws.BlockPublicAccessDocURL)
	}
}

// detachedPendingRegions is the regions rec's orchestrator will launch
// pending members in: each multi-region queue with members left, or the
// record's region. Sorted.
func detachedPendingRegions(rec *sweep.SweepRecord) []string {
	var out []string
	if rec.MultiRegion && len(rec.RegionStatus) > 0 {
		for region, rs := range rec.RegionStatus {
			if rs != nil && len(rs.NextToLaunch) > 0 && region != "" {
				out = append(out, region)
			}
		}
		sort.Strings(out)
		return out
	}
	if rec.Region != "" && rec.NextToLaunch < rec.TotalParams {
		out = append(out, rec.Region)
	}
	return out
}

// detachedMemberConfig rebuilds, for a subnet re-check, what a pending
// member's uploaded params carry and the check reads: its region, subnet
// and AZ from its settings, its tags (a burst member needs DynamoDB) and its
// target OS from them (a Windows bootstrap needs NAT).
func detachedMemberConfig(row map[string]interface{}, region string, s aws.LaunchSettings) aws.LaunchConfig {
	tags := map[string]string{}
	if m, ok := row[detachedTagsKey].(map[string]interface{}); ok {
		for k, v := range m {
			if sv, ok := v.(string); ok {
				tags[k] = sv
			}
		}
	}
	return aws.LaunchConfig{
		Region: region, SubnetID: s.SubnetID, AvailabilityZone: s.AvailabilityZone,
		NoPublicIP: s.NoPublicIP, Tags: tags,
		// The tag aws.buildTags writes from LaunchConfig.TargetOS.
		TargetOS: tags["spawn:os"],
	}
}

// detachedPublicIPRechecks is the VPC Block Public Access checks resuming rec
// needs (#1691): one per distinct region, subnet, AZ, image and need set
// among the pending members whose uploaded launch settings ask for a public
// IP. Each config is rebuilt as detachedMemberConfig does, with the member's
// AMI (its row's, else the defaults'): the check counts the image's aws CLI
// download, and with no AMI it cannot, so a way out through VPC endpoints is
// only warned about (#1691 third review). Pure: params only. A member with
// no settings (params from an older CLI) is not rebuilt: nothing says where
// it lands.
func detachedPublicIPRechecks(rec *sweep.SweepRecord, pf *ParamFileFormat) ([]detachedSubnetRecheck, error) {
	var out []detachedSubnetRecheck
	seen := map[string]bool{}
	for _, idx := range detachedResumePending(rec) {
		if idx < 0 || idx >= len(pf.Params) {
			return nil, fmt.Errorf("the sweep's record has parameter set %d pending, but its uploaded params have %d sets", idx, len(pf.Params))
		}
		raw, ok := pf.Params[idx][detachedLaunchSettingsKey]
		if !ok {
			continue
		}
		s, err := aws.DecodeLaunchSettings(raw)
		if err != nil {
			return nil, fmt.Errorf("parameter set %d: %w", idx, err)
		}
		region := paramSetRegion(pf, idx)
		if s.NoPublicIP || region == "" {
			continue
		}
		cfg := detachedMemberConfig(pf.Params[idx], region, s)
		cfg.AMI = stringParam(pf.Params[idx], "ami")
		if cfg.AMI == "" {
			cfg.AMI = stringParam(pf.Defaults, "ami")
		}
		key := fmt.Sprintf("%s|%s|%s|%s|%v", region, s.SubnetID, s.AvailabilityZone, cfg.AMI, privateNeedsKey(cfg))
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, detachedSubnetRecheck{index: idx, cfg: cfg})
	}
	return out, nil
}

// recheckDetachedBlockPublicAccess re-runs the VPC Block Public Access check
// for the pending members with a public IP before a detached resume
// re-invokes the orchestrator, which launches them without it (#1691). allow
// is resume's --allow-block-public-access, beside the launch's, which the
// sweep record keeps.
func recheckDetachedBlockPublicAccess(ctx context.Context, rec *sweep.SweepRecord, pf *ParamFileFormat, allow bool,
	newClient func(context.Context) (*aws.Client, error), out io.Writer) error {
	checks, err := detachedPublicIPRechecks(rec, pf)
	if err != nil || len(checks) == 0 {
		return err
	}
	allow = allow || rec.AllowBlockPublicAccess
	client, err := newClient(ctx)
	if err != nil {
		return fmt.Errorf("VPC Block Public Access: re-check the pending members: %w", err)
	}
	for _, c := range checks {
		cfg := c.cfg
		cfg.AllowBlockPublicAccess = allow
		if err := preflightBlockPublicAccess(ctx, client, &cfg, out); err != nil {
			return fmt.Errorf("parameter set %d: %w", c.index, err)
		}
	}
	return nil
}

func orUnknown(s string) string {
	if s == "" {
		return "(no params key recorded)"
	}
	return s
}

// detachedSubnetRecheck is one subnet check a detached resume makes: the
// first pending member (index) whose settings pin that region, subnet and
// need set.
type detachedSubnetRecheck struct {
	index int
	cfg   aws.LaunchConfig
}

// detachedResumePending is the parameter sets the orchestrator will launch
// when re-invoked: each region's queue on a multi-region sweep, else every
// set from NextToLaunch on (lambda/sweep-orchestrator's two paths).
func detachedResumePending(rec *sweep.SweepRecord) []int {
	var out []int
	if rec.MultiRegion && len(rec.RegionStatus) > 0 {
		seen := map[int]bool{}
		for _, rs := range rec.RegionStatus {
			if rs == nil {
				continue
			}
			for _, i := range rs.NextToLaunch {
				if !seen[i] {
					seen[i] = true
					out = append(out, i)
				}
			}
		}
		sort.Ints(out)
		return out
	}
	for i := rec.NextToLaunch; i < rec.TotalParams; i++ {
		out = append(out, i)
	}
	return out
}

// detachedSubnetRechecks is the subnet checks resuming rec needs: one per
// distinct region, pinned subnet and need set among the pending members whose
// uploaded launch settings carry no_public_ip. Pure: params only.
//
// Each check's config is rebuilt from what the params carry and the check
// reads (detachedMemberConfig). Settings with no_public_ip and no subnet were
// not written by the CLI, which pins one, and are refused.
func detachedSubnetRechecks(rec *sweep.SweepRecord, pf *ParamFileFormat) ([]detachedSubnetRecheck, error) {
	var out []detachedSubnetRecheck
	seen := map[string]bool{}
	for _, idx := range detachedResumePending(rec) {
		if idx < 0 || idx >= len(pf.Params) {
			return nil, fmt.Errorf("the sweep's record has parameter set %d pending, but its uploaded params have %d sets", idx, len(pf.Params))
		}
		row := pf.Params[idx]
		raw, ok := row[detachedLaunchSettingsKey]
		if !ok {
			continue // params from a CLI that wrote no settings: no --no-public-ip
		}
		s, err := aws.DecodeLaunchSettings(raw)
		if err != nil {
			return nil, fmt.Errorf("parameter set %d: %w", idx, err)
		}
		if !s.NoPublicIP {
			continue
		}
		if s.SubnetID == "" {
			return nil, fmt.Errorf("parameter set %d: its launch settings ask for no public IP but pin no subnet, "+
				"so there is no subnet to check (the orchestrator refuses them too)", idx)
		}
		region := paramSetRegion(pf, idx)
		if region == "" {
			return nil, fmt.Errorf("parameter set %d: its uploaded params name no region, so its subnet %s cannot be checked", idx, s.SubnetID)
		}
		cfg := detachedMemberConfig(row, region, s)
		key := fmt.Sprintf("%s|%s|%v", region, s.SubnetID, privateNeedsKey(cfg))
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, detachedSubnetRecheck{index: idx, cfg: cfg})
	}
	return out, nil
}

// privateNeedsKey is what, besides the subnet, decides a rebuilt config's
// check: two members that agree on it get the same answer.
func privateNeedsKey(cfg aws.LaunchConfig) []bool {
	var key []bool
	for _, s := range aws.PrivateServices() {
		key = append(key, s.AppliesTo(cfg))
	}
	return append(key, cfg.TargetOS == "windows")
}

// recheckDetachedNoPublicIP re-runs --no-public-ip's subnet check for every
// subnet the orchestrator will launch a pending private-only member into,
// with the caller's credentials (newClient), before a detached resume
// re-invokes it (#1468). allow is resume's --allow-missing-endpoints. A sweep
// with no such member makes no AWS call here, and allow is refused for it, as
// a launch refuses --allow-missing-endpoints without --no-public-ip.
func recheckDetachedNoPublicIP(ctx context.Context, rec *sweep.SweepRecord, pf *ParamFileFormat, allow bool,
	newClient func(context.Context) (*aws.Client, error), out io.Writer) error {
	checks, err := detachedSubnetRechecks(rec, pf)
	if err != nil {
		return err
	}
	if len(checks) == 0 {
		if allow {
			return errors.New("--allow-missing-endpoints applies only to a sweep whose pending members were launched " +
				"with --no-public-ip, and none of this sweep's were")
		}
		return nil
	}
	client, err := newClient(ctx)
	if err != nil {
		return fmt.Errorf("--no-public-ip: re-check the pinned subnets: %w", err)
	}
	fmt.Fprintf(out, "🔍 --no-public-ip: re-checking %d pinned subnet check(s) before the orchestrator launches into them...\n", len(checks))
	for _, c := range checks {
		cfg := c.cfg
		cfg.AllowMissingEndpoints = allow
		if _, err := preflightNoPublicIPFor(ctx, client, &cfg, nil, out); err != nil {
			return fmt.Errorf("parameter set %d: %w", c.index, err)
		}
	}
	return nil
}
