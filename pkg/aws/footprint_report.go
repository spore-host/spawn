package aws

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cftypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	cwlogs "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eventbridge"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	rgt "github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi"
	rgttypes "github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/spore-host/libs/footprint"
	libtags "github.com/spore-host/libs/tags"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/poolqueue"
	"github.com/spore-host/spawn/pkg/taskproto"
)

// `spawn footprint -o json` (spawn#1653): the footprint in the shared
// libs/footprint schema, with every resource's ownership, class, deletable
// verdict and dependencies, so that `spawn teardown --plan` can be driven from
// it. The rules are pkg/footprintspawn's; this file gathers the facts they
// need.

// FootprintInput is what FootprintReport builds on: the account, the regions
// scanned, and the rows `spawn footprint` already listed (the spawn:managed
// tag scan, the control plane, the global IAM and S3 rows).
type FootprintInput struct {
	Account      string
	Regions      []string
	Tagged       []ManagedResource
	ControlPlane []ControlPlaneResource
	Global       []ControlPlaneResource
	// Notes are the scans' own gaps; they become the report's warnings.
	Notes []string
	Now   time.Time
	// gaps are the Notes that are FootprintGaps (GatherFootprint's).
	gaps []FootprintGap
}

// FootprintGap is a listing the footprint could not complete whose rows can
// keep a resource from being deleted (spawn#1684): a resource that is kept and
// so keeps what it depends on (footprint.Execute skips those), the dependency
// links themselves, the owner of what it made (a CloudFormation stack), or the
// evidence that something is in use. spawn classes in use whatever it could
// not show unused, and never deletes an active row (footprint.Deletable
// refuses it, spawn#1720, libs#99); the missing evidence is still a gap, so
// that a plan is held rather than run on less than it was built to see. A
// plan built without the listing has a blind spot, so the account-idle sweep
// holds the scope instead of planning it.
//
// Every gap is also one of the report's Warnings. A warning that is not a gap
// leaves out only rows that keep nothing (a kind the plan never deletes and
// nothing depends on, or one that is only ever depended on), or was taken in
// the direction that keeps the resource: untagged, so foreign, which is
// never deleted; an id for a name, which matches no pattern.
//
// `spawn footprint -o json` writes them as the report's "gaps" (spawn#1689),
// and `spawn teardown --plan` refuses a report with any, or without the key.
type FootprintGap struct {
	// Region is the region whose listing failed, or "global"
	// (footprintspawn.RegionGlobal) for an account-wide one. A gap holds its
	// own region's plan and the global one.
	Region string `json:"region"`
	// Warning is the failure, as it appears in the report's Warnings.
	Warning string `json:"warning"`
}

// FootprintReport turns in into the libs/footprint report, adding what the
// table never listed: resources tagged spore-host:managed-by (any tool), the
// managed policies under /spore-host/, CloudFormation stacks, spawn-pipeline-*
// SNS topics, and calque's queues, NFS security group and AMIs.
//
// Read-only and tolerant like the rest of the footprint: a call that fails
// becomes a warning, and the facts it would have given are taken in the safe
// direction (a resource whose use could not be checked is active, a bucket
// whose emptiness could not be checked holds user data, one whose tags could
// not be read is untagged). The warnings that leave the plan a blind spot are
// FootprintGaps; FootprintReportWithGaps returns them.
func (c *Client) FootprintReport(ctx context.Context, in FootprintInput) *footprint.Report {
	rep, _ := c.footprintReport(ctx, in)
	return rep
}

// FootprintReportWithGaps is FootprintReport and the listings it could not
// complete that leave a plan made from it a blind spot (FootprintGap): the
// ones the scans in in already met (GatherFootprint's), and the report's own
// (spawn#1689). Pass GatherFootprint's FootprintInput itself, with Account
// and Now set: a FootprintInput built field by field loses the scans' gaps.
func (c *Client) FootprintReportWithGaps(ctx context.Context, in FootprintInput) (*footprint.Report, []FootprintGap) {
	return c.footprintReport(ctx, in)
}

func (c *Client) footprintReport(ctx context.Context, in FootprintInput) (*footprint.Report, []FootprintGap) {
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	b := &fpBuilder{c: c, account: in.Account, now: now, byARN: map[string]int{}, facts: map[string]*fs.Facts{},
		stackStatus: map[string]string{}, stacksListed: map[string]bool{}, scanned: map[string]bool{}}
	for _, r := range in.Regions {
		b.scanned[r] = true
	}
	b.warn(in.Notes...)
	b.gaps = append(b.gaps, in.gaps...)

	for _, r := range in.Tagged {
		b.addManaged(r)
	}
	for _, region := range in.Regions {
		b.scanSporeTagged(ctx, region)
	}
	for _, r := range in.ControlPlane {
		b.addControlPlane(r)
	}
	for _, r := range in.Global {
		b.addControlPlane(r)
	}
	b.scanPolicies(ctx)
	for _, region := range in.Regions {
		b.scanStacks(ctx, region)
		b.scanTopics(ctx, region)
		b.scanCalque(ctx, region)
	}

	b.enrichEC2(ctx, in.Regions)
	b.enrichIAM(ctx)
	b.markPolicies()
	b.enrichBuckets(ctx)
	b.enrichControlPlaneTags(ctx)
	b.markInUse(ctx, in.Regions)
	// After every row and its tags are in.
	b.linkStacks()

	rep := footprint.NewReport(fs.Tool, in.Account, now)
	for i := range b.res {
		r := &b.res[i]
		if r.Tags == nil {
			r.Tags = map[string]string{}
		}
		r.Scope = r.Tags[libtags.Scope]
		f := b.facts[r.ARN]
		f.Account = in.Account
		fs.Finish(r, *f)
	}
	b.res = withoutServiceOnly(b.res)
	sort.SliceStable(b.res, func(i, j int) bool {
		if b.res[i].Type != b.res[j].Type {
			return b.res[i].Type < b.res[j].Type
		}
		return b.res[i].ARN < b.res[j].ARN
	})
	rep.Resources = b.res
	rep.Warnings = b.warnings
	return rep, b.gaps
}

