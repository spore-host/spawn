// Package footprintspawn is spawn's half of the shared footprint schema
// (github.com/spore-host/libs/footprint, spawn#1653, part of the
// leave-no-trace epic spore-host/spore-host#752): the resource types spawn
// reports, the name patterns its teardown may delete, and the rules that give
// every resource in `spawn footprint -o json` its ownership and class.
//
// It is pure (no AWS calls), so the rules are tested on their own and every
// caller (the footprint scan in pkg/aws, the deleter in pkg/teardown, and the
// idle teardown to come, spawn#1654) applies the same ones.
//
// # Ownership
//
// Only the tag says a resource is spawn's (spawn#1658, phase 5 of
// spore-host/spore-host#752). No name does, and neither do spawn's legacy
// tags spawn:managed and spawn:created-by:
//
//   - tagged: spore-host:managed-by=spawn, not spore-host:role=service, and a
//     name that is not another tool's.
//   - foreign: everything else listed, never deleted: spore-host:managed-by
//     naming another tool; a name of another tool's (calque-*, lagotto-*,
//     truffle-*), which wins over a spawn tag, so a calque-named resource is
//     calque's whatever it carries; spore.host's own service
//     (spore-host:role=service), whatever else it carries; and a resource
//     only spawn's name or the old spawn:managed tag matched (made by a spawn
//     from before spawn#1652 tagged everything, or by anyone else). spawn no
//     longer reports legacy-name.
//
// A name-only or spawn:managed-only match is still listed, as foreign: it
// holds a name or a tag spawn uses, and while it stays, a plan keeps what it
// depends on (the guard refuses it, and footprint.Execute then skips
// everything it depends on). Its class is unchanged, so a user's AMI,
// snapshot, key pair or results bucket is still shown as user-data. `spawn
// footprint --adopt` (pkg/footprintadopt) tags one a person has reviewed.
//
// A resource of spore.host's own service that makes no claim of spawn's
// (ServiceOnly: spore-host:role=service without spore-host:managed-by=spawn)
// is not spawn's at all: the footprint (pkg/aws) leaves it out of the report,
// unless it depends on a row that is listed, which then keeps it as foreign.
//
// # Class
//
// In this order, the first that applies:
//
//   - permanent: what `spawn setup-account` provisions, the two pieces of
//     account setup spore.host keeps while an account is set up (the
//     spore-host/spawn-instance-boundary policy and the
//     spore-host/spawn-user-lifecycle policy, both removed only by
//     `spawn setup-account --remove`), anything tagged
//     spore-host:permanent=true or spore-host:role=service, and everything in
//     spore.host's infra account (InfraAccountID), whose service shares
//     spawn's tags with workload litter (spore-host/spore-host#750), and
//     anything a CloudFormation stack made (Facts.Stack, spawn#1689) that
//     holds no user data (that stays user-data, with its reason): the stack
//     owns it, and deleting it from under the stack breaks the stack's
//     update and deletion, so teardown leaves it to the stack. Planners run
//     per scope (a region, or global for IAM), so a regional stack's
//     dependency on its global role would not reach the role's plan; the
//     class does. Not what a failed stack made, nor what its stack could
//     not delete, nor what a deleted stack left: those are litter, with
//     Facts.Litter's reason, and released from their stack
//     (Resource.StackReleased), so teardown can remove them, unless another
//     listed stack, live, holds them. And what a stack in a region the
//     footprint does not scan, or in another account, made
//     (Facts.OutOfScope): that footprint cannot judge it, so no plan from it
//     deletes it;
//   - user-data: what holds the user's data or is the user's (a results
//     bucket that is not provably empty, any other bucket, AMIs, snapshots,
//     a workstation key pair, an Elastic IP spawn did not allocate);
//   - active: in use now (an instance pending through stopped, an instance
//     profile on a live instance, a security group on a network interface, a
//     pool queue with workers, an FSx filesystem a live instance references,
//     a policy attached to, or the boundary of, anything but the roles the
//     footprint lists with it, a stack mid-operation, an enabled schedule);
//   - residue: spawn's own machinery, removable once spawn is idle (a deployed
//     stack, the shared spored role and profile, and the self-hosted reaper's
//     artifact bucket when its name is exactly `spawn reaper deploy`'s default
//     for its account and region, ReaperArtifactBucketName: it holds only the
//     reaper's code, so it is not user data, spawn#1811; one named with
//     --bucket stays user-data, as any other bucket);
//   - litter: anything else (Facts.Litter says why, when there is a why).
//
// # Deletable
//
// Deletable: footprint.Deletable with Patterns (tagged, managed-by=spawn, not
// service, not permanent, not user data, owned by no CloudFormation stack
// that still holds it, not active, and a name Patterns registers for its
// type). Since libs v0.59.0 footprint.Deletable itself refuses an active
// resource ("in use", libs#99), and footprint.Execute, which re-applies it,
// refuses one without reading it and skips everything it depends on
// (spawn#1720). So the deletable classes are litter and residue. Patterns
// lists only the types pkg/teardown has a deleter for (a test holds the two
// equal), so a type spawn only reports can never be planned for deletion.
//
// The stack rule (libs#100) reads only the aws:cloudformation tags. Facts.Stack
// is spawn's own, and covers what they miss: the types CloudFormation does
// not tag (an IAM role), found in a stack's resources. What a stack that is
// gone, or failed, left is released from the tag rule by the footprint
// (Resource.StackReleased, set by pkg/aws only where it read that stack, in
// the footprint's account, and no live stack it listed holds the resource),
// so that teardown can remove it.
package footprintspawn

