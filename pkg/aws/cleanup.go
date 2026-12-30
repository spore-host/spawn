package aws

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	cwl "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	rgt "github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi"
	rgttypes "github.com/aws/aws-sdk-go-v2/service/resourcegroupstaggingapi/types"
	libtags "github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/pkg/sporetags"
)

// ManagedResource is one spawn-created AWS resource discovered by tag.
type ManagedResource struct {
	ARN          string
	Service      string // ec2, iam, dynamodb, logs, …
	ResourceType string // instance, security-group, key-pair, table, address, …
	ID           string // the resource id parsed from the ARN (best-effort)
	Region       string
	Tags         map[string]string
	// State is filled for EC2 instances (running/stopped/…) and for Elastic IPs
	// (address); empty otherwise. Address states are synthesized by scanAddresses:
	// "unassociated" (billable, attached to nothing) or "assoc:<instance-state>"
	// (attached to an instance in that state — billable while that state is not
	// running).
	State string
	// PublicIP / AssociationID are filled only for ResourceType == "address".
	// An address is USER-owned — surfaced for visibility, never released (#262)
	// — unless IsSpawnAllocatedAddress: the Elastic IP a multi-interface EFA
	// launch allocates for itself (#661), which cleanup releases once unassociated.
	PublicIP      string
	AssociationID string
	// LaunchInstanceState is the state of the instance a spawn-allocated,
	// unassociated address is tagged for ("running", "terminated", …, or
	// LaunchInstanceGone), filled by discovery; empty when not looked up.
	// IsOrphanedSpawnAddress decides on it (#1232).
	LaunchInstanceState string
}

// IsSpawnAllocatedAddress reports whether an address is an Elastic IP spawn
// allocated for a multi-interface EFA launch (#661) and spawn's to release:
// a launch address (IsLaunchAddress) tagged spore-host:managed-by=spawn
// (OwnedBySpawn). Only these are spawn's to release. A launch address
// tagged spawn:managed=true alone (allocated by a spawn before v0.168.0) is
// no claim of spawn's (spawn#1658), and one carrying another tool's
// spore-host:managed-by is that tool's launch's; every other Elastic IP is
// the user's (#262).
func IsSpawnAllocatedAddress(r ManagedResource) bool {
	return IsLaunchAddress(r) && OwnedBySpawn(r)
}

// IsLaunchAddress reports whether an address has the shape of one a launch
// allocated (#661): it names the instance it was allocated for and carries
// spawn's tag, spawn:managed=true or spore-host:managed-by=spawn, or another
// tool's spore-host:managed-by, which a launch through spawn's library copies
// from its instance. It says what the address is, not whose:
// IsSpawnAllocatedAddress is whether spawn may release it.
func IsLaunchAddress(r ManagedResource) bool {
	if r.ResourceType != "address" || r.Tags[ElasticIPInstanceTagKey] == "" {
		return false
	}
	return r.Tags["spawn:managed"] == "true" || r.Tags[libtags.ManagedBy] != ""
}

// OwnedBySpawn reports whether r is spawn's: tagged
// spore-host:managed-by=spawn, the only tag that makes a resource spawn's
// (spawn#1658). The legacy spawn:managed=true is no claim: spawn's library
// stamped it on what it launched for other tools, and an older spawn's
// resources carry it alone. Neither name nor spawn:created-by counts either.
// `spawn cleanup` removes, and `spawn orphans` reports as orphans, only
// these; whatever else discovery finds (it also reads spawn:managed=true, so
// that a running instance any tool launched through spawn keeps the shared
// infrastructure) is left as it is.
func OwnedBySpawn(r ManagedResource) bool {
	return libtags.IsManagedBy(r.Tags, libtags.ToolSpawn)
}

// IsRunningInstance reports whether this is an EC2 instance still running or
// pending — cleanup must never touch these.
func (r ManagedResource) IsRunningInstance() bool {
	return r.ResourceType == "instance" && (r.State == "running" || r.State == "pending")
}

// DiscoverOptions scopes a managed-resource discovery sweep.
type DiscoverOptions struct {
	// Region to search. Empty uses the client's configured region.
	Region string
	// OnlyMine excludes resources tagged for a DIFFERENT principal. When false,
	// every resource discovery finds in the account/region is returned.
	//
	// Note what it does NOT do: a resource with no spawn:iam-user tag is
	// INCLUDED. See ownedByCaller for why — in short, spawn only stamps that tag
	// on instances and volumes, so treating its absence as "someone else's"
	// turned --mine from a filter into a blackhole (spawn#708).
	OnlyMine bool
}

// ownedByCaller reports whether a resource is in scope for OnlyMine.
//
// The rule is "not someone else's", NOT "provably mine" — and the difference is
// the whole of spawn#708. The old check was:
//
//	if opts.OnlyMine && tags["spawn:iam-user"] != callerARN { continue }
//
// spawn:iam-user is written by pkg/aws/tags.go, the INSTANCE tag builder. Shared
// infrastructure — security groups, IAM roles and instance profiles, key pairs,
// log groups, DynamoDB tables — is created elsewhere and never gets it. A
// missing tag reads as "", which never equals a caller ARN, so for those classes
// the filter did not narrow the result, it EMPTIED it:
//
//	$ spawn orphans --region us-east-1
//	No orphaned spawn-managed resources in us-east-1.
//	$ spawn orphans --region us-east-1 --all
//	21 resource(s).     # 9 security groups, 12 IAM profiles, oldest 2026-07-19
//
// "Nothing to clean" is a believed answer, and it was wrong for as long as those
// resources existed.
//
// Untagged is treated as shared rather than foreign for two reasons. It is the
// only choice that helps the resources ALREADY out there — stamping the tag on
// new resources would leave today's orphans invisible forever, and they are the
// population that matters. And "mine" is a dubious notion for a security group
// that is deliberately shared and reused by name across runs and principals:
// #685's MPI group is exactly that, which is why CreateOrGetMPISecurityGroup is
// a get-or-create.
//
// It also matches what the two separately-scanned classes already do: neither
// scanAddresses nor scanPlacementGroups applies OnlyMine at all, because neither
// resource carries the tag.
func ownedByCaller(tags map[string]string, callerARN string) bool {
	owner := tags["spawn:iam-user"]
	return owner == "" || owner == callerARN
}