// withoutServiceOnly is res without the rows of spore.host's own service
// that make no claim of spawn's (footprintspawn.ServiceOnly: tagged
// spore-host:role=service, not spore-host:managed-by=spawn). They are not
// spawn's, so the report does not list them (spawn#1658); in the infra
// account they were most of its rows. Their facts were read with the rest,
// so what they show is still counted: an instance profile a service instance
// uses is still in use.
//
// One is kept, as foreign (never deleted), while it depends on a row that is
// listed: a kept row keeps what it depends on (footprint.Execute skips it),
// so leaving it out would let a plan delete what the service uses. That
// holds through a chain of them.
func withoutServiceOnly(res []footprint.Resource) []footprint.Resource {
	listed := make(map[string]bool, len(res))
	for _, r := range res {
		if !fs.ServiceOnly(r.Tags) {
			listed[r.ARN] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for _, r := range res {
			if listed[r.ARN] {
				continue
			}
			if slices.ContainsFunc(r.DependsOn, func(d string) bool { return listed[d] }) {
				listed[r.ARN] = true
				changed = true
			}
		}
	}
	out := make([]footprint.Resource, 0, len(res))
	for _, r := range res {
		if listed[r.ARN] {
			out = append(out, r)
		}
	}
	return out
}

// GatherFootprint runs the scans FootprintReport builds on, for regions: the
// spawn:managed tag scan and the control plane in each region, and the
// account-wide IAM and S3 rows. A scan that fails becomes a note, as in
// `spawn footprint`, which calls this.
//
// Which notes are FootprintGaps (spawn#1684): the tagged scan (instances,
// which keep their security groups and profile, and the volumes, placement
// groups and Elastic IPs spawn deletes) and the IAM role and instance profile
// listings (a kept role keeps its policies, a kept profile its roles). The
// control plane's notes (Lambda, log groups, EventBridge, Scheduler, DynamoDB)
// and the bucket listing are not: those kinds are never deleted by a plan or
// depend on nothing, and nothing in a plan depends on them.
func (c *Client) GatherFootprint(ctx context.Context, regions []string) FootprintInput {
	in := FootprintInput{Regions: regions}
	for _, r := range regions {
		tagged, _, err := c.DiscoverManagedResources(ctx, DiscoverOptions{Region: r})
		if err != nil {
			w := fmt.Sprintf("%s: tagged scan: %v", r, err)
			in.Notes = append(in.Notes, w)
			in.gaps = append(in.gaps, FootprintGap{Region: r, Warning: w})
		} else {
			in.Tagged = append(in.Tagged, tagged...)
		}
		cp, notes := c.ScanControlPlane(ctx, r)
		in.ControlPlane = append(in.ControlPlane, cp...)
		for _, n := range notes {
			in.Notes = append(in.Notes, fmt.Sprintf("%s: %s", r, n))
		}
	}
	g, gnotes, gaps := c.scanGlobalFootprint(ctx)
	in.Global = g
	in.Notes = append(in.Notes, gnotes...)
	in.gaps = append(in.gaps, gaps...)
	return in
}

// AccountFootprint is `spawn footprint -o json` for regions of account: the
// same scans and the same rules, as the libs/footprint report. The reaper's
// account-idle sweep (spawn#1654) plans with it, so the plan it reports is the
// one a human would hand `spawn teardown --plan`.
func (c *Client) AccountFootprint(ctx context.Context, account string, regions []string, now time.Time) *footprint.Report {
	rep, _ := c.AccountFootprintWithGaps(ctx, account, regions, now)
	return rep
}

// AccountFootprintWithGaps is AccountFootprint and the listings it could not
// complete that leave the plan a blind spot (FootprintGap). The account-idle
// sweep holds a scope any of them covers rather than planning it
// (spawn#1684).
func (c *Client) AccountFootprintWithGaps(ctx context.Context, account string, regions []string, now time.Time) (*footprint.Report, []FootprintGap) {
	in := c.GatherFootprint(ctx, regions)
	in.Account, in.Now = account, now
	return c.footprintReport(ctx, in)
}

type fpBuilder struct {
	c        *Client
	account  string
	now      time.Time
	res      []footprint.Resource
	byARN    map[string]int
	facts    map[string]*fs.Facts
	warnings []string
	gaps     []FootprintGap
	// stacks are the stacks listed, with what each made (linkStacks).
	stacks []listedStack
	// stackStatus is every stack a listing returned, spore.host's or not,
	// by ARN: its status. stacksListed are the regions whose listing
	// completed, and scanned every region scanned (linkStacks).
	stackStatus  map[string]string
	stacksListed map[string]bool
	scanned      map[string]bool
	// What the IAM and bucket passes need beyond the resource itself.
	profileRoles map[string][]string // profile ARN -> role ARNs
	bucketRegion map[string]string
	// policyUse is each listed policy's attachments, by ARN (markPolicies).
	policyUse map[string]policyUse
}

// policyUse is what IAM counts of a managed policy's use: the users, groups
// and roles it is attached to, and the roles it is the boundary of.
type policyUse struct{ attached, boundary int32 }

// warn records a failure that leaves no blind spot in a plan: see
// FootprintGap for which those are.
func (b *fpBuilder) warn(ws ...string) { b.warnings = append(b.warnings, ws...) }

// gap records a failed listing whose rows can keep a resource from deletion
// (FootprintGap): a warning, and a gap in region's plan and the global one.
func (b *fpBuilder) gap(region, w string) {
	b.warn(w)
	b.gaps = append(b.gaps, FootprintGap{Region: region, Warning: w})
}

// add records r unless its ARN is already in, in which case only the tags
// the first sighting lacked are taken. It returns the resource's Facts.
func (b *fpBuilder) add(r footprint.Resource) *fs.Facts {
	if r.ARN == "" {
		return &fs.Facts{}
	}
	if i, ok := b.byARN[r.ARN]; ok {
		cur := &b.res[i]
		for k, v := range r.Tags {
			if cur.Tags == nil {
				cur.Tags = map[string]string{}
			}
			if _, has := cur.Tags[k]; !has {
				cur.Tags[k] = v
			}
		}
		if cur.Name == "" || strings.HasPrefix(cur.Name, "sg-") || strings.HasPrefix(cur.Name, "key-") {
			if r.Name != "" {
				cur.Name = r.Name
			}
		}
		return b.facts[r.ARN]
	}
	b.byARN[r.ARN] = len(b.res)
	b.res = append(b.res, r)
	f := &fs.Facts{}
	b.facts[r.ARN] = f
	return f
}

// identify is a resource's footprint type and name from its ARN.
func identify(arn string) (typ, name string) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 {
		return "", ""
	}
	svc, tail := parts[2], parts[5]
	last := func(s string) string {
		if i := strings.LastIndex(s, "/"); i >= 0 {
			return s[i+1:]
		}
		return s
	}
	kind, rest, _ := strings.Cut(tail, "/")
	switch svc {
	case "s3":
		return fs.TypeBucket, tail
	case "sqs":
		return fs.TypeQueue, tail
	case "sns":
		return fs.TypeTopic, tail
	case "logs":
		return fs.TypeLogGroup, strings.TrimSuffix(strings.TrimPrefix(tail, "log-group:"), ":*")
	case "lambda":
		n := strings.TrimPrefix(tail, "function:")
		n, _, _ = strings.Cut(n, ":")
		return fs.TypeFunction, n
	case "cloudformation":
		// stack/NAME/UUID
		n, _, _ := strings.Cut(rest, "/")
		return fs.TypeStack, n
	}
	t := map[string]string{
		"ec2/instance": fs.TypeInstance, "ec2/volume": fs.TypeVolume,
		"ec2/security-group": fs.TypeSecurityGroup, "ec2/key-pair": fs.TypeKeyPair,
		"ec2/placement-group": fs.TypePlacementGroup, "ec2/elastic-ip": fs.TypeEIP,
		"ec2/image": fs.TypeImage, "ec2/snapshot": fs.TypeSnapshot,
		"ec2/spot-instances-request": fs.TypeSpotRequest,
		"iam/role":                   fs.TypeRole, "iam/instance-profile": fs.TypeInstanceProfile,
		"iam/policy": fs.TypeManagedPolicy, "dynamodb/table": fs.TypeTable,
		"events/rule": fs.TypeRule, "events/event-bus": fs.TypeEventBus,
		"scheduler/schedule": fs.TypeSchedule, "fsx/file-system": fs.TypeFileSystem,
	}[svc+"/"+kind]
	if t == "" {
		t = "AWS::" + strings.ToUpper(svc) + "::" + kind
	}
	return t, last(rest)
}

// regionOf is a footprint Region: "global" for IAM and an empty region.
func regionOf(typ, region string) string {
	if strings.HasPrefix(typ, "AWS::IAM::") || region == "" {
		return fs.RegionGlobal
	}
	return region
}

// addManaged takes one row of the spawn:managed tag scan.
func (b *fpBuilder) addManaged(m ManagedResource) {
	arn := m.ARN
	if arn == "" && m.ResourceType == "address" {
		arn = fmt.Sprintf("arn:aws:ec2:%s:%s:elastic-ip/%s", m.Region, b.account, m.ID)
	}
	typ, name := identify(arn)
	if typ == "" {
		return
	}
	f := b.add(footprint.Resource{ARN: arn, Type: typ, Region: regionOf(typ, m.Region), Name: name, Tags: cloneTags(m.Tags)})
	switch typ {
	case fs.TypeInstance:
		switch m.State {
		case "pending", "running", "shutting-down", "stopping", "stopped":
			f.InUse = "instance is " + m.State
		}
	case fs.TypeVolume:
		if m.State != "" && m.State != "available" && m.State != "deleted" {
			f.InUse = "volume is " + m.State
		}
	case fs.TypePlacementGroup:
		if m.State != "empty" {
			f.InUse = "an instance is in the group"
		}
	case fs.TypeEIP:
		switch {
		case !IsLaunchAddress(m):
			// A launch address an older spawn tagged spawn:managed alone is
			// residue like any other, and foreign (spawn#1658): listed for
			// --adopt, never released unadopted.
			f.UserData = "an Elastic IP spawn did not allocate is the user's (#262)"
		case m.State != "unassociated":
			f.InUse = "associated (" + m.State + ")"
		}
	}
}