import (
	"fmt"
	"strings"

	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/tags"
)

// Tool is the footprint's tool.
const Tool = tags.ToolSpawn

// InfraAccountID is spore.host's shared infra account (docs/infra-account.md;
// lambda/ttl-reaper's InfraAccountID, which a reaper test holds equal). Every
// resource there is classed permanent, and `spawn teardown` refuses to run
// there at all.
const InfraAccountID = "966362334030"

// The resource types spawn reports, as CloudFormation type names. EC2 AMIs
// and snapshots have none; they are given the obvious ones.
const (
	TypeInstance        = "AWS::EC2::Instance"
	TypeVolume          = "AWS::EC2::Volume"
	TypeSecurityGroup   = "AWS::EC2::SecurityGroup"
	TypeKeyPair         = "AWS::EC2::KeyPair"
	TypePlacementGroup  = "AWS::EC2::PlacementGroup"
	TypeEIP             = "AWS::EC2::EIP"
	TypeImage           = "AWS::EC2::Image"
	TypeSnapshot        = "AWS::EC2::Snapshot"
	TypeSpotRequest     = "AWS::EC2::SpotInstanceRequest"
	TypeRole            = "AWS::IAM::Role"
	TypeInstanceProfile = "AWS::IAM::InstanceProfile"
	TypeManagedPolicy   = "AWS::IAM::ManagedPolicy"
	TypeBucket          = "AWS::S3::Bucket"
	TypeQueue           = "AWS::SQS::Queue"
	TypeTopic           = "AWS::SNS::Topic"
	TypeStack           = "AWS::CloudFormation::Stack"
	TypeSchedule        = "AWS::Scheduler::Schedule"
	TypeFunction        = "AWS::Lambda::Function"
	TypeLogGroup        = "AWS::Logs::LogGroup"
	TypeTable           = "AWS::DynamoDB::Table"
	TypeEventBus        = "AWS::Events::EventBus"
	TypeRule            = "AWS::Events::Rule"
	TypeFileSystem      = "AWS::FSx::FileSystem"
)

// RegionGlobal is the Region of an account-wide resource (IAM).
const RegionGlobal = "global"

// UserLifecyclePolicyName is the name, at /spore-host/, of the policy
// `spawn setup-account` creates to grant spawn users the lifecycle-lease
// actions (spawn#1666). With the boundary it is permanent account setup,
// removed only by `spawn setup-account --remove`.
const UserLifecyclePolicyName = "spawn-user-lifecycle"

// IsUserLifecyclePolicy reports whether r is the account's user lifecycle
// policy, by ARN or by type and name, like footprint.IsBoundary. It is
// classed permanent by name as well as by its spore-host:permanent tag:
// `spawn setup-account` creates it untagged when tagging is refused.
func IsUserLifecyclePolicy(r footprint.Resource) bool {
	return strings.HasSuffix(r.ARN, ":policy/spore-host/"+UserLifecyclePolicyName) ||
		(r.Type == TypeManagedPolicy && r.Name == UserLifecyclePolicyName)
}

// ReaperArtifactBucketName is the artifact bucket `spawn reaper deploy`
// creates for a self-hosted reaper in account and region when no --bucket is
// given (pkg/reaperdeploy.DefaultBucketName returns it). It holds only the
// reaper's code, under ttl-reaper/.
func ReaperArtifactBucketName(account, region string) string {
	return fmt.Sprintf("spawn-reaper-artifacts-%s-%s", account, region)
}

// IsReaperArtifactBucket reports whether r is the self-hosted reaper's
// artifact bucket under its default name in account: a bucket whose name is
// exactly ReaperArtifactBucketName for account and the bucket's own region.
// A bucket named with --bucket, or with another account's or region's
// default, is not. Classify classes it residue (spawn#1811).
func IsReaperArtifactBucket(r footprint.Resource, account string) bool {
	return r.Type == TypeBucket && account != "" && r.Region != "" && r.Region != RegionGlobal &&
		r.Name == ReaperArtifactBucketName(account, r.Region)
}