// managedResourceTagQueries are the Resource Groups Tagging API queries
// whose union is what DiscoverManagedResources finds, and so what `spawn
// footprint`, `spawn orphans` and `spawn cleanup` see: resources tagged
// spawn:managed=true, and resources tagged spore-host:managed-by=spawn. A
// creation path whose tags satisfy neither is invisible to all three.
//
// Finding is not owning (spawn#1658). Of what is found, only what carries
// spore-host:managed-by=spawn is spawn's (OwnedBySpawn): cleanup removes
// nothing else and orphans reports nothing else as an orphan. spawn:managed
// is still read so that the footprint lists an older spawn's resources (as
// foreign rows, for `spawn footprint --adopt`), and so that a running
// instance another tool launched through spawn's library, which carries
// spawn:managed=true and that tool's spore-host:managed-by, keeps the shared
// infrastructure from being cleaned up under it.
func managedResourceTagQueries() [][]rgttypes.TagFilter {
	return [][]rgttypes.TagFilter{
		{{Key: aws.String("spawn:managed"), Values: []string{"true"}}},
		{{Key: aws.String(libtags.ManagedBy), Values: []string{string(libtags.ToolSpawn)}}},
	}
}

// DiscoverManagedResources finds spawn's and spawn-tagged resources in one
// region via the Resource Groups Tagging API (managedResourceTagQueries: a
// tag query across all taggable services for each of spawn's two tags,
// merged by ARN), then enriches EC2 instances with their state so cleanup
// can refuse running ones. Results are scoped, when OnlyMine is set, to the
// caller's spawn:iam-user — the identity already stamped on every resource
// (#259), so cleanup acts only on what the caller owns. Which of them are
// spawn's is OwnedBySpawn's to say, not discovery's.
// Returns the resources and, separately, how many were excluded by OnlyMine.
// The count is reported rather than inferred because a scope that hides
// everything used to be indistinguishable from an account that is genuinely
// clean (#708), and "nothing to clean" is a believed answer.
func (c *Client) DiscoverManagedResources(ctx context.Context, opts DiscoverOptions) ([]ManagedResource, int, error) {
	cfg := c.regionalConfig(opts.Region)
	region := cfg.Region

	var callerARN string
	if opts.OnlyMine {
		_, userARN, err := c.GetCallerIdentityInfo(ctx)
		if err != nil {
			return nil, 0, fmt.Errorf("resolve caller identity for --mine scope: %w", err)
		}
		callerARN = userARN
	}

	rgtClient := rgt.NewFromConfig(cfg)

	var resources []ManagedResource
	// Counted so "nothing here" is never the whole story when it is not true
	// (#708): a scope that hid everything used to be indistinguishable from an
	// account that was genuinely clean.
	skippedByScope := 0
	// A resource carrying both tags comes back from both queries: taken once.
	seenARN := map[string]bool{}
	for _, filters := range managedResourceTagQueries() {
		paginator := rgt.NewGetResourcesPaginator(rgtClient, &rgt.GetResourcesInput{
			TagFilters: filters,
		})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				return nil, 0, fmt.Errorf("list tagged resources in %s: %w", region, err)
			}
			for _, m := range page.ResourceTagMappingList {
				arn := aws.ToString(m.ResourceARN)
				if seenARN[arn] {
					continue
				}
				seenARN[arn] = true
				tags := map[string]string{}
				for _, t := range m.Tags {
					tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
				}
				if opts.OnlyMine && !ownedByCaller(tags, callerARN) {
					skippedByScope++
					continue
				}
				svc, rtype, id := parseARN(arn)

				// Drop RGT's placement-group rows; scanPlacementGroups supersedes them.
				//
				// I claimed in #706 that RGT does not return placement groups at all.
				// That was wrong — it returns them keyed by GROUP ID:
				//
				//	arn:aws:ec2:us-east-1:…:placement-group/pg-040e64301b7f056f7
				//
				// and the probe I based the claim on was inconclusive because the
				// account had none at the time. Two bugs followed. Every managed group
				// was reported TWICE, once by id with no state and once by name with
				// one. And the id-keyed copy is undeletable: EC2's
				// DeletePlacementGroup takes a GroupName, so it fails with
				// InvalidPlacementGroup.Unknown — which RemoveResource's
				// ignoreNotFound then swallowed as success, so cleanup reported
				// deleting a group it had not touched.
				//
				// The dedicated scan is kept rather than RGT's row because RGT
				// supplies neither of the two things needed here: the NAME (required
				// to delete) and whether the group still has members (required to
				// know it is an orphan at all).
				if supersededByDedicatedScan(svc, rtype) {
					continue
				}

				resources = append(resources, ManagedResource{
					ARN:          arn,
					Service:      svc,
					ResourceType: rtype,
					ID:           id,
					Region:       region,
					Tags:         tags,
				})
			}
		}
	}

	// Enrich EC2 instances and volumes with their state — the tagging API
	// doesn't carry it, and cleanup/orphan decisions hinge on it (running vs.
	// stopped instances; available vs. in-use volumes).
	if err := c.enrichInstanceState(ctx, cfg, resources); err != nil {
		return nil, 0, err
	}
	if err := c.enrichVolumeState(ctx, cfg, resources); err != nil {
		return nil, 0, err
	}

	// Elastic IPs don't come back from the Resource Groups Tagging API (ec2:Address
	// isn't a taggable-in-RGT type here) and spawn never tags them anyway, so scan
	// them separately and append. Runs AFTER instance enrichment so an EIP attached
	// to a stopped instance can be classified as a billable leak (#262).
	addrs, err := c.scanAddresses(ctx, cfg, region, resources)
	if err != nil {
		return nil, 0, err
	}
	for _, a := range addrs {
		// A launch Elastic IP (#661) carries its launcher's spawn:iam-user,
		// so --mine scopes it like an instance. User-owned addresses carry
		// no such tag and are reported regardless, as before.
		if opts.OnlyMine && IsLaunchAddress(a) && !ownedByCaller(a.Tags, callerARN) {
			skippedByScope++
			continue
		}
		resources = append(resources, a)
	}

	// Placement groups are tagged spawn:managed=true and
	// spore-host:managed-by=spawn, but the tagging API does not return them
	// usefully either, so they were invisible to orphans and cleanup alike
	// (#685). Scanned separately, like addresses.
	pgs, err := c.scanPlacementGroups(ctx, cfg, region)
	if err != nil {
		return nil, 0, err
	}
	resources = append(resources, pgs...)

	sort.Slice(resources, func(i, j int) bool { return resources[i].ARN < resources[j].ARN })
	return resources, skippedByScope, nil
}