// scanSporeTagged adds what carries spore-host:managed-by (any tool) in
// region, which the spawn:managed scan does not see when only the new tag is
// on it, and which is how another tool's resources are listed as foreign.
func (b *fpBuilder) scanSporeTagged(ctx context.Context, region string) {
	p := rgt.NewGetResourcesPaginator(rgt.NewFromConfig(b.c.regionalConfig(region)), &rgt.GetResourcesInput{
		TagFilters: []rgttypes.TagFilter{{Key: aws.String(libtags.ManagedBy)}},
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			// A gap: another tool's instances keep the security groups
			// and profile they use, and this is how spawn's resources that
			// carry only the new tag are found.
			b.gap(region, fmt.Sprintf("%s: %s tag scan: %v", region, libtags.ManagedBy, err))
			return
		}
		for _, m := range page.ResourceTagMappingList {
			arn := aws.ToString(m.ResourceARN)
			typ, name := identify(arn)
			if typ == "" || typ == fs.TypePlacementGroup {
				// Placement groups come keyed by id; the dedicated scan
				// (scanPlacementGroups) lists them by name (#713).
				continue
			}
			tags := map[string]string{}
			for _, t := range m.Tags {
				tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
			}
			b.add(footprint.Resource{ARN: arn, Type: typ, Region: regionOf(typ, region), Name: name, Tags: tags})
		}
	}
}

// addControlPlane takes one row of the name-matched control-plane or global
// scan.
func (b *fpBuilder) addControlPlane(r ControlPlaneResource) {
	arn := r.ARN
	typ := map[string]string{
		"lambda/function": fs.TypeFunction, "logs/log-group": fs.TypeLogGroup,
		"events/event-bus": fs.TypeEventBus, "events/rule": fs.TypeRule,
		"scheduler/schedule": fs.TypeSchedule, "dynamodb/table": fs.TypeTable,
		"iam/role": fs.TypeRole, "iam/instance-profile": fs.TypeInstanceProfile,
		"s3/bucket": fs.TypeBucket,
	}[r.Service+"/"+r.Kind]
	if typ == "" {
		return
	}
	if arn == "" && typ == fs.TypeTable {
		arn = fmt.Sprintf("arn:aws:dynamodb:%s:%s:table/%s", r.Region, b.account, r.Name)
	}
	region := r.Region
	if typ == fs.TypeBucket {
		region = r.bucketRegion
	}
	f := b.add(footprint.Resource{ARN: arn, Type: typ, Region: regionOf(typ, region), Name: r.Name})
	switch typ {
	case fs.TypeInstanceProfile:
		if b.profileRoles == nil {
			b.profileRoles = map[string][]string{}
		}
		b.profileRoles[arn] = r.profileRoleARNs
	case fs.TypeBucket:
		if b.bucketRegion == nil {
			b.bucketRegion = map[string]string{}
		}
		b.bucketRegion[arn] = r.bucketRegion
	case fs.TypeSchedule:
		if r.scheduleState == "ENABLED" {
			f.InUse = "an enabled schedule"
		}
	case fs.TypeFunction, fs.TypeEventBus, fs.TypeRule, fs.TypeTable:
		f.Residue = "spore.host control-plane machinery"
	case fs.TypeLogGroup:
		if !strings.HasPrefix(r.Warn, "orphaned") {
			f.Residue = "spore.host control-plane machinery"
		}
	}
}

// scanPolicies adds the customer-managed policies under /spore-host/: the
// spored managed policies and the spawn-instance boundary.
func (b *fpBuilder) scanPolicies(ctx context.Context) {
	ic := iam.NewFromConfig(b.c.regionalConfig(""))
	p := iam.NewListPoliciesPaginator(ic, &iam.ListPoliciesInput{
		Scope: iamtypes.PolicyScopeTypeLocal, PathPrefix: aws.String(instancerole.SporedPolicyPath),
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			// Not a gap: a managed policy depends on nothing, so one left
			// out keeps nothing; it is only not planned itself.
			b.warn(fmt.Sprintf("iam policies under %s: %v (listing them needs iam:ListPolicies)", instancerole.SporedPolicyPath, err))
			return
		}
		for _, pol := range page.Policies {
			arn := aws.ToString(pol.Arn)
			tags, err := listPolicyTags(ctx, ic, arn)
			if err != nil {
				// Untagged, not the pages read before the failure: one
				// could carry managed-by=spawn and a later one the
				// permanent tag. Untagged is foreign, never deleted.
				tags = map[string]string{}
				b.warn(fmt.Sprintf("iam policy %s: tags: %v (reading them needs iam:ListPolicyTags)", arn, err))
			}
			b.add(footprint.Resource{ARN: arn, Type: fs.TypeManagedPolicy, Region: fs.RegionGlobal,
				Name: aws.ToString(pol.PolicyName), Tags: tags})
			if b.policyUse == nil {
				b.policyUse = map[string]policyUse{}
			}
			b.policyUse[arn] = policyUse{attached: aws.ToInt32(pol.AttachmentCount), boundary: aws.ToInt32(pol.PermissionsBoundaryUsageCount)}
		}
	}
}

// markPolicies classes each listed policy by what holds it (spawn#1720),
// once enrichIAM has read every role's attached policies into its DependsOn.
//
// A policy that is the boundary of anything, or is attached to more than the
// roles this footprint lists with it attached (a user, a group, a role it
// does not list), is in use by something teardown cannot see or remove:
// active, so kept. One attached only to roles listed here is not in use of
// its own: each of those roles depends on it, so footprint.Execute deletes
// it only after every one of them is gone, and skips it when one is kept.
// Classing it active would keep it even then, and leave every spored policy
// behind an idle teardown.
//
// A role whose attached policies could not be listed is a gap (enrichIAM),
// and counts here as not listing the policy: more of it is outside, never
// less.
func (b *fpBuilder) markPolicies() {
	listed := map[string]int32{}
	for _, i := range b.ofType(fs.TypeRole, "") {
		seen := map[string]bool{}
		for _, p := range b.res[i].DependsOn {
			if !seen[p] {
				seen[p] = true
				listed[p]++
			}
		}
	}
	for arn, u := range b.policyUse {
		f := b.facts[arn]
		if f == nil {
			continue
		}
		switch outside := u.attached - listed[arn]; {
		case u.boundary > 0:
			f.InUse = fmt.Sprintf("the permissions boundary of %d user(s) or role(s)", u.boundary)
		case outside > 0:
			f.InUse = fmt.Sprintf("attached to %d user(s), group(s) or role(s) this footprint does not list", outside)
		case u.attached > 0:
			f.Residue = fmt.Sprintf("attached only to %d role(s) listed here, which teardown removes first", u.attached)
		}
	}
}