// Patterns are the names spawn's teardown may delete, per type. Each is a
// whole-name match. Only the types pkg/teardown can delete appear; a pattern
// for anything else would let a plan name a resource no deleter handles.
//
// Several are deliberately broad (an instance or volume id, any key pair or
// placement group name): for those the name says nothing the tag does not,
// and what keeps a resource the user owns is its class (a workstation key is
// user-data) and the deleter's own refusal, both re-checked at the delete.
var Patterns = []footprint.NamePattern{
	footprint.MustPattern(TypeInstance, `i-[0-9a-f]{8,17}`),
	footprint.MustPattern(TypeVolume, `vol-[0-9a-f]{8,17}`),
	footprint.MustPattern(TypeSecurityGroup, `spawn-.+`),
	footprint.MustPattern(TypePlacementGroup, `.+`),
	footprint.MustPattern(TypeKeyPair, `.+`),
	footprint.MustPattern(TypeEIP, `eipalloc-[0-9a-f]{8,17}`),
	// Per-task and pool roles, and the shared spored identity.
	footprint.MustPattern(TypeRole, `spawn-instance-.+|spored-instance-role`),
	footprint.MustPattern(TypeInstanceProfile, `spawn-instance-.+|spored-instance-profile`),
	// The spored managed policies (pkg/instancerole.IsSporedPolicyName). The
	// boundary is at the same path and never matches: footprint.IsBoundary
	// refuses it before any pattern is read.
	footprint.MustPattern(TypeManagedPolicy, `(?:spored-policy|spored-baseline-policy|spored-nested-baseline-policy)-v[1-9][0-9]*`),
	// The per-account, per-region staging and results buckets
	// (pkg/bucketsweep), and nothing else.
	footprint.MustPattern(TypeBucket, `spawn-(?:staging|results)-[0-9]{12}-[a-z0-9-]+`),
	footprint.MustPattern(TypeQueue, `spawn-pool-.+`),
}

// HasSpawnName reports whether r has one of the names spawn registers for
// its type in account: a name Patterns matches (one spawn's teardown may
// delete), or the self-hosted reaper's artifact bucket under its default
// name (IsReaperArtifactBucket). `spawn footprint --adopt` adopts only a row
// with one (spawn#1658): a row the footprint found by a broader name prefix
// (spore-*, a fixed control-plane name) or by the legacy spawn:managed tag
// alone, with a name spawn never registered, is not adopted.
func HasSpawnName(r footprint.Resource, account string) bool {
	if IsReaperArtifactBucket(r, account) {
		return true
	}
	for _, p := range Patterns {
		if p.Matches(r) {
			return true
		}
	}
	return false
}

// DeletableTypes are the types Patterns registers, sorted as listed.
func DeletableTypes() []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range Patterns {
		if !seen[p.Type] {
			seen[p.Type] = true
			out = append(out, p.Type)
		}
	}
	return out
}

// foreignNamePrefixes are the other tools' name prefixes. A resource named
// with one is that tool's, whatever its tags.
var foreignNamePrefixes = []tags.Tool{tags.ToolCalque, tags.ToolLagotto, tags.ToolTruffle}

// ForeignByName reports the tool whose name a resource carries, when it is
// not spawn's: calque-*, lagotto-* or truffle-*, after a log group's
// /aws/lambda/ or /aws/imagebuilder/ prefix.
func ForeignByName(name string) (tags.Tool, bool) {
	l := strings.ToLower(name)
	l = strings.TrimPrefix(l, "/aws/lambda/")
	l = strings.TrimPrefix(l, "/aws/imagebuilder/")
	for _, t := range foreignNamePrefixes {
		if strings.HasPrefix(l, string(t)) {
			return t, true
		}
	}
	return "", false
}

// OwnershipOf is a resource's ownership from its name and tags (spawn#1658):
// tagged when it carries spore-host:managed-by=spawn, is not part of
// spore.host's own service (spore-host:role=service), and its name is not
// another tool's; foreign otherwise. It never returns legacy-name: a name
// alone, or spawn's legacy spawn:managed and spawn:created-by tags, make
// nothing spawn's.
func OwnershipOf(name string, t map[string]string) footprint.Ownership {
	if _, ok := ForeignByName(name); ok {
		return footprint.OwnershipForeign
	}
	if tags.IsManagedBy(t, Tool) && !tags.IsService(t) {
		return footprint.OwnershipTagged
	}
	return footprint.OwnershipForeign
}

// ServiceOnly reports whether t marks a resource of spore.host's own live
// service (spore-host:role=service) that makes no claim of spawn's: it is
// not tagged spore-host:managed-by=spawn. Such a resource is not spawn's, and
// the footprint does not list it (see the package documentation). One that
// also carries spawn's tag, a claim of two owners, is listed, as foreign.
func ServiceOnly(t map[string]string) bool {
	return tags.IsService(t) && !tags.IsManagedBy(t, Tool)
}