// describeAddressesAPI is the slice of EC2 that scanAddresses needs.
type describeAddressesAPI interface {
	DescribeAddresses(ctx context.Context, in *ec2.DescribeAddressesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error)
}

// scanAddresses lists Elastic IPs and returns the ones that look like billable
// leaks as synthetic address ManagedResources — for VISIBILITY only. spawn never
// allocates an EIP, so every address here is a user-owned static address; spawn
// reports it and NEVER releases it. Two leak shapes are surfaced:
//   - unassociated (attached to nothing) — always billable.
//   - associated to a spawn-managed instance that is NOT running (stopped) — an
//     EIP on a stopped instance still bills.
//
// An EIP attached to a running spawn instance is legitimate and is skipped.
// Addresses attached to instances spawn doesn't manage are ignored entirely.
func (c *Client) scanAddresses(ctx context.Context, cfg aws.Config, region string, resources []ManagedResource) ([]ManagedResource, error) {
	// Map instance-id -> state for the spawn-managed instances we just enriched.
	instState := map[string]string{}
	for _, r := range resources {
		if r.ResourceType == "instance" && r.ID != "" {
			instState[r.ID] = r.State
		}
	}

	var api orphanAddressAPI = ec2.NewFromConfig(cfg)
	out, err := api.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{})
	if err != nil {
		return nil, fmt.Errorf("describe elastic IPs in %s: %w", region, err)
	}
	addrs := classifyAddresses(out.Addresses, addressTags(out.Addresses), instState, region)
	// A spawn-allocated address is cleanup's to release only once its instance
	// is gone (IsOrphanedSpawnAddress), the same rule `spawn list` warns by.
	if err := resolveLaunchAddressInstances(ctx, api, addrs); err != nil {
		return nil, fmt.Errorf("%s: %w", region, err)
	}
	return addrs, nil
}

// classifyAddresses is the pure decision core of scanAddresses (testable without
// AWS): given the raw addresses and the spawn-managed instance states, it returns
// the billable-leak addresses as ManagedResources.
func classifyAddresses(addresses []ec2types.Address, eipTags []map[string]string, instState map[string]string, region string) []ManagedResource {
	var out []ManagedResource
	for idx, a := range addresses {
		instID := aws.ToString(a.InstanceId)
		assoc := aws.ToString(a.AssociationId)

		var state string
		switch {
		case instID == "" && assoc == "" && aws.ToString(a.NetworkInterfaceId) == "":
			skipAddress := false
			for k := range eipTags[idx] {
				if strings.HasPrefix(k, "aws:") {
					skipAddress = true
					break
				}
			}
			if skipAddress {
				continue
			}
			state = "unassociated"
		case instID != "":
			st, managed := instState[instID]
			if !managed {
				// Attached to an instance spawn doesn't manage — not our concern.
				continue
			}
			if st == "running" || st == "pending" {
				// Legitimately in use by a live spawn instance — not a leak.
				continue
			}
			// Attached to a stopped/other spawn instance — billable leak.
			state = "assoc:" + st
		default:
			// Associated to an ENI but no instance id — skip (rare; not a clear leak).
			continue
		}

		out = append(out, ManagedResource{
			Service:       "ec2",
			ResourceType:  "address",
			ID:            aws.ToString(a.AllocationId),
			Region:        region,
			State:         state,
			PublicIP:      aws.ToString(a.PublicIp),
			AssociationID: assoc,
			Tags:          eipTags[idx],
		})
	}
	return out
}

// ElasticIP describes an Elastic IP attached to an instance (for status output).
type ElasticIP struct {
	PublicIP     string
	AllocationID string
}

// GetInstanceElasticIP returns any Elastic IP associated with the given instance,
// or nil if none. Used by `spawn status` to surface an attached EIP so the user
// sees the (billable) static address they're holding — informational when the
// instance runs, a leak warning when it's stopped. spawn never releases it.
func (c *Client) GetInstanceElasticIP(ctx context.Context, region, instanceID string) (*ElasticIP, error) {
	ec2c := c.regionalEC2(region)
	out, err := ec2c.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{
		Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: []string{instanceID}}},
	})
	if err != nil {
		return nil, fmt.Errorf("describe elastic IPs for %s: %w", instanceID, err)
	}
	for _, a := range out.Addresses {
		return &ElasticIP{PublicIP: aws.ToString(a.PublicIp), AllocationID: aws.ToString(a.AllocationId)}, nil
	}
	return nil, nil
}

// enrichInstanceState fills the State field for any EC2 instance resources.
func (c *Client) enrichInstanceState(ctx context.Context, cfg aws.Config, resources []ManagedResource) error {
	var ids []string
	idx := map[string]int{}
	for i, r := range resources {
		if r.ResourceType == "instance" && r.ID != "" {
			ids = append(ids, r.ID)
			idx[r.ID] = i
		}
	}
	if len(ids) == 0 {
		return nil
	}

	ec2Client := ec2.NewFromConfig(cfg)
	return c.enrichInstanceStateWith(ctx, ec2Client, resources, ids, idx)
}