func listPolicyTags(ctx context.Context, ic *iam.Client, arn string) (map[string]string, error) {
	tags := map[string]string{}
	p := iam.NewListPolicyTagsPaginator(ic, &iam.ListPolicyTagsInput{PolicyArn: aws.String(arn)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return tags, err
		}
		for _, t := range page.Tags {
			tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
	}
	return tags, nil
}

// failedStackStatus are the stack states that leave nothing running: a
// failed create rolled back, or a delete that did not finish.
var failedStackStatus = map[string]bool{
	"ROLLBACK_COMPLETE": true, "ROLLBACK_FAILED": true, "DELETE_FAILED": true, "CREATE_FAILED": true,
}

// scanStacks adds the CloudFormation stacks named like spore.host's (the
// bot, the cross-account reaper role, the member events, the scheduler
// role, calque's and lagotto's).
//
// DescribeStacks with no StackName lists every stack, and CloudFormation
// authorizes that as cloudformation:ListStacks as well as DescribeStacks
// (the Service Authorization Reference's DescribeStacks operation); a
// principal holding only DescribeStacks is denied the whole call
// (spawn#1684). ListStacks has no resource-level ARN, and an unnamed
// DescribeStacks is not authorized against a stack ARN, so both are
// Resource '*'.
//
// Each stack's resources are listed too (cloudformation:ListStackResources,
// spawn#1689), so that what a stack made is kept with it (linkStacks). A
// listing that fails is a gap: a resource the stack made could match a
// pattern and be planned for deletion from under it.
func (b *fpBuilder) scanStacks(ctx context.Context, region string) {
	cf := cloudformation.NewFromConfig(b.c.regionalConfig(region))
	p := cloudformation.NewDescribeStacksPaginator(cf, &cloudformation.DescribeStacksInput{})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			// A gap: a stack owns what it made, and one mid-operation is a
			// deploy under way.
			b.gap(region, fmt.Sprintf("%s: cloudformation stacks: %v (listing them needs cloudformation:DescribeStacks and cloudformation:ListStacks)", region, err))
			return
		}
		for _, st := range page.Stacks {
			name := aws.ToString(st.StackName)
			b.stackStatus[aws.ToString(st.StackId)] = string(st.StackStatus)
			if !matchesFootprintName(name) {
				continue
			}
			tags := map[string]string{}
			for _, t := range st.Tags {
				tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
			}
			f := b.add(footprint.Resource{ARN: aws.ToString(st.StackId), Type: fs.TypeStack, Region: region, Name: name, Tags: tags})
			status := string(st.StackStatus)
			b.listStackResources(ctx, cf, region, aws.ToString(st.StackId), name, status)
			switch {
			case strings.HasSuffix(status, "_IN_PROGRESS"):
				f.InUse = "stack is " + status
			case failedStackStatus[status]:
			default:
				f.Residue = "a deployed spore.host stack (" + status + ")"
			}
		}
	}
	// Complete: a stack ID it did not return is a stack that no longer
	// exists (linkStacks).
	b.stacksListed[region] = true
}

// stackResourcesAPI is the slice of CloudFormation listStackResources reads.
type stackResourcesAPI interface {
	ListStackResources(ctx context.Context, in *cloudformation.ListStackResourcesInput, optFns ...func(*cloudformation.Options)) (*cloudformation.ListStackResourcesOutput, error)
}

// listedStack is a stack the footprint listed, its status, and the
// resources it made.
type listedStack struct {
	arn, name, region, status string
	resources                 []stackResource
}

// stackResource is one resource a stack made: its CloudFormation type,
// physical ID (a name, an ID, an ARN or, for a queue, its URL) and status.
type stackResource struct{ typ, physical, status string }

// listStackResources records the resources the stack arn made
// (ListStackResources), for linkStacks. One the stack has deleted
// (DELETE_COMPLETE) is no longer its. A listing that fails is a gap in
// region's plan and the global one (spawn#1689).
func (b *fpBuilder) listStackResources(ctx context.Context, api stackResourcesAPI, region, arn, name, status string) {
	st := listedStack{arn: arn, name: name, region: region, status: status}
	p := cloudformation.NewListStackResourcesPaginator(api, &cloudformation.ListStackResourcesInput{StackName: aws.String(arn)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			b.gap(region, fmt.Sprintf("%s: cloudformation stack %s: its resources: %v (listing them needs cloudformation:ListStackResources; "+
				"without them, what the stack made is not kept with it)", region, name, err))
			break
		}
		for _, r := range page.StackResourceSummaries {
			if r.ResourceStatus == cftypes.ResourceStatusDeleteComplete {
				continue
			}
			st.resources = append(st.resources, stackResource{typ: aws.ToString(r.ResourceType), physical: aws.ToString(r.PhysicalResourceId),
				status: string(r.ResourceStatus)})
		}
	}
	// Kept even when the listing failed: the aws:cloudformation:stack-id
	// tag still links what it can.
	b.stacks = append(b.stacks, st)
}

// cfnStackIDTag is the tag CloudFormation puts on a resource it made, where
// the type takes tags: the stack's ARN. IAM roles carry none.
const cfnStackIDTag = "aws:cloudformation:stack-id"

// linkStacks keeps what each stack made with it (spawn#1689): a resource a
// listed stack's resources name, or tagged with its stack ID, is a
// dependency of the stack's row, so a plan that keeps the stack (no pattern
// deletes a stack) skips it; and its Facts.Stack classes it permanent,
// which holds across planners that plan one scope at a time, where a
// regional stack's row is not in the global plan of the role it made.
//
// What a stack cannot be relied on to remove is not kept with it (#1689
// review), so teardown can, and the reason says why:
//
//   - what a failed stack made (failedStackStatus: a delete or rollback
//     that did not finish), or what its stack could not delete
//     (DELETE_FAILED) while no operation of the stack's is under way: it
//     blocks the stack's delete, which can be retried once it is gone;
//   - what a stack that no longer exists left (a retained resource): its
//     stack-id tag names a stack in a region whose listing completed and
//     did not return it.
//
// Each of those is also released from its stack (release): the
// aws:cloudformation tags stay on it for good, and footprint.Deletable
// refuses what they name (libs#100) unless the footprint says it read that
// stack and found it no longer holds the resource. Only these read it so: a
// stack whose listing failed, or that is mid-operation, releases nothing.
//
// Nor is anything released that a live stack holds (holder): one a gone or
// failed stack retained may since have been imported into another listed
// stack, which its tags do not name. Every listed stack's resources are
// read before any release, whichever stack the tags name or the listing
// returns first (#1741 review).
//
// A stack-id tag naming a stack the listing returned but the footprint did
// not list (another tool's or a user's) is that stack's: permanent, with no
// row to depend on. One naming a stack in a region not scanned, or in
// another account, cannot be judged: a gap holds the resource's plan, or
// for an unscanned region or another account it is out of every plan,
// rather than calling it either.
func (b *fpBuilder) linkStacks() {
	byARN := map[string]*listedStack{}
	for i := range b.stacks {
		byARN[b.stacks[i].arn] = &b.stacks[i]
	}
	for i := range b.res {
		r := &b.res[i]
		if r.Type == fs.TypeStack {
			continue
		}
		f := b.facts[r.ARN]
		id := r.Tags[cfnStackIDTag]
		if id != "" {
			// Buckets are listed account-wide: one in, or made by a stack
			// in, a region this footprint does not scan cannot be judged
			// here, and is kept out of every plan, with no gap: a gap is a
			// listing that failed, not one out of scope (#1689 review).
			if region := b.outOfScope(r, id); region != "" {
				f.OutOfScope = fmt.Sprintf("its CloudFormation stack %s is in %s, which this footprint does not scan, so whether the stack "+
					"still owns it is not known here: teardown leaves it (a footprint of %s judges it)", id, region, region)
				continue
			}
		}
		if h := b.holder(*r, byARN[id]); h != nil {
			b.keepWith(r, f, h)
			continue
		}
		var owner *listedStack
		switch {
		case id != "" && !b.inAccount(id):
			// The footprint lists this account's stacks only: one in
			// another account it never read, so it is not "gone" (#1741
			// review). Nor, with the footprint's own account unknown, is
			// any.
			where := "is not in this account (" + b.account + ")"
			if b.account == "" {
				where = "cannot be matched to this account, which the footprint could not read"
			}
			f.OutOfScope = fmt.Sprintf("its CloudFormation stack %s %s, so whether the stack still owns it is not known here: "+
				"teardown leaves it", id, where)
			continue
		case id != "":
			if owner = byARN[id]; owner == nil {
				b.unlistedStack(r, f, id)
				continue
			}
		default:
			for j := range b.stacks {
				if b.stacks[j].owns(*r) {
					owner = &b.stacks[j]
					break
				}
			}
			if owner == nil {
				continue
			}
		}
		// No live stack holds it (holder), so owner is failed, or could not
		// delete it (DELETE_FAILED) and has no operation under way.
		if failedStackStatus[owner.status] {
			f.Litter = fmt.Sprintf("its stack %s is %s: teardown may delete it, so that the stack's delete can be retried", owner.name, owner.status)
		} else {
			f.Litter = fmt.Sprintf("its stack %s could not delete it (DELETE_FAILED): teardown may, so that the stack's delete can be retried", owner.name)
		}
		b.release(r, owner.arn)
	}
}