// Facts are what the scan found out about a resource beyond its tags, for
// Classify. Each non-empty string is the reason that class applies.
type Facts struct {
	// Account is the account the resource is in.
	Account string
	// UserData: it holds, or is, the user's (why).
	UserData string
	// InUse: it is in use now (why).
	InUse string
	// Residue: it is spawn's own machinery (what).
	Residue string
	// Stack: the CloudFormation stack that made it (its name), read from
	// the stack's resources or the aws:cloudformation:stack-id tag
	// (spawn#1689).
	Stack string
	// Litter: why it is litter, when that needs saying (a deleted stack's
	// orphan, a failed stack's leftover).
	Litter string
	// OutOfScope: why this footprint cannot judge it (a resource made by a
	// stack in a region it does not scan, or in another account), so no
	// plan of it deletes it.
	OutOfScope string
}

// Classify is a resource's class, and why, by the rules in the package
// documentation.
func Classify(r footprint.Resource, f Facts) (footprint.Class, string) {
	switch {
	case footprint.IsBoundary(r):
		return footprint.ClassPermanent, "the account's spawn-instance permissions boundary, which every teardown keeps"
	case IsUserLifecyclePolicy(r):
		return footprint.ClassPermanent, "the account's user lifecycle policy, which every teardown keeps; only `spawn setup-account --remove` removes it"
	case tags.IsService(r.Tags):
		return footprint.ClassPermanent, "spore.host's own service (" + tags.Role + "=" + tags.RoleService + ")"
	case tags.IsPermanent(r.Tags):
		return footprint.ClassPermanent, "tagged " + tags.Permanent + "=" + tags.PermanentTrue
	case f.Account == InfraAccountID:
		return footprint.ClassPermanent, "in spore.host's infra account, whose service shares spawn's tags"
	case IsReaperArtifactBucket(r, f.Account):
		// Before UserData: the scan calls every bucket but staging and
		// results "may hold the user's data", and this one holds only the
		// reaper's code (spawn#1811). No Pattern names it, so it is never
		// deletable; residue makes it adoptable (`spawn footprint --adopt`).
		return footprint.ClassResidue, "the self-hosted reaper's artifact bucket, by its default name (`spawn reaper deploy`): it holds the reaper's code, not user data"
	case f.UserData != "":
		// Before Stack: a stack-made results bucket keeps its user-data
		// reason (spawn#1689 review).
		return footprint.ClassUserData, f.UserData
	case f.Stack != "":
		return footprint.ClassPermanent, "made by the CloudFormation stack " + f.Stack + ", which owns it: teardown leaves it to the stack " +
			"(delete the stack instead)"
	case f.OutOfScope != "":
		return footprint.ClassPermanent, f.OutOfScope
	case f.InUse != "":
		return footprint.ClassActive, f.InUse
	case f.Residue != "":
		return footprint.ClassResidue, f.Residue
	}
	return footprint.ClassLitter, f.Litter
}

// Deletable is spawn's delete guard: footprint.Deletable with Patterns. It
// reports the first rule that refuses r. footprint.Execute re-applies the
// same guard where a plan is carried out, to the plan and again to what
// pkg/teardown's re-check reads from the account.
func Deletable(r footprint.Resource) (bool, string) {
	return footprint.Deletable(r, Tool, Patterns)
}

// Finish fills r's Ownership, Class, Deletable and Reason from its name, tags
// and f. Reason is Deletable's (empty when deletable), followed by why the
// class applies when there is a why.
func Finish(r *footprint.Resource, f Facts) {
	r.Ownership = OwnershipOf(r.Name, r.Tags)
	var why string
	r.Class, why = Classify(*r, f)
	r.Deletable, r.Reason = Deletable(*r)
	switch {
	case why == "":
	case r.Reason == "":
		r.Reason = string(r.Class) + ": " + why
	default:
		r.Reason += " (" + string(r.Class) + ": " + why + ")"
	}
}

// ClassReason is why r's class applies, as Finish recorded it in r.Reason:
// the text after "<class>: ", either the whole reason (a deletable row) or
// the parenthesised part after the delete guard's refusal. "" when Finish
// recorded no why (litter with nothing to say, say).
func ClassReason(r footprint.Resource) string {
	prefix := string(r.Class) + ": "
	if rest, ok := strings.CutPrefix(r.Reason, prefix); ok {
		return rest
	}
	if i := strings.LastIndex(r.Reason, " ("+prefix); i >= 0 && strings.HasSuffix(r.Reason, ")") {
		return r.Reason[i+len(" ("+prefix) : len(r.Reason)-1]
	}
	return ""
}