// enrichInstanceStateWith is enrichInstanceState's testable core: it takes the
// narrow describeInstancesAPI interface instead of building a live *ec2.Client,
// so the aged-out-instance regression (spawn#516) is unit-tested without real
// AWS or the substrate emulator (which doesn't reproduce the batch-NotFound
// failure the per-id fallback exists to handle).
func (c *Client) enrichInstanceStateWith(ctx context.Context, ec2Client describeInstancesAPI, resources []ManagedResource, ids []string, idx map[string]int) error {
	out, err := ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: ids})
	if err != nil {
		// EC2 fails the WHOLE batch with InvalidInstanceID.NotFound if ANY id is
		// already gone. Don't lose state for the survivors — fall back to a per-id
		// sweep so live instances still get their real state and only the truly
		// missing ones are marked deleted.
		if isInstanceNotFound(err) {
			return c.enrichInstanceStatePerID(ctx, ec2Client, resources, idx)
		}
		return fmt.Errorf("describe instance state: %w", err)
	}
	seen := make(map[string]bool, len(ids))
	for _, res := range out.Reservations {
		for _, inst := range res.Instances {
			id := aws.ToString(inst.InstanceId)
			if i, ok := idx[id]; ok {
				resources[i].State = string(inst.State.Name)
				seen[id] = true
			}
		}
	}
	// An instance id EC2 aged out of DescribeInstances entirely (not an error —
	// an empty result) is just as gone as one that 404s. Without this, State
	// stays "" for every id in this population, which enrichInstanceStatePerID's
	// fallback promises never happens but can't deliver on: the batch call
	// SUCCEEDED here (aged-out ids don't trigger InvalidInstanceID.NotFound, only
	// syntactically-invalid ones do), so the error branch above is never taken and
	// the fallback never runs (spawn#516). Mark them "deleted" in the success
	// path instead of relying on an error that EC2 doesn't raise for this case.
	for id, i := range idx {
		if !seen[id] {
			resources[i].State = "deleted"
		}
	}
	return nil
}

// describeInstancesAPI is the slice of EC2 that the per-id instance fallback
// needs — narrow enough to fake in tests (the substrate emulator doesn't
// reproduce the batch-NotFound failure this path exists to handle).
type describeInstancesAPI interface {
	DescribeInstances(ctx context.Context, in *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
}

// enrichInstanceStatePerID is the fallback when a batched DescribeInstances hits
// a NotFound: it queries each id individually, filling State for the ones that
// still exist and marking the rest "deleted" so a gone instance is never
// mistaken for one whose state is merely unknown.
func (c *Client) enrichInstanceStatePerID(ctx context.Context, ec2Client describeInstancesAPI, resources []ManagedResource, idx map[string]int) error {
	for id, i := range idx {
		out, err := ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{id}})
		if err != nil {
			if isInstanceNotFound(err) {
				resources[i].State = "deleted"
				continue
			}
			return fmt.Errorf("describe instance state %s: %w", id, err)
		}
		for _, res := range out.Reservations {
			for _, inst := range res.Instances {
				resources[i].State = string(inst.State.Name)
			}
		}
	}
	return nil
}

// enrichVolumeState fills the State field for any EBS volume resources.
func (c *Client) enrichVolumeState(ctx context.Context, cfg aws.Config, resources []ManagedResource) error {
	var ids []string
	idx := map[string]int{}
	for i, r := range resources {
		if r.ResourceType == "volume" && r.ID != "" {
			ids = append(ids, r.ID)
			idx[r.ID] = i
		}
	}
	if len(ids) == 0 {
		return nil
	}

	ec2Client := ec2.NewFromConfig(cfg)
	out, err := ec2Client.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: ids})
	if err != nil {
		// As with instances, one already-deleted volume 400s the whole batch. Fall
		// back to per-id so surviving volumes keep their real state — otherwise
		// every volume's State stays blank and IsLikelyOrphan mis-flags them all.
		if isVolumeNotFound(err) {
			return c.enrichVolumeStatePerID(ctx, ec2Client, resources, idx)
		}
		return fmt.Errorf("describe volume state: %w", err)
	}
	for _, v := range out.Volumes {
		if i, ok := idx[aws.ToString(v.VolumeId)]; ok {
			resources[i].State = string(v.State)
		}
	}
	return nil
}

// describeVolumesAPI is the slice of EC2 the per-id volume fallback needs.
type describeVolumesAPI interface {
	DescribeVolumes(ctx context.Context, in *ec2.DescribeVolumesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error)
}

// enrichVolumeStatePerID is the per-id fallback for a NotFound batch (mirrors
// enrichInstanceStatePerID): live volumes get their real state, genuinely gone
// ones are marked "deleted" rather than left blank.
func (c *Client) enrichVolumeStatePerID(ctx context.Context, ec2Client describeVolumesAPI, resources []ManagedResource, idx map[string]int) error {
	for id, i := range idx {
		out, err := ec2Client.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{id}})
		if err != nil {
			if isVolumeNotFound(err) {
				resources[i].State = "deleted"
				continue
			}
			return fmt.Errorf("describe volume state %s: %w", id, err)
		}
		for _, v := range out.Volumes {
			resources[i].State = string(v.State)
		}
	}
	return nil
}

// parseARN extracts (service, resourceType, id) from an AWS ARN, best-effort.
// arn:partition:service:region:account:resourceType/id  — or  …:resourceType:id
func parseARN(arn string) (service, resourceType, id string) {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 {
		return "", "", ""
	}
	service = parts[2]
	tail := parts[5]
	// An S3 bucket ARN is just the name (arn:aws:s3:::spawn-staging-…), which
	// used to come back as a resource TYPE named after the bucket and no id.
	if service == "s3" && !strings.Contains(tail, "/") {
		return service, "bucket", tail
	}
	// tail is "type/id", "type/id/sub", or "type:id".
	sep := strings.IndexAny(tail, "/:")
	if sep < 0 {
		return service, tail, ""
	}
	resourceType = tail[:sep]
	id = tail[sep+1:]
	return service, resourceType, id
}