// holder is the listed stack that still holds r, or nil: tagged (the stack
// r's stack-id tag names, if listed), when it holds r, else the first
// listed stack whose resources name r and that holds it. A stack holds
// what it can be relied on to remove: it is not failed, and what it could
// not delete (DELETE_FAILED) it holds only while an operation of its is
// under way. The stack r's tags name holds r even if its resources do not
// name it (keeps).
func (b *fpBuilder) holder(r footprint.Resource, tagged *listedStack) *listedStack {
	if tagged != nil {
		if made, _ := tagged.find(r); tagged.keeps(made) {
			return tagged
		}
	}
	for j := range b.stacks {
		if made, ok := b.stacks[j].find(r); ok && b.stacks[j].keeps(made) {
			return &b.stacks[j]
		}
	}
	return nil
}

// keeps reports whether the stack still holds made, one of its resources
// (the zero value for one its resources do not name): it is not failed,
// and made is not one it could not delete while no operation of the
// stack's is under way.
func (s listedStack) keeps(made stackResource) bool {
	if failedStackStatus[s.status] {
		return false
	}
	return made.status != string(cftypes.ResourceStatusDeleteFailed) || strings.HasSuffix(s.status, "_IN_PROGRESS")
}

// keepWith keeps r with the stack s, which holds it: its Facts.Stack, and a
// dependency of s's row.
func (b *fpBuilder) keepWith(r *footprint.Resource, f *fs.Facts, s *listedStack) {
	f.Stack = s.name
	if si, ok := b.byARN[s.arn]; ok && !slices.Contains(b.res[si].DependsOn, r.ARN) {
		b.res[si].DependsOn = append(b.res[si].DependsOn, r.ARN)
	}
}

// unlistedStack judges r, tagged with the ID of a stack in this account the
// footprint did not list (linkStacks).
func (b *fpBuilder) unlistedStack(r *footprint.Resource, f *fs.Facts, id string) {
	_, name := identify(id)
	region := stackRegion(id)
	status, exists := b.stackStatus[id]
	switch {
	case exists && failedStackStatus[status]:
		f.Litter = fmt.Sprintf("its stack %s is %s: teardown may delete it, so that the stack's delete can be retried", name, status)
		b.release(r, id)
	case exists:
		f.Stack = name
	case b.stacksListed[region]:
		f.Litter = fmt.Sprintf("its stack %s no longer exists", id)
		b.release(r, id)
	}
	// Otherwise its region's stack listing failed, a gap already (an
	// unscanned region is outOfScope's), and it is released from nothing:
	// footprint.Deletable keeps it for the stack its tags name.
}

// release records that the footprint read stack (its ID) and found that it
// no longer holds r: it is gone, or failed, or could not delete r, and no
// live stack holds r (linkStacks). footprint.Deletable then judges r as if
// no stack owned it, unless its aws:cloudformation tags name another stack.
// It is set whether or not the tags the footprint read carry the stack: the
// re-check before a delete judges r by its live tags, and those may.
//
// Only a stack in this account is released: the footprint read no other
// account's stacks (#1741 review).
func (b *fpBuilder) release(r *footprint.Resource, stack string) {
	if b.inAccount(stack) {
		r.StackReleased = stack
	}
}

// inAccount reports whether the stack ARN id names this footprint's
// account (arn:aws:cloudformation:<region>:<account>:...). False when
// either is unknown.
func (b *fpBuilder) inAccount(id string) bool {
	return b.account != "" && stackAccount(id) == b.account
}

// stackRegion is the region a stack ARN names (arn:aws:cloudformation:
// <region>:...), or "".
func stackRegion(id string) string {
	if parts := strings.SplitN(id, ":", 5); len(parts) == 5 {
		return parts[3]
	}
	return ""
}

// stackAccount is the account a stack ARN names (arn:aws:cloudformation:
// <region>:<account>:...), or "".
func stackAccount(id string) string {
	if parts := strings.SplitN(id, ":", 6); len(parts) == 6 {
		return parts[4]
	}
	return ""
}

// outOfScope is the unscanned region r, tagged with stack id, is from: a
// bucket's own region, else the stack's. "" when both are scanned (or
// unknown).
func (b *fpBuilder) outOfScope(r *footprint.Resource, id string) string {
	for _, region := range []string{b.bucketRegion[r.ARN], stackRegion(id)} {
		if region != "" && region != fs.RegionGlobal && !b.scanned[region] {
			return region
		}
	}
	return ""
}

// owns reports whether one of the stack's resources is r (find).
func (s listedStack) owns(r footprint.Resource) bool {
	_, ok := s.find(r)
	return ok
}

// find is the stack's resource that is r: the same type, in the stack's
// region (or global, for IAM), and a physical ID that is r's ARN, its name
// or the ID its ARN ends in; for a queue, its URL's last part; for an
// EventBridge rule, "bus|rule" (or "rule", on the default bus) against the
// bus and name in r's ARN.
func (s listedStack) find(r footprint.Resource) (stackResource, bool) {
	if r.Region != s.region && r.Region != fs.RegionGlobal {
		return stackResource{}, false
	}
	_, short := identify(r.ARN)
	for _, sr := range s.resources {
		if sr.typ != r.Type || sr.physical == "" {
			continue
		}
		id := sr.physical
		switch r.Type {
		case fs.TypeQueue:
			id = id[strings.LastIndexByte(id, '/')+1:]
		case fs.TypeRule:
			if ruleOf(id) == ruleARNOf(r.ARN) {
				return sr, true
			}
			continue
		}
		if id == r.ARN || id == r.Name || id == short {
			return sr, true
		}
	}
	return stackResource{}, false
}

// eventRule is an EventBridge rule's bus and name.
type eventRule struct{ bus, name string }

// ruleOf is a rule's physical ID: "bus|rule", or "rule" on the default bus.
func ruleOf(physical string) eventRule {
	if bus, name, ok := strings.Cut(physical, "|"); ok {
		return eventRule{bus, name}
	}
	return eventRule{"default", physical}
}

// ruleARNOf is a rule ARN's bus and name: rule/bus/name, or rule/name on
// the default bus. The zero value for an ARN that is not a rule's.
func ruleARNOf(arn string) eventRule {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 {
		return eventRule{}
	}
	rest, ok := strings.CutPrefix(parts[5], "rule/")
	if !ok || rest == "" {
		return eventRule{}
	}
	if bus, name, ok := strings.Cut(rest, "/"); ok {
		return eventRule{bus, name}
	}
	return eventRule{"default", rest}
}

// PipelineTopicPrefix starts the SNS topics the pipeline orchestrator
// creates.
const PipelineTopicPrefix = "spawn-pipeline-"

// scanTopics adds the spawn-pipeline-* SNS topics.
func (b *fpBuilder) scanTopics(ctx context.Context, region string) {
	sc := sns.NewFromConfig(b.c.regionalConfig(region))
	p := sns.NewListTopicsPaginator(sc, &sns.ListTopicsInput{})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			// Not a gap, nor a topic's tags below: a plan never deletes a
			// topic, and nothing in one depends on a topic.
			b.warn(fmt.Sprintf("%s: sns topics: %v (listing them needs sns:ListTopics)", region, err))
			return
		}
		for _, t := range page.Topics {
			arn := aws.ToString(t.TopicArn)
			_, name := identify(arn)
			if !strings.HasPrefix(name, PipelineTopicPrefix) {
				continue
			}
			tags := map[string]string{}
			if out, err := sc.ListTagsForResource(ctx, &sns.ListTagsForResourceInput{ResourceArn: aws.String(arn)}); err != nil {
				b.warn(fmt.Sprintf("%s: sns topic %s: tags: %v (reading them needs sns:ListTagsForResource)", region, name, err))
			} else {
				for _, tg := range out.Tags {
					tags[aws.ToString(tg.Key)] = aws.ToString(tg.Value)
				}
			}
			b.add(footprint.Resource{ARN: arn, Type: fs.TypeTopic, Region: region, Name: name, Tags: tags})
		}
	}
}