// IsLikelyOrphan reports whether a managed resource looks abandoned.
// hasRunningInstance is whether any spawn-managed instance is running/pending in
// the same region: shared infra (security group, key pair, IAM role/profile) is
// only an orphan once nothing is running. EBS volumes in 'available' state are
// orphans regardless (nothing is attached to them), unless kept (IsKeptByTag).
// A resource another spawn command removes (ComponentRemoverOf) is never an
// orphan.
func IsLikelyOrphan(r ManagedResource, hasRunningInstance bool) bool {
	switch {
	case IsKeptByTag(r):
		return false // kept on purpose; never an orphan (spawn#1686)
	case isComponentRemoved(r):
		// "Nothing is running" is all the IAM case below can see, and it
		// says nothing of these: the reaper runs while nothing else does,
		// and the portal's onboard role serves no instance. Their own
		// command removes them (spawn#1821).
		return false
	case isOtherTools(r):
		return false // another tool's, not spawn's (spawn#1800, spawn#1658)
	case r.ResourceType == "address":
		// scanAddresses only ever emits billable-leak EIPs (unassociated, or
		// attached to a non-running instance discovery found), so any address
		// that made it this far is a leak worth surfacing, whoever's it is.
		// spawn releases only its own (IsOrphanedSpawnAddress); any other
		// it reports and never releases (#262).
		return true
	case !OwnedBySpawn(r):
		// Found by the legacy spawn:managed tag alone, which is no claim of
		// spawn's (spawn#1658): not spawn's orphan to report or remove.
		return false
	case r.ResourceType == "instance":
		return false // instances aren't orphans; they're the thing infra serves
	case r.ResourceType == "volume":
		// Only a genuinely detached ('available') volume is an orphan. A blank or
		// 'deleted' state means the volume is gone or its state couldn't be
		// resolved — NOT an orphan (nothing to clean, and treating unknown as
		// orphan is what made 'orphans' report already-deleted volumes, #262).
		return r.State == "available"
	case r.ResourceType == "security-group", r.ResourceType == "key-pair":
		return !hasRunningInstance
	case r.ResourceType == "placement-group":
		// Per-GROUP, not per-region: unlike the shared security group and key
		// pair, an MPI cohort creates one placement group per AZ it tries, so a
		// cohort running in one AZ leaves the groups for the AZs it abandoned
		// genuinely empty while instances are still running. Keying on
		// hasRunningInstance would hide exactly the leak this exists to find.
		// scanPlacementGroups asks EC2 which groups have members.
		return r.State == "empty"
	case r.Service == "iam" && isSharedSporedIdentity(r.ID):
		// Never an orphan. See isSharedSporedIdentity.
		return false
	case r.Service == "iam":
		return !hasRunningInstance
	default:
		// Tables/log groups are long-lived control-plane state, not per-run
		// orphans — don't flag them here.
		return false
	}
}

// DeletionOrder sorts resources so dependents are removed before their
// dependencies: instances → security groups / key pairs → IAM → tables/logs.
func DeletionOrder(resources []ManagedResource) []ManagedResource {
	rank := func(r ManagedResource) int {
		switch {
		case r.ResourceType == "instance":
			return 0
		case r.ResourceType == "security-group":
			return 1
		case r.ResourceType == "placement-group":
			// Same rank as the security group: both become deletable once the
			// instances are gone and neither depends on the other.
			return 1
		case r.ResourceType == "key-pair":
			return 2
		case r.ResourceType == "volume":
			return 3
		case r.Service == "iam" && r.ResourceType == "instance-profile":
			return 4
		case r.Service == "iam" && r.ResourceType == "role":
			return 5
		case r.Service == "logs":
			return 6
		case r.Service == "dynamodb":
			return 7
		default:
			return 8
		}
	}
	out := make([]ManagedResource, len(resources))
	copy(out, resources)
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i]) < rank(out[j]) })
	return out
}

// removalKind is which of RemoveResource's removers handles a resource, or
// removalNone when it has none. RemoveResource dispatches on it and CanRemove
// reports it, so what `spawn cleanup` counts and offers as removable is what
// RemoveResource can remove (spawn#1821).
type removalKind int

const (
	removalNone removalKind = iota
	removalInstance
	removalSecurityGroup
	removalPlacementGroup
	removalKeyPair
	removalVolume
	removalAddress
	removalInstanceProfile
	removalRole
	removalLogGroup
	removalTable
)

// removalKindOf is r's removalKind.
func removalKindOf(r ManagedResource) removalKind {
	switch {
	case r.ResourceType == "instance":
		return removalInstance
	case r.ResourceType == "security-group":
		return removalSecurityGroup
	case r.ResourceType == "placement-group":
		return removalPlacementGroup
	case r.ResourceType == "key-pair":
		return removalKeyPair
	case r.ResourceType == "volume":
		return removalVolume
	case r.ResourceType == "address":
		return removalAddress
	case r.Service == "iam" && r.ResourceType == "instance-profile":
		return removalInstanceProfile
	case r.Service == "iam" && r.ResourceType == "role":
		return removalRole
	case r.Service == "logs":
		return removalLogGroup
	case r.Service == "dynamodb":
		return removalTable
	}
	return removalNone
}

// CanRemove reports whether RemoveResource has a remover for r's kind: an
// EC2 instance, security group, placement group, key pair, volume or
// address, an IAM instance profile or role, a CloudWatch Logs log group, or
// a DynamoDB table. Anything else discovery finds (a managed policy, a
// Lambda function, an EventBridge rule, an AMI, a snapshot, a bucket, ...)
// RemoveResource cannot remove, so `spawn cleanup` reports it and never
// counts it as removable (spawn#1821). It says only that a remover exists,
// not that r may be removed: RemoveResource's refusals come first.
func CanRemove(r ManagedResource) bool {
	return removalKindOf(r) != removalNone
}

// cannotRemoveError is RemoveResource's answer for a resource CanRemove
// rejects.
func cannotRemoveError(r ManagedResource) error {
	return fmt.Errorf("cleanup does not remove %s %s %q", r.Service, r.ResourceType, r.ID)
}