// CalqueNamePrefix and CalqueNFSGroup are calque's names (calque#227): spawn
// lists them so the account's whole spore.host footprint is in one report,
// as foreign, so spawn never deletes them.
const (
	CalqueNamePrefix = "calque-"
	CalqueNFSGroup   = "calque-nfs-sg"
)

// scanCalque adds calque's queues, its NFS security group and its AMIs in
// region. calque's roles and instance profiles come from the global scan,
// whose name prefixes include calque.
func (b *fpBuilder) scanCalque(ctx context.Context, region string) {
	cfg := b.c.regionalConfig(region)
	qc := sqs.NewFromConfig(cfg)
	qp := sqs.NewListQueuesPaginator(qc, &sqs.ListQueuesInput{QueueNamePrefix: aws.String(CalqueNamePrefix)})
	for qp.HasMorePages() {
		page, err := qp.NextPage(ctx)
		if err != nil {
			// Not a gap, nor the group and AMIs below: calque's resources
			// are foreign, never deleted, and none of them depends on
			// anything a plan deletes.
			b.warn(fmt.Sprintf("%s: calque queues: %v (listing them needs sqs:ListQueues)", region, err))
			break
		}
		for _, url := range page.QueueUrls {
			name := url[strings.LastIndex(url, "/")+1:]
			tags := map[string]string{}
			if out, err := qc.ListQueueTags(ctx, &sqs.ListQueueTagsInput{QueueUrl: aws.String(url)}); err == nil {
				tags = out.Tags
			}
			b.add(footprint.Resource{ARN: fmt.Sprintf("arn:aws:sqs:%s:%s:%s", region, b.account, name),
				Type: fs.TypeQueue, Region: region, Name: name, Tags: tags})
		}
	}

	ec := ec2.NewFromConfig(cfg)
	sgs, err := ec.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{
		Filters: []ec2types.Filter{{Name: aws.String("group-name"), Values: []string{CalqueNFSGroup}}},
	})
	if err != nil {
		b.warn(fmt.Sprintf("%s: calque security group: %v", region, err))
	} else {
		for _, g := range sgs.SecurityGroups {
			b.add(footprint.Resource{ARN: fmt.Sprintf("arn:aws:ec2:%s:%s:security-group/%s", region, b.account, aws.ToString(g.GroupId)),
				Type: fs.TypeSecurityGroup, Region: region, Name: aws.ToString(g.GroupName), Tags: ec2TagMap(g.Tags)})
		}
	}

	imgs, err := ec.DescribeImages(ctx, &ec2.DescribeImagesInput{
		Owners:  []string{"self"},
		Filters: []ec2types.Filter{{Name: aws.String("name"), Values: []string{CalqueNamePrefix + "*"}}},
	})
	if err != nil {
		b.warn(fmt.Sprintf("%s: calque AMIs: %v", region, err))
		return
	}
	for _, im := range imgs.Images {
		b.add(footprint.Resource{ARN: fmt.Sprintf("arn:aws:ec2:%s::image/%s", region, aws.ToString(im.ImageId)),
			Type: fs.TypeImage, Region: region, Name: aws.ToString(im.Name), Tags: ec2TagMap(im.Tags)})
	}
}

func ec2TagMap(ts []ec2types.Tag) map[string]string {
	m := make(map[string]string, len(ts))
	for _, t := range ts {
		m[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return m
}

func cloneTags(t map[string]string) map[string]string {
	m := make(map[string]string, len(t))
	for k, v := range t {
		m[k] = v
	}
	return m
}

// ofType returns the indexes of the resources of typ in region ("" for any).
func (b *fpBuilder) ofType(typ, region string) []int {
	var out []int
	for i, r := range b.res {
		if r.Type == typ && (region == "" || r.Region == region) {
			out = append(out, i)
		}
	}
	return out
}

func idOf(arn string) string { return arn[strings.LastIndex(arn, "/")+1:] }

// liveInstanceStates are the states in which an instance holds what it uses.
var liveInstanceStates = []string{"pending", "running", "shutting-down", "stopping", "stopped"}

// enrichEC2 reads, per region, what the tag scans do not carry: security
// group and key pair names, which security groups a network interface
// carries, what each instance depends on, and which FSx filesystems a live
// instance references.
func (b *fpBuilder) enrichEC2(ctx context.Context, regions []string) {
	for _, region := range regions {
		ec := ec2.NewFromConfig(b.c.regionalConfig(region))

		// Security groups: name, and whether a network interface carries it.
		sgIdx := map[string]int{}
		var sgIDs []string
		for _, i := range b.ofType(fs.TypeSecurityGroup, region) {
			id := idOf(b.res[i].ARN)
			sgIdx[id] = i
			sgIDs = append(sgIDs, id)
		}
		for _, chunk := range chunks(sgIDs, 200) {
			out, err := ec.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{
				Filters: []ec2types.Filter{{Name: aws.String("group-id"), Values: chunk}},
			})
			if err != nil {
				// Not a gap: a group left named by its id matches no
				// spawn-* pattern, so it is kept.
				b.warn(fmt.Sprintf("%s: security group names: %v", region, err))
				break
			}
			for _, g := range out.SecurityGroups {
				if i, ok := sgIdx[aws.ToString(g.GroupId)]; ok {
					b.res[i].Name = aws.ToString(g.GroupName)
				}
			}
		}
		for _, chunk := range chunks(sgIDs, 200) {
			used := map[string]int{}
			p := ec2.NewDescribeNetworkInterfacesPaginator(ec, &ec2.DescribeNetworkInterfacesInput{
				Filters: []ec2types.Filter{{Name: aws.String("group-id"), Values: chunk}},
			})
			var err error
			for p.HasMorePages() {
				var page *ec2.DescribeNetworkInterfacesOutput
				if page, err = p.NextPage(ctx); err != nil {
					break
				}
				for _, ni := range page.NetworkInterfaces {
					for _, g := range ni.Groups {
						used[aws.ToString(g.GroupId)]++
					}
				}
			}
			for _, id := range chunk {
				f := b.facts[b.res[sgIdx[id]].ARN]
				switch {
				case err != nil:
					f.InUse = "its network interfaces could not be read: " + err.Error()
				case used[id] > 0:
					f.InUse = fmt.Sprintf("on %d network interface(s)", used[id])
				}
			}
			if err != nil {
				// A gap: the groups are classed active, so kept, but a
				// plan without the listing is held, not run (FootprintGap).
				b.gap(region, fmt.Sprintf("%s: network interfaces: %v (reading them needs ec2:DescribeNetworkInterfaces)", region, err))
			}
		}

		// Key pairs: name, and a workstation key is the user's.
		kpIdx := map[string]int{}
		var kpIDs []string
		for _, i := range b.ofType(fs.TypeKeyPair, region) {
			id := idOf(b.res[i].ARN)
			kpIdx[id] = i
			kpIDs = append(kpIDs, id)
			if b.res[i].Tags["spawn:purpose"] == "ssh-key" {
				b.facts[b.res[i].ARN].UserData = "the user's workstation key pair"
			}
		}
		if len(kpIDs) > 0 {
			out, err := ec.DescribeKeyPairs(ctx, &ec2.DescribeKeyPairsInput{
				Filters: []ec2types.Filter{{Name: aws.String("key-pair-id"), Values: kpIDs}},
			})
			if err != nil {
				// Not a gap: names only. Whether a key is the user's comes
				// from its tags, read above.
				b.warn(fmt.Sprintf("%s: key pair names: %v", region, err))
			} else {
				for _, k := range out.KeyPairs {
					if i, ok := kpIdx[aws.ToString(k.KeyPairId)]; ok {
						b.res[i].Name = aws.ToString(k.KeyName)
					}
				}
			}
		}

		// AMIs and snapshots hold what the user built.
		for _, t := range []string{fs.TypeImage, fs.TypeSnapshot} {
			for _, i := range b.ofType(t, region) {
				b.facts[b.res[i].ARN].UserData = "an image or snapshot the user built"
			}
		}

		// Instances: what each depends on.
		instIdx := map[string]int{}
		var instIDs []string
		for _, i := range b.ofType(fs.TypeInstance, region) {
			id := idOf(b.res[i].ARN)
			instIdx[id] = i
			instIDs = append(instIDs, id)
		}
		for _, chunk := range chunks(instIDs, 200) {
			p := ec2.NewDescribeInstancesPaginator(ec, &ec2.DescribeInstancesInput{
				Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: chunk}},
			})
			for p.HasMorePages() {
				page, err := p.NextPage(ctx)
				if err != nil {
					// A gap: without these links a kept instance no longer
					// keeps its security groups and profile.
					b.gap(region, fmt.Sprintf("%s: instance dependencies: %v", region, err))
					break
				}
				for _, rv := range page.Reservations {
					for _, inst := range rv.Instances {
						i, ok := instIdx[aws.ToString(inst.InstanceId)]
						if !ok {
							continue
						}
						for _, g := range inst.SecurityGroups {
							b.res[i].DependsOn = append(b.res[i].DependsOn,
								fmt.Sprintf("arn:aws:ec2:%s:%s:security-group/%s", region, b.account, aws.ToString(g.GroupId)))
						}
						if inst.IamInstanceProfile != nil {
							b.res[i].DependsOn = append(b.res[i].DependsOn, aws.ToString(inst.IamInstanceProfile.Arn))
						}
					}
				}
			}
		}

		// FSx: referenced by a live instance's lease tag.
		if fsx := b.ofType(fs.TypeFileSystem, region); len(fsx) > 0 {
			refs := map[string]string{}
			p := ec2.NewDescribeInstancesPaginator(ec, &ec2.DescribeInstancesInput{Filters: []ec2types.Filter{
				{Name: aws.String("tag-key"), Values: []string{"spawn:fsx-id", "spawn:fsx-pending"}},
				{Name: aws.String("instance-state-name"), Values: liveInstanceStates},
			}})
			var err error
			for p.HasMorePages() {
				var page *ec2.DescribeInstancesOutput
				if page, err = p.NextPage(ctx); err != nil {
					break
				}
				for _, rv := range page.Reservations {
					for _, inst := range rv.Instances {
						t := ec2TagMap(inst.Tags)
						for _, k := range []string{"spawn:fsx-id", "spawn:fsx-pending"} {
							if v := t[k]; v != "" {
								refs[v] = aws.ToString(inst.InstanceId)
							}
						}
					}
				}
			}
			for _, i := range fsx {
				f := b.facts[b.res[i].ARN]
				switch id := idOf(b.res[i].ARN); {
				case err != nil:
					f.InUse = "the instances that may use it could not be read: " + err.Error()
				case refs[id] != "":
					f.InUse = "referenced by " + refs[id]
				}
			}
		}
	}
}