// ComponentRemover is a spawn component whose resources a spawn command
// other than cleanup removes. They are spawn's (spore-host:managed-by=spawn),
// but cleanup reports them, RemoveResource refuses them and they are never
// orphans (spawn#1821).
//
// This is not IsKeptByTag. That one keeps what no teardown removes
// (spore-host:permanent=true, spore-host:role=service); these have a
// remover, and it is not cleanup.
type ComponentRemover struct {
	// Component is the spore-host:component (or legacy spawn:component)
	// value that marks the resources.
	Component string
	// What the resources are, for a person.
	What string
	// Command is the spawn command that removes them, and Note, when set,
	// how it does.
	Command, Note string
}

// Removal says what removes the resource: "'<Command>' removes it", and
// Note.
func (c ComponentRemover) Removal() string {
	s := "'" + c.Command + "' removes it"
	if c.Note != "" {
		s += " " + c.Note
	}
	return s
}

// componentRemovers are the components ComponentRemoverOf knows.
//
//   - The self-hosted TTL reaper: everything `spawn reaper deploy` creates
//     (pkg/reaperdeploy), its function, EventBridge rules, log group, role,
//     the spawn-reaper-teardown-invoke role, artifact bucket and the
//     self-removal's schedule group. `spawn reaper teardown`, or the reaper's
//     own self-removal, removes them together and in order; removing some
//     of them leaves the reaper half removed (a log group deleted under a
//     running reaper comes back untagged). The operated reaper in
//     spore.host's infra account carries the same component and
//     spore-host:role=service, so IsKeptByTag keeps it first.
//   - The spore-portal-onboard role `spawn onboard` creates: the portal's
//     access to the account and the record that the account consented to
//     it, removed only when asked, by `spawn setup-account --remove
//     --offboard`.
var componentRemovers = []ComponentRemover{
	{Component: sporetags.ReaperComponent,
		What:    "part of the self-hosted TTL reaper `spawn reaper deploy` made",
		Command: "spawn reaper teardown", Note: "with the rest of the reaper, in order"},
	{Component: sporetags.PortalOnboardComponent,
		What:    "the spore.host portal's access to this account, which `spawn onboard` made",
		Command: "spawn setup-account --remove --offboard"},
}

// ComponentRemoverOf reports the ComponentRemover of r's component: the
// entry whose Component r's spore-host:component, or else its legacy
// spawn:component, names.
func ComponentRemoverOf(r ManagedResource) (ComponentRemover, bool) {
	for _, k := range []string{libtags.Component, sporetags.LegacyComponentKey} {
		v := r.Tags[k]
		if v == "" {
			continue
		}
		for _, c := range componentRemovers {
			if c.Component == v {
				return c, true
			}
		}
	}
	return ComponentRemover{}, false
}

// isComponentRemoved is ComponentRemoverOf's verdict alone.
func isComponentRemoved(r ManagedResource) bool {
	_, ok := ComponentRemoverOf(r)
	return ok
}

// componentTagKey is the key of the tag that names component on r:
// spore-host:component, else spawn:component.
func componentTagKey(r ManagedResource, component string) string {
	if r.Tags[libtags.Component] == component {
		return libtags.Component
	}
	return sporetags.LegacyComponentKey
}

// RemoveResource deletes one discovered resource. It is best-effort and
// idempotent: an already-deleted resource is treated as success. It refuses to
// remove a running/pending EC2 instance — cleanup never terminates live compute
// (#259); callers must stop/terminate those explicitly. It refuses, before any
// call, a resource that is not spawn's: one whose spore-host:managed-by names
// another tool (spawn#1800), and one not tagged spore-host:managed-by=spawn at
// all, such as an older spawn's tagged spawn:managed=true alone (spawn#1658).
// It then refuses, also before any call, a resource another spawn command
// removes (ComponentRemoverOf: the self-hosted reaper's, `spawn onboard`'s
// role), and any resource it has no remover for (CanRemove), spawn#1821.
func (c *Client) RemoveResource(ctx context.Context, r ManagedResource) error {
	cfg := c.regionalConfig(r.Region)

	if r.IsRunningInstance() {
		return fmt.Errorf("refusing to remove running instance %s — stop or terminate it first", r.ID)
	}
	if r.ResourceType == "address" && !IsOrphanedSpawnAddress(r) {
		// Any Elastic IP but an orphaned one spawn allocated is not spawn's
		// to release here. cleanup reports it (via orphans) but must not
		// destroy it: releasing an EIP is irreversible (#262).
		return fmt.Errorf("refusing to release Elastic IP %s (%s) — spawn does not own it; "+
			"release it yourself with 'aws ec2 release-address --allocation-id %s' if unneeded", r.ID, r.PublicIP, r.ID)
	}
	if tool, ok := OtherTool(r); ok {
		// Found by spawn's legacy spawn:managed tag, which spawn's library
		// stamped on what it created for another tool (spawn#1800). That
		// tool's spore-host:managed-by is the owner.
		return fmt.Errorf("refusing to remove %s %s: it is tagged %s=%s, so it is %s's, not spawn's (spawn#1800)",
			r.ResourceType, r.ID, libtags.ManagedBy, tool, tool)
	}
	if !OwnedBySpawn(r) {
		return fmt.Errorf("refusing to remove %s %s: it is not tagged %s=%s, the only tag that makes a resource spawn's; "+
			"spawn:managed=true alone is no claim of spawn's (spawn#1658). Review it in 'spawn footprint', and "+
			"tag it there with 'spawn footprint --adopt' if it is spawn's",
			r.ResourceType, r.ID, libtags.ManagedBy, libtags.ToolSpawn)
	}
	if rm, ok := ComponentRemoverOf(r); ok {
		return fmt.Errorf("refusing to remove %s %s %s: it is tagged %s=%s, %s; %s (spawn#1821)",
			r.Service, r.ResourceType, r.ID, componentTagKey(r, rm.Component), rm.Component, rm.What, rm.Removal())
	}

	switch removalKindOf(r) {
	case removalInstance:
		// stopped/stopping instances: terminate. Tolerate NotFound like every
		// other branch here — an instance already gone (e.g. tag-mapping
		// residue that slipped past the removable/alreadyGone split) is a
		// satisfied request, not a failure (spawn#516).
		return ignoreNotFound(c.Terminate(ctx, cfg.Region, r.ID), "InvalidInstanceID.NotFound")

	case removalSecurityGroup:
		ec2c := ec2.NewFromConfig(cfg)
		_, err := ec2c.DeleteSecurityGroup(ctx, &ec2.DeleteSecurityGroupInput{GroupId: aws.String(r.ID)})
		return ignoreNotFound(err, "InvalidGroup.NotFound")

	case removalPlacementGroup:
		// r.ID is the group NAME — a placement group has no id. The retrying
		// delete is used here too: cleanup commonly follows a terminate, and
		// TerminateInstances is asynchronous, so the same race applies (#685).
		return ignoreNotFound(
			c.DeletePlacementGroupWithRetry(ctx, r.ID, cfg.Region),
			"InvalidPlacementGroup.Unknown")

	case removalKeyPair:
		ec2c := ec2.NewFromConfig(cfg)
		// r.ID is the key-pair id (key-xxxx); delete by id.
		_, err := ec2c.DeleteKeyPair(ctx, &ec2.DeleteKeyPairInput{KeyPairId: aws.String(r.ID)})
		return ignoreNotFound(err, "InvalidKeyPair.NotFound")

	case removalVolume:
		ec2c := ec2.NewFromConfig(cfg)
		_, err := ec2c.DeleteVolume(ctx, &ec2.DeleteVolumeInput{VolumeId: aws.String(r.ID)})
		return ignoreNotFound(err, "InvalidVolume.NotFound")

	case removalAddress:
		// The Elastic IP a multi-interface EFA launch allocated (#661), left
		// behind by an instance that ended without `spawn terminate`
		// (IsOrphanedSpawnAddress, checked above). Ours, and billing while
		// attached to nothing.
		ec2c := ec2.NewFromConfig(cfg)
		_, err := ec2c.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{AllocationId: aws.String(r.ID)})
		return ignoreNotFound(err, "InvalidAllocationID.NotFound")

	case removalInstanceProfile:
		return c.deleteInstanceProfile(ctx, cfg, r.ID)

	case removalRole:
		return c.deleteRole(ctx, cfg, r.ID)

	case removalLogGroup:
		// r.ID for a log-group ARN tail is "log-group:<name>[:*]"; normalize.
		name := strings.TrimSuffix(strings.TrimPrefix(r.ID, "log-group:"), ":*")
		logc := cwl.NewFromConfig(cfg)
		_, err := logc.DeleteLogGroup(ctx, &cwl.DeleteLogGroupInput{LogGroupName: aws.String(name)})
		return ignoreNotFound(err, "ResourceNotFoundException")

	case removalTable:
		ddb := dynamodb.NewFromConfig(cfg)
		_, err := ddb.DeleteTable(ctx, &dynamodb.DeleteTableInput{TableName: aws.String(r.ID)})
		return ignoreNotFound(err, "ResourceNotFoundException")

	default:
		// removalNone: CanRemove(r) is false.
		return cannotRemoveError(r)
	}
}

// deleteRole detaches managed policies, deletes inline policies, removes the
// role from any instance profiles, then deletes the role.
func (c *Client) deleteRole(ctx context.Context, cfg aws.Config, roleName string) error {
	iamc := iam.NewFromConfig(cfg)

	// Inline policies
	if lp, err := iamc.ListRolePolicies(ctx, &iam.ListRolePoliciesInput{RoleName: aws.String(roleName)}); err == nil {
		for _, p := range lp.PolicyNames {
			_, _ = iamc.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: aws.String(roleName), PolicyName: aws.String(p)})
		}
	}
	// Attached managed policies
	if ap, err := iamc.ListAttachedRolePolicies(ctx, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String(roleName)}); err == nil {
		for _, p := range ap.AttachedPolicies {
			_, err := iamc.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: aws.String(roleName), PolicyArn: p.PolicyArn})
			// A spored managed policy (#1573) is spawn's: delete it once this
			// was the last role with it attached. IAM refuses while another
			// role has it (DeleteConflict), which deleteSporedManagedPolicy
			// counts as keeping it, and `spawn cleanup --instance-roles`
			// sweeps any it misses.
			if err == nil && isSporedManagedPolicyARN(aws.ToString(p.PolicyArn)) {
				_ = deleteSporedManagedPolicy(ctx, iamc, aws.ToString(p.PolicyArn))
			}
		}
	}
	// Remove from instance profiles
	if ipl, err := iamc.ListInstanceProfilesForRole(ctx, &iam.ListInstanceProfilesForRoleInput{RoleName: aws.String(roleName)}); err == nil {
		for _, ip := range ipl.InstanceProfiles {
			_, _ = iamc.RemoveRoleFromInstanceProfile(ctx, &iam.RemoveRoleFromInstanceProfileInput{
				InstanceProfileName: ip.InstanceProfileName, RoleName: aws.String(roleName),
			})
		}
	}
	_, err := iamc.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String(roleName)})
	return ignoreNotFound(err, "NoSuchEntity")
}

// deleteInstanceProfile removes any roles from the profile, then deletes it.
func (c *Client) deleteInstanceProfile(ctx context.Context, cfg aws.Config, profileName string) error {
	iamc := iam.NewFromConfig(cfg)
	if got, err := iamc.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: aws.String(profileName)}); err == nil {
		for _, role := range got.InstanceProfile.Roles {
			_, _ = iamc.RemoveRoleFromInstanceProfile(ctx, &iam.RemoveRoleFromInstanceProfileInput{
				InstanceProfileName: aws.String(profileName), RoleName: role.RoleName,
			})
		}
	}
	_, err := iamc.DeleteInstanceProfile(ctx, &iam.DeleteInstanceProfileInput{InstanceProfileName: aws.String(profileName)})
	return ignoreNotFound(err, "NoSuchEntity")
}

// ignoreNotFound treats an already-deleted resource as success.
func ignoreNotFound(err error, notFoundCode string) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), notFoundCode) {
		return nil
	}
	return err
}