func chunks(xs []string, n int) [][]string {
	var out [][]string
	for len(xs) > 0 {
		k := min(n, len(xs))
		out = append(out, xs[:k])
		xs = xs[k:]
	}
	return out
}

// enrichIAM reads the tags of the roles and instance profiles the name scan
// found (ListRoles and ListInstanceProfiles return none), and their
// dependencies: a profile depends on its roles, a role on its attached
// policies.
func (b *fpBuilder) enrichIAM(ctx context.Context) {
	ic := iam.NewFromConfig(b.c.regionalConfig(""))
	for _, i := range b.ofType(fs.TypeRole, "") {
		r := &b.res[i]
		if len(r.Tags) == 0 {
			tags := map[string]string{}
			p := iam.NewListRoleTagsPaginator(ic, &iam.ListRoleTagsInput{RoleName: aws.String(r.Name)})
			for p.HasMorePages() {
				page, err := p.NextPage(ctx)
				if err != nil {
					// Not a gap: the role is left untagged (not with the
					// pages read before the failure), so foreign,
					// never deleted; and a kept role keeps its policies.
					tags = map[string]string{}
					b.warn(fmt.Sprintf("iam role %s: tags: %v (reading them needs iam:ListRoleTags)", r.Name, err))
					break
				}
				for _, t := range page.Tags {
					tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
				}
			}
			r.Tags = tags
		}
		p := iam.NewListAttachedRolePoliciesPaginator(ic, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String(r.Name)})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if err != nil {
				// A gap: without these links a kept role no longer keeps
				// the policies attached to it.
				b.gap(fs.RegionGlobal, fmt.Sprintf("iam role %s: attached policies: %v", r.Name, err))
				break
			}
			for _, ap := range page.AttachedPolicies {
				r.DependsOn = append(r.DependsOn, aws.ToString(ap.PolicyArn))
			}
		}
	}
	for _, i := range b.ofType(fs.TypeInstanceProfile, "") {
		r := &b.res[i]
		if len(r.Tags) == 0 {
			tags := map[string]string{}
			p := iam.NewListInstanceProfileTagsPaginator(ic, &iam.ListInstanceProfileTagsInput{InstanceProfileName: aws.String(r.Name)})
			for p.HasMorePages() {
				page, err := p.NextPage(ctx)
				if err != nil {
					// Not a gap: left untagged, as a role's tags above.
					tags = map[string]string{}
					b.warn(fmt.Sprintf("iam instance profile %s: tags: %v (reading them needs iam:ListInstanceProfileTags)", r.Name, err))
					break
				}
				for _, t := range page.Tags {
					tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
				}
			}
			r.Tags = tags
		}
		r.DependsOn = append(r.DependsOn, b.profileRoles[r.ARN]...)
		if r.Name == instancerole.SharedProfileName {
			b.facts[r.ARN].Residue = "spawn's shared spored instance profile"
		}
		if b.orphaned(*r) {
			// What teardown's orphan rule makes of its tags (spawn#1739).
			// Its re-check decides, with the instances and schedules too.
			b.facts[r.ARN].Litter = instancerole.DecideOrphan(instancerole.OrphanFacts{Name: r.Name, Tags: r.Tags}, b.now).Reason
		}
	}
	for _, i := range b.ofType(fs.TypeRole, "") {
		if b.res[i].Name == instancerole.SharedRoleName {
			b.facts[b.res[i].ARN].Residue = "spawn's shared spored role"
		}
	}
}

// orphaned reports whether r is a per-task instance profile whose same-name
// role is gone: the profile listing has it holding no role, and the role
// listing has no role of its name. Not while any account-wide listing
// failed: the role may be one it missed, and the plan is held anyway.
func (b *fpBuilder) orphaned(r footprint.Resource) bool {
	roles, listed := b.profileRoles[r.ARN]
	if r.Type != fs.TypeInstanceProfile || !instancerole.IsCandidate(r.Name) || !listed || len(roles) > 0 {
		return false
	}
	for _, g := range b.gaps {
		if g.Region == fs.RegionGlobal {
			return false
		}
	}
	for _, i := range b.ofType(fs.TypeRole, "") {
		if b.res[i].Name == r.Name {
			return false
		}
	}
	return true
}