// isSharedSporedIdentity reports whether an IAM resource is the shared,
// long-lived spored role or instance profile rather than a per-run one.
//
// These are created ONCE and reused by every launch, so "nothing is running
// right now" says nothing about whether they are wanted — which is the only
// signal IsLikelyOrphan has for IAM. Classifying them as orphans means a
// `spawn cleanup --yes` in an idle account deletes spawn's own shared identity.
//
// This was latent until spawn#708. The --mine scope filtered on spawn:iam-user,
// a tag these never carry, so they were invisible to cleanup by default and the
// over-eager classification never fired. Fixing the scope unmasked it: the same
// change that made 27 real orphans visible also made these two deletable, and a
// dry run offered both. One bug hid the other.
//
// Matching by name rather than by tag because that is what identifies them —
// pkg/aws/iam.go creates exactly these two fixed names, and a per-run role is
// spawn-instance-<hash>.
//
// Ignoring case (spawn#1772): this keeps a resource, so ignoring case keeps
// more, never deletes more. IAM does not distinguish names by case, so a role
// stored as "Spored-Instance-Role" is the role GetRole returns for
// spored-instance-role, and SetupSporedIAMRole adopts it as the shared one. A
// spawn before #1763 could create one under that spelling, tagged
// spawn:managed=true (`--iam-role Spored-Instance-Role` in an account with no
// spored role yet). cleanup selects by that tag, not by name, so an exact
// match here would let `spawn cleanup --yes` delete the shared identity.
func isSharedSporedIdentity(id string) bool {
	return strings.EqualFold(id, SporedRoleName) || strings.EqualFold(id, SporedInstanceProfileName)
}

// IsKeptByTag reports whether a resource is tagged to be kept:
// spore-host:permanent=true (a `spawn snapshot mount --keep` volume, spawn#1686,
// or anything its owner marked so), or spore-host:role=service (spore.host's own
// service). The footprint classes both permanent, so no teardown deletes them,
// and `spawn cleanup` and `spawn orphans` must keep them too.
func IsKeptByTag(r ManagedResource) bool {
	return libtags.IsPermanent(r.Tags) || libtags.IsService(r.Tags)
}

// OtherTool reports the tool that owns r when r's spore-host:managed-by
// names a tool other than spawn (sporetags.OtherOwner), whatever r is.
// spawn's library writes spawn:managed=true on every instance it launches,
// for any tool, and the launch's Elastic IP copies the instance's tags, so
// discovery finds those by it; and it stamped spawn:managed=true on IAM it
// created for other tools before spawn#1800 (OtherToolsIAM). Such a
// resource is neither an orphan nor removable here, and its tags are left
// as they are.
func OtherTool(r ManagedResource) (libtags.Tool, bool) {
	return sporetags.OtherOwner(r.Tags)
}

// isOtherTools is OtherTool's verdict alone.
func isOtherTools(r ManagedResource) bool {
	_, ok := OtherTool(r)
	return ok
}

// OtherToolsIAM reports the tool that owns r when r is an IAM resource
// whose spore-host:managed-by names a tool other than spawn
// (sporetags.OtherOwner). spawn's library stamped spawn:managed=true and
// spawn:created-by=spawn on the IAM roles and instance profiles it created
// for other tools before spawn#1800 (calque's real-run role and profile,
// lagotto's before v0.73), and the discovery finds them by that tag. Where
// another tool's spore-host:managed-by is present, spawn ignores its legacy
// tags: such a resource is neither an orphan nor removable here, and its
// tags are left as they are.
func OtherToolsIAM(r ManagedResource) (libtags.Tool, bool) {
	if r.Service != "iam" {
		return "", false
	}
	return sporetags.OtherOwner(r.Tags)
}

// isOtherToolsIAM is OtherToolsIAM's verdict alone.
func isOtherToolsIAM(r ManagedResource) bool {
	_, ok := OtherToolsIAM(r)
	return ok
}

// IsSharedSporedIdentity reports whether a resource is spawn's shared, reused
// IAM identity, which cleanup must never remove. Exported for the cmd layer;
// see isSharedSporedIdentity for why these are not orphans.
func IsSharedSporedIdentity(r ManagedResource) bool {
	return r.Service == "iam" && isSharedSporedIdentity(r.ID)
}

// supersededByDedicatedScan reports whether a Resource Groups Tagging API row
// should be dropped because a dedicated scan covers that type better.
//
// Only placement groups, and only because RGT keys them by GROUP ID while
// everything that matters needs the NAME. See the call site for the full story
// (#713) — in short, keeping both rows double-reported every group and produced
// one that could not be deleted.
func supersededByDedicatedScan(service, resourceType string) bool {
	return service == "ec2" && resourceType == "placement-group"
}

// DeleteInstanceProfileAndRole deletes the instance profile named name and the
// role of the same name (the pairing CreateOrGetInstanceProfile creates):
// inline policies, managed attachments and profile membership first, then the
// role. Already-deleted pieces count as success, so it is safe to repeat.
//
// The caller must know nothing still uses the role: an instance whose profile
// loses its role loses its credentials, and spored then cannot terminate it.
func (c *Client) DeleteInstanceProfileAndRole(ctx context.Context, name string) error {
	if err := c.deleteInstanceProfile(ctx, c.cfg, name); err != nil {
		return fmt.Errorf("delete instance profile %s: %w", name, err)
	}
	if err := c.deleteRole(ctx, c.cfg, name); err != nil {
		return fmt.Errorf("delete role %s: %w", name, err)
	}
	return nil
}

// LiveInstancesWithTag returns the spawn-managed instances in region carrying
// tag key=value that are pending, running, stopping or stopped, i.e. that may
// still need their instance profile. Unlike ListInstances it returns the
// describe error instead of skipping the region, because callers use an empty
// result to decide that something is safe to delete.
func (c *Client) LiveInstancesWithTag(ctx context.Context, region, key, value string) ([]InstanceInfo, error) {
	all, err := c.listInstancesInRegion(ctx, region, "")
	if err != nil {
		return nil, err
	}
	var out []InstanceInfo
	for _, in := range all {
		if in.Tags[key] == value {
			out = append(out, in)
		}
	}
	return out, nil
}