// enrichBuckets reads each bucket's region, its tags, and whether a results
// bucket is empty. Only an empty staging or results bucket is litter;
// anything else may hold the user's data.
//
// The region is the listing's, else the row's own (a tag scan's), else
// HeadBucket's (headBucketRegion, spawn#1818), and it becomes the row's
// Region, so what reads or tags the bucket later (the delete re-check,
// `spawn footprint --adopt`) does so in its region, and the class rules
// that need it (footprintspawn.IsReaperArtifactBucket) apply. A bucket
// whose region cannot be read stays as it was listed: user data, global,
// with the error in its reason; a warning, not a gap, since a bucket kept
// keeps nothing else.
func (b *fpBuilder) enrichBuckets(ctx context.Context) {
	for _, i := range b.ofType(fs.TypeBucket, "") {
		r := &b.res[i]
		f := b.facts[r.ARN]
		region := b.bucketRegion[r.ARN]
		if region == "" && r.Region != fs.RegionGlobal {
			region = r.Region
		}
		if region == "" {
			got, err := headBucketRegion(ctx, s3.NewFromConfig(b.c.regionalConfig("")), r.Name, b.account)
			if err != nil {
				f.UserData = "its region is unknown, so whether it is empty could not be checked: " + err.Error()
				b.warn(fmt.Sprintf("s3 bucket %s: region: the bucket listing named none, nor did HeadBucket: %v (kept as user data)", r.Name, err))
				continue
			}
			region = got
		}
		r.Region = region
		if b.bucketRegion == nil {
			b.bucketRegion = map[string]string{}
		}
		// For linkStacks (outOfScope): a bucket in a region not scanned.
		b.bucketRegion[r.ARN] = region
		sc := s3.NewFromConfig(b.c.regionalConfig(region))
		if len(r.Tags) == 0 {
			if out, err := sc.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{
				Bucket: aws.String(r.Name), ExpectedBucketOwner: aws.String(b.account),
			}); err == nil {
				r.Tags = map[string]string{}
				for _, t := range out.TagSet {
					r.Tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
				}
			} else if !strings.Contains(err.Error(), "NoSuchTagSet") {
				// Not a gap: left untagged, so foreign, never deleted.
				b.warn(fmt.Sprintf("s3 bucket %s: tags: %v", r.Name, err))
			}
		}
		switch {
		case strings.HasPrefix(r.Name, taskproto.StagingBucketPrefix):
			// Never listed (#1274): its objects expire after a day, and S3
			// refuses to delete it while it holds anything.
		case strings.HasPrefix(r.Name, "spawn-results-"):
			empty, err := bucketEmpty(ctx, sc, r.Name, b.account)
			switch {
			case err != nil:
				f.UserData = "whether it is empty could not be checked: " + err.Error()
			case !empty:
				f.UserData = "holds results"
			}
		default:
			f.UserData = "may hold the user's data"
		}
	}
}

// bucketEmpty reports whether a bucket holds no object version, delete
// marker or multipart upload.
func bucketEmpty(ctx context.Context, sc *s3.Client, bucket, owner string) (bool, error) {
	v, err := sc.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{
		Bucket: aws.String(bucket), ExpectedBucketOwner: aws.String(owner), MaxKeys: aws.Int32(1),
	})
	if err != nil {
		return false, err
	}
	if len(v.Versions) > 0 || len(v.DeleteMarkers) > 0 {
		return false, nil
	}
	u, err := sc.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{
		Bucket: aws.String(bucket), ExpectedBucketOwner: aws.String(owner), MaxUploads: aws.Int32(1),
	})
	if err != nil {
		return false, err
	}
	return len(u.Uploads) == 0, nil
}

// enrichControlPlaneTags reads the tags of the name-matched Lambda
// functions, log groups, tables, buses and rules, so their ownership is
// read from their tags rather than assumed from their names. A failed read
// leaves the resource untagged: foreign, which is never deleted.
func (b *fpBuilder) enrichControlPlaneTags(ctx context.Context) {
	for i := range b.res {
		r := &b.res[i]
		if len(r.Tags) > 0 {
			continue
		}
		cfg := b.c.regionalConfig(r.Region)
		tags := map[string]string{}
		var err error
		switch r.Type {
		case fs.TypeFunction:
			var out *lambda.ListTagsOutput
			if out, err = lambda.NewFromConfig(cfg).ListTags(ctx, &lambda.ListTagsInput{Resource: aws.String(r.ARN)}); err == nil {
				tags = out.Tags
			}
		case fs.TypeLogGroup:
			var out *cwlogs.ListTagsForResourceOutput
			if out, err = cwlogs.NewFromConfig(cfg).ListTagsForResource(ctx, &cwlogs.ListTagsForResourceInput{ResourceArn: aws.String(r.ARN)}); err == nil {
				tags = out.Tags
			}
		case fs.TypeTable:
			var out *dynamodb.ListTagsOfResourceOutput
			if out, err = dynamodb.NewFromConfig(cfg).ListTagsOfResource(ctx, &dynamodb.ListTagsOfResourceInput{ResourceArn: aws.String(r.ARN)}); err == nil {
				for _, t := range out.Tags {
					tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
				}
			}
		case fs.TypeEventBus, fs.TypeRule:
			var out *eventbridge.ListTagsForResourceOutput
			if out, err = eventbridge.NewFromConfig(cfg).ListTagsForResource(ctx, &eventbridge.ListTagsForResourceInput{ResourceARN: aws.String(r.ARN)}); err == nil {
				for _, t := range out.Tags {
					tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
				}
			}
		default:
			continue
		}
		if err != nil {
			// Not a gap: untagged, and these kinds have no pattern.
			b.warn(fmt.Sprintf("%s %s: tags: %v", r.Type, r.Name, err))
		}
		if tags == nil {
			tags = map[string]string{}
		}
		r.Tags = tags
	}
}

// markInUse marks the instance profiles on live instances, their roles, and
// the pool queues with workers, active. IAM is global, so every enabled
// region is checked whatever was scanned; if any cannot be, every role,
// profile and pool queue is active, since "unused" could not be shown
// (poolqueue.WorkersInUse, the check `spawn cleanup --pool-queues` and the
// reaper use; its Profiles are every live instance's, a superset of
// instancerole.ProfilesInUse's per-task ones).
func (b *fpBuilder) markInUse(ctx context.Context, scanned []string) {
	profiles := b.ofType(fs.TypeInstanceProfile, "")
	roles := b.ofType(fs.TypeRole, "")
	var queues []int
	for _, i := range b.ofType(fs.TypeQueue, "") {
		if _, ok := poolqueue.RunID(b.res[i].Name); ok {
			queues = append(queues, i)
		}
	}
	if len(profiles)+len(roles)+len(queues) == 0 {
		return
	}
	cfg := b.c.regionalConfig("")
	regions, err := instancerole.EnabledRegions(ctx, ec2.NewFromConfig(cfg), scanned...)
	var u poolqueue.InUse
	if err == nil {
		ec2s := make(map[string]instancerole.EC2Describer, len(regions))
		for _, r := range regions {
			ec2s[r] = ec2.NewFromConfig(b.c.regionalConfig(r))
		}
		u, err = poolqueue.WorkersInUse(ctx, ec2s)
	}
	if err != nil {
		// A gap: the profiles, roles and pool queues are classed active,
		// so kept, but a plan without the listing is held, not run
		// (FootprintGap). In the global plan, and the plan of each region
		// holding one of the queues.
		why := "the instances that may use it could not all be read: " + err.Error()
		w := "instances in every enabled region: " + err.Error()
		b.gap(fs.RegionGlobal, w)
		gapped := map[string]bool{}
		for _, i := range queues {
			if r := b.res[i].Region; !gapped[r] {
				gapped[r] = true
				b.gaps = append(b.gaps, FootprintGap{Region: r, Warning: w})
			}
		}
		for _, i := range append(append(profiles, roles...), queues...) {
			if f := b.facts[b.res[i].ARN]; f.InUse == "" {
				f.InUse = why
			}
		}
		return
	}
	usedRoles := map[string]string{}
	for _, i := range profiles {
		r := b.res[i]
		if u.Profiles[r.Name] {
			b.facts[r.ARN].InUse = "attached to a live instance"
			for _, role := range b.profileRoles[r.ARN] {
				usedRoles[role] = r.Name
			}
		}
	}
	for _, i := range roles {
		r := b.res[i]
		switch {
		case usedRoles[r.ARN] != "":
			b.facts[r.ARN].InUse = "its instance profile " + usedRoles[r.ARN] + " is attached to a live instance"
		case u.Profiles[r.Name]:
			// The same-name profile, when the profile itself was not listed.
			b.facts[r.ARN].InUse = "its instance profile is attached to a live instance"
		}
	}
	for _, i := range queues {
		r := b.res[i]
		if id, _ := poolqueue.RunID(r.Name); u.Holds(id) {
			b.facts[r.ARN].InUse = "the pool has live workers"
		}
	}
}
