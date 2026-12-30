package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spore-host/libs/i18n"
	libtags "github.com/spore-host/libs/tags"
	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/bucketsweep"
	spawnconfig "github.com/spore-host/spawn/pkg/config"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/keypairsweep"
	"github.com/spore-host/spawn/pkg/poolqueue"
	"github.com/spore-host/spawn/pkg/scheduler"
	"github.com/spore-host/spawn/pkg/schedulesweep"
)

var (
	cleanupRegion     string
	cleanupAllRegions bool
	cleanupForce      bool
	cleanupDryRun     bool
	cleanupYes        bool
	cleanupAll        bool
	cleanupElasticIPs bool
	cleanupInstRoles  bool
	cleanupBuckets    bool
	cleanupPoolQueues bool
	cleanupSchedules  bool
	cleanupSessionKey bool
)

var cleanupCmd = &cobra.Command{
	Use:   "cleanup",
	Short: "Remove spawn-managed AWS infrastructure (security groups, placement groups, key pairs, IAM, …)",
	Long: `Remove the shared AWS resources spawn created, in dependency order. Only
a resource tagged spore-host:managed-by=spawn is spawn's, and only those are
removed. Resources are found by that tag or by the legacy spawn:managed=true;
one carrying spawn:managed alone (made by a spawn before v0.168.0) is
reported and never removed: review it in 'spawn footprint', where
'spawn footprint --adopt' tags it spawn's. One whose spore-host:managed-by
names another tool (calque, lagotto) is that tool's, even if it carries
spawn:managed: cleanup reports it and never removes it. Running instances are
NEVER removed, and any running instance found by either tag, another tool's
included, stops cleanup — stop or terminate them first. A cluster placement
group that still has members is reported and skipped, since EC2 refuses to
delete one — re-run once those instances are gone. The self-hosted TTL
reaper's resources, which 'spawn reaper deploy' tags
spore-host:component=ttl-reaper, are reported and never removed:
'spawn reaper teardown' removes the reaper, all of it and in order. So is
the spore-portal-onboard role 'spawn onboard' creates: only
'spawn setup-account --remove --offboard' removes it. A resource of a kind
cleanup cannot remove (a managed policy, a Lambda function, an EventBridge
rule, an AMI, …) is reported too, and is not counted among what would be
removed.

Preview what would be removed with --dry-run; otherwise cleanup prompts for
confirmation (skip with --yes) and then deletes. By default it acts only on
resources you created; --all widens to every principal in the account.

--elastic-ips releases only the Elastic IPs spawn allocated for multi-interface
EFA launches, tagged spore-host:managed-by=spawn, whose instance is gone
(terminated, or no longer known to EC2) and that are attached to nothing.
Each one bills and counts toward the region's Elastic IP limit. This mode touches nothing else, so running instances do not
block it. spawn list and spawn status warn about these addresses and print the
command.

--session-keys deletes only the EC2 key pairs a nested-spawn head imported for
one session (tagged spawn:purpose=ssh-key-session): their private half lived on
the head, so they are useless once nothing uses them. A key pair goes only when
no instance in the region (pending through stopped) was launched with it and it
is at least an hour old, whoever imported it. A workstation key
(spawn:purpose=ssh-key, the one ~/.spawn/keys holds and every launch from that
machine reuses) is never touched by this mode. The TTL reaper applies the same
rule in its network-resource sweep (REAPER_NET_RESOURCES).

--buckets removes only spawn's own spawn-staging-<account>-<region> and
spawn-results-<account>-<region> buckets, and only once they have been empty
for 7 days. It never deletes an object: a bucket holding anything at all
(objects, old versions, delete markers, an unfinished multipart upload) is
kept. S3 records no "empty since", so the first run that finds a bucket empty
tags it spawn:empty-since and a later run deletes it once that tag is 7 days
old; a run that finds it in use removes the tag, and so does a launch that
uses it. A results bucket with lifecycle rules (spawn results lifecycle
--apply) is kept, since a re-created one would not get them back. The
staging bucket is never listed (no spawn role may list it): S3 itself refuses
to delete it if it holds anything. spawn
re-creates either bucket the next time it needs it. Every call names your
account as the expected bucket owner. --dry-run writes nothing, not even the
tag. The TTL reaper can do the same on its own schedule (REAPER_EMPTY_BUCKETS).

--instance-roles deletes only the per-task spawn-instance-<hash> IAM roles and
instance profiles that 'spawn task run' and --iam-policy launches create, one
per distinct set of permissions, and the per-pool spawn-instance-pool-<hash>
ones 'spawn pool create' makes (and spawn-pool-worker-<hash>, their name
before v0.147.0) when the pool was never drained; a pool role also needs its
spawn:pool-run-id tag to match its name. A role goes only when it and its profile are
tagged spawn:managed=true, neither's spore-host:managed-by names another tool,
no instance in any enabled region (pending through
stopped) has the profile attached, the role and profile are at least 24 hours
old, and the role is unused for 24 hours. A role an enabled schedule names
(its params' iam_role) is kept until the schedule is paused, cancelled or
runs out; the schedules are read from spawn's infra account (as 'spawn
schedule' does), and if they cannot be read no role is deleted. A role is
also kept while its profile's spawn:last-launch tag is under 24 hours old:
each launch that creates or reuses the profile writes it, and so do 'spawn
schedule create' and 'spawn schedule resume', on each spawn-instance-*
profile their params name, before they write the schedule's record. A
schedule created while a sweep runs, after it read the schedules, so keeps
its role. The shared spored-instance-role is never touched. IAM is
global, so this always checks every enabled region whatever --region says, and
covers every principal's roles. The TTL reaper applies the same rule
(REAPER_INSTANCE_ROLES). It also deletes spawn's spored managed policies
(/spore-host/spored-*-v<N>) that no role has attached and that are at least 24
hours old, and not tagged spore-host:permanent=true; the reaper detaches them
from the roles it deletes but does not delete them. The permissions boundary
at the same path (spore-host/spawn-instance-boundary), like the user lifecycle
policy (spore-host/spawn-user-lifecycle), is never deleted: both are permanent
account setup, and only 'spawn setup-account --remove' removes them.

--pool-queues deletes only the SQS queues of pools nobody drained
(spawn-pool-<run id>) and the task specs their submitters staged in the
results bucket (staging/pool-specs/<run id>/). A queue goes only when it is
tagged spawn:managed=true with a spawn:pool-run-id tag matching its name, no
instance in any enabled region (pending through stopped) holds the pool's
worker profile or tag, it holds no messages, and it is at least 24 hours old.
A run's specs go once its queue is gone, no instance is the pool's, and the
newest was staged 24 hours ago. Queues made before v0.147.0 are untagged and
kept; 'spawn pool drain --run-id <id>' deletes one. Queues are regional, so
--region / --all-regions choose where to look; the worker check always
covers every enabled region. The TTL reaper applies the same rule
(REAPER_POOL_QUEUES).

--schedule-params deletes only schedule params objects
(spawn-schedules-<region>/schedules/<id>/params.yaml) that no schedule record
names any more: a one-time schedule whose firing failed, or an --end-after
schedule that never fired past its end, leaves its params behind once its
record expires. An object goes only when no record in the spawn-schedules
table has its id or names it (the whole table is read; if it cannot be, nothing
is deleted), it is at least 30 days old (the record's TTL margin, so a schedule
being created now is safe), and it is tagged as a schedule's params
(Component=scheduler, a matching ScheduleID, an id of the form spawn gives a
schedule). A batch queue config, which shares the bucket and key layout, is
never deleted. The schedules are read from spawn's infra account (as 'spawn
schedule' does), in every region's bucket, whatever --region says. The TTL
reaper applies the same rule (REAPER_SCHEDULE_PARAMS).

A log of everything removed is written to ~/.spawn/cleanup-<timestamp>.log.`,
	RunE: runCleanup,
}

func init() {
	rootCmd.AddCommand(cleanupCmd)
	cleanupCmd.Flags().StringVar(&cleanupRegion, "region", "", "AWS region (default: current region from AWS config)")
	cleanupCmd.Flags().BoolVar(&cleanupAllRegions, "all-regions", false, "Clean up every enabled region")
	cleanupCmd.Flags().BoolVar(&cleanupDryRun, "dry-run", false, "Preview what would be removed without deleting anything")
	// --force was the old opt-in-to-delete flag; execute is now the default
	// (prompt-gated), so --force is a no-op kept only for back-compat (#315).
	cleanupCmd.Flags().BoolVar(&cleanupForce, "force", false, "Deprecated: execute is now the default; use --dry-run to preview")
	_ = cleanupCmd.Flags().MarkDeprecated("force", "cleanup now executes by default; use --dry-run to preview")
	cleanupCmd.Flags().BoolVarP(&cleanupYes, "yes", "y", false, "Skip the confirmation prompt")
	cleanupCmd.Flags().BoolVar(&cleanupAll, "all", false, "Include resources created by other principals (default: only yours)")
	cleanupCmd.Flags().BoolVar(&cleanupElasticIPs, "elastic-ips", false, "Release only orphaned spawn launch Elastic IPs (unassociated, instance gone); nothing else is touched")
	cleanupCmd.Flags().BoolVar(&cleanupInstRoles, "instance-roles", false, "Delete only unused per-task and per-pool spawn-instance-* (and pre-v0.147 spawn-pool-worker-*) IAM roles and instance profiles (no instance uses them, 24h old and unused); nothing else is touched")
	cleanupCmd.Flags().BoolVar(&cleanupPoolQueues, "pool-queues", false, "Delete only the SQS queues (and staged task specs) of pools nobody drained: spawn-tagged, empty, 24h old, no instance is the pool's; nothing else is touched")
	cleanupCmd.Flags().BoolVar(&cleanupSchedules, "schedule-params", false, "Delete only schedule params objects no schedule record names (30 days old, tagged as a schedule's params, never a queue config); nothing else is touched")
	cleanupCmd.Flags().BoolVar(&cleanupSessionKey, "session-keys", false, "Delete only the EC2 key pairs nested-spawn heads imported for one session (spawn:purpose=ssh-key-session) that no instance uses and that are an hour old; never a workstation key; nothing else is touched")
	cleanupCmd.Flags().BoolVar(&cleanupBuckets, "buckets", false, "Delete only spawn's own staging and results buckets that have been empty for "+bucketGraceDays()+"; no object is ever deleted and nothing else is touched")
}

func runCleanup(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	client, err := aws.NewClient(ctx)
	if err != nil {
		return err
	}
	if cleanupInstRoles {
		// IAM is global: a role is in use if an instance in ANY enabled
		// region has its profile, so the in-use check is never narrowed to
		// --region (instancerole.EnabledRegions, as the reaper does).
		iamc, ec2s, err := instancerole.NewClients(ctx, client.Config())
		if err != nil {
			return fmt.Errorf("list enabled regions (needed to check which roles instances use): %w", err)
		}
		// A schedule names a role it launches with at its next firing
		// (#1378). Schedules live in spawn's infra account, where `spawn
		// schedule create` writes them, so they are read with the same infra
		// config, through the source the TTL reaper uses.
		infraCfg, err := spawnconfig.LoadInfraAWSConfig(ctx, scheduler.TableRegion)
		if err != nil {
			return fmt.Errorf("no IAM role was deleted: the schedules that may name these roles could not be read "+
				"(they are in spawn's infra account; set SPAWN_INFRA_PROFILE to its profile, or to \"\" if it is this "+
				"account): %w", err)
		}
		sources := []instancerole.ReferenceSource{instancerole.NewScheduleSource(infraCfg)}
		return runCleanupInstanceRoles(ctx, cmd, iamc, instancerole.NewPolicyClient(client.Config()), ec2s, sources, time.Now())
	}

	if cleanupSchedules {
		// The params and the records naming them are in spawn's infra
		// account, where `spawn schedule create` writes them (#1398).
		infraCfg, err := spawnconfig.LoadInfraAWSConfig(ctx, scheduler.TableRegion)
		if err != nil {
			return fmt.Errorf("no schedule params were deleted: spawn's infra account could not be reached "+
				"(set SPAWN_INFRA_PROFILE to its profile, or to \"\" if it is this account): %w", err)
		}
		account, err := aws.NewClientFromConfig(infraCfg).GetAccountID(ctx)
		if err != nil {
			return fmt.Errorf("resolve spawn's infra account (the expected owner of the schedules buckets): %w", err)
		}
		return runCleanupScheduleParams(ctx, cmd, account, schedulesweep.NewClients(infraCfg), time.Now())
	}

	regions, err := resolveCleanupRegions(ctx, client, cleanupRegion, cleanupAllRegions)
	if err != nil {
		return err
	}
	onlyMine := !cleanupAll

	if n := countTrue(cleanupElasticIPs, cleanupBuckets, cleanupPoolQueues, cleanupSessionKey); n > 1 {
		return fmt.Errorf("--elastic-ips, --buckets, --pool-queues and --session-keys each select one kind of resource; run them separately")
	}
	if cleanupSessionKey {
		return runCleanupSessionKeys(ctx, cmd, regions, keypairsweep.ClientsFor(client.Config()), time.Now())
	}
	if cleanupPoolQueues {
		account, err := client.GetAccountID(ctx)
		if err != nil {
			return fmt.Errorf("resolve your account (the expected owner of the specs bucket): %w", err)
		}
		// A worker in any enabled region keeps its pool's queue, whatever
		// --region says (poolqueue.WorkersInUse, as the reaper does).
		clients, err := poolqueue.NewClients(ctx, client.Config())
		if err != nil {
			return fmt.Errorf("list enabled regions (needed to check which pools have workers): %w", err)
		}
		return runCleanupPoolQueues(ctx, cmd, account, regions, clients, time.Now())
	}
	if cleanupElasticIPs {
		return runCleanupElasticIPs(ctx, cmd, client, regions, onlyMine)
	}
	if cleanupBuckets {
		account, err := client.GetAccountID(ctx)
		if err != nil {
			return fmt.Errorf("resolve your account (the expected owner of every bucket): %w", err)
		}
		return runCleanupBuckets(ctx, cmd, account, regions, bucketsweep.ClientsFor(client.Config()), time.Now())
	}

	return runCleanupManaged(ctx, cmd, client, regions, onlyMine)
}

// cleanupManagedAPI is what plain `spawn cleanup` needs; *aws.Client is it.
type cleanupManagedAPI interface {
	DiscoverManagedResources(ctx context.Context, opts aws.DiscoverOptions) ([]aws.ManagedResource, int, error)
	RemoveResource(ctx context.Context, r aws.ManagedResource) error
}

// runCleanupManaged is plain `spawn cleanup`: it discovers spawn's resources
// in regions, reports each by splitCleanupResources' bucket, and removes the
// removable ones, in deletion order, once confirmed (or previews them with
// --dry-run).
func runCleanupManaged(ctx context.Context, cmd *cobra.Command, api cleanupManagedAPI, regions []string, onlyMine bool) error {
	errOut := cmd.ErrOrStderr()
	var found []aws.ManagedResource
	for _, region := range regions {
		rs, _, derr := api.DiscoverManagedResources(ctx, aws.DiscoverOptions{Region: region, OnlyMine: onlyMine})
		if derr != nil {
			fmt.Fprintf(errOut, "⚠️  %s: %v\n", region, derr)
			continue
		}
		found = append(found, rs...)
	}

	out := cmd.OutOrStdout()
	if len(found) == 0 {
		fmt.Fprintf(out, "Nothing to clean up in %s.\n", displayCleanupRegions(regions))
		return nil
	}

	running, addresses, alreadyGone, notYet, removable := splitCleanupResources(found)

	printResourceTable(cmd, found)

	if len(addresses) > 0 {
		fmt.Fprintf(errOut, "\nℹ️  %d Elastic IP(s) shown are user-owned — spawn never releases an EIP it did not allocate. If unneeded, release each yourself:\n", len(addresses))
		for _, a := range addresses {
			fmt.Fprintf(errOut, "    aws ec2 release-address --allocation-id %s   # %s (%s)\n", a.ID, a.PublicIP, a.Region)
		}
	}

	if len(running) > 0 {
		fmt.Fprintf(errOut, "\n⚠️  %d running/pending instance(s) will NOT be removed (stop or terminate them first):\n", len(running))
		for _, r := range running {
			fmt.Fprintf(errOut, "    %s (%s)\n", r.ID, r.Region)
		}
		if cleanupDryRun {
			// Preview mode: just report and stop.
		} else {
			fmt.Fprintln(errOut, "\nRefusing to clean up shared infrastructure while instances are still running.")
			return fmt.Errorf("running instances present; stop/terminate them or wait for TTL, then re-run")
		}
	}

	if len(notYet) > 0 {
		fmt.Fprintf(errOut, "\nℹ️  %d resource(s) are reported but not removed:\n", len(notYet))
		for _, r := range notYet {
			// Say WHY per item: the two reasons are unrelated, and a single
			// blanket sentence was wrong for one of them.
			reason := "still in use"
			switch {
			case aws.IsKeptByTag(r):
				reason = keptNotYetReason(r)
			case isOtherTools(r):
				reason = otherToolNotYetReason(r)
			case isComponentRemoved(r):
				reason = componentRemovedNotYetReason(r)
			case !aws.OwnedBySpawn(r) && r.State != "deleted":
				reason = notSpawnsNotYetReason(r)
			case aws.IsSharedSporedIdentity(r):
				reason = "shared infrastructure reused by every launch — never removed"
			case r.ResourceType == "placement-group":
				reason = "still has members; deletable once those instances are gone"
			case r.Service == "s3":
				reason = "an S3 bucket; never removed here (spawn cleanup --buckets removes spawn's staging and results buckets once empty for " + bucketGraceDays() + ")"
			case aws.IsSpawnAllocatedAddress(r):
				reason = launchAddressNotYetReason(r)
			case !aws.CanRemove(r):
				reason = cannotRemoveNotYetReason(r)
			}
			fmt.Fprintf(errOut, "    %s (%s) — %s\n", r.ID, r.Region, reason)
		}
	}

	if len(alreadyGone) > 0 {
		fmt.Fprintf(errOut, "\nℹ️  %d resource(s) shown are tag-mapping residue for things that no longer exist (the Resource Groups Tagging API's index outlives the resource) — nothing to remove for these:\n", len(alreadyGone))
		for _, r := range alreadyGone {
			fmt.Fprintf(errOut, "    %s %s (%s)\n", r.ResourceType, r.ID, r.Region)
		}
	}

	if cleanupDryRun {
		if len(removable) == 0 {
			fmt.Fprintf(out, "\nDry run: 0 resource(s) would be removed")
			if len(alreadyGone) > 0 {
				fmt.Fprintf(out, " (%d tag mapping(s) are residue for resources that no longer exist)", len(alreadyGone))
			}
			fmt.Fprintln(out, ".")
			return nil
		}
		fmt.Fprintf(out, "\nDry run: %d resource(s) would be removed. Re-run without --dry-run to delete.\n", len(removable))
		return nil
	}

	if len(removable) == 0 {
		if len(alreadyGone) > 0 {
			fmt.Fprintln(out, "\nNo removable resources (only already-gone tag residue and/or running instances present).")
		} else {
			fmt.Fprintln(out, "\nNo removable resources (only running instances present).")
		}
		return nil
	}

	if !confirmYes(cleanupYes, fmt.Sprintf("Permanently remove %d spawn-managed resource(s)?", len(removable))) {
		return newAborted("aborted: nothing was cleaned up (re-run with --yes)")
	}

	logPath, logFile := openCleanupLog()
	if logFile != nil {
		defer func() { _ = logFile.Close() }()
	}

	removed, failed := 0, 0
	for _, r := range deletionOrderCmd(removable) {
		if rerr := api.RemoveResource(ctx, r); rerr != nil {
			failed++
			fmt.Fprintf(errOut, "  ✗ %s %s (%s): %v\n", r.Service, r.ID, r.Region, rerr)
			writeCleanupLog(logFile, fmt.Sprintf("FAILED %s\t%s\t%s\t%v", r.ARN, r.Region, r.ResourceType, rerr))
			continue
		}
		removed++
		fmt.Fprintf(out, "  ✓ removed %s %s (%s)\n", r.ResourceType, r.ID, r.Region)
		writeCleanupLog(logFile, fmt.Sprintf("REMOVED %s\t%s\t%s", r.ARN, r.Region, r.ResourceType))
	}

	fmt.Fprintf(out, "\nRemoved %d resource(s)", removed)
	if failed > 0 {
		fmt.Fprintf(out, ", %d failed", failed)
	}
	if logPath != "" {
		fmt.Fprintf(out, " — log: %s", logPath)
	}
	fmt.Fprintln(out, ".")
	if failed > 0 {
		return fmt.Errorf("%d resource(s) could not be removed", failed)
	}
	return nil
}

// splitCleanupResources partitions a discovery sweep into the four buckets
// cleanup's output depends on:
//   - running: running/pending instances — never removed, gate cleanup unless --dry-run
//   - addresses: user-owned Elastic IPs — spawn never releases them (#262). An
//     Elastic IP spawn allocated for a multi-interface EFA launch (#661) is
//     removable once orphaned (aws.IsOrphanedSpawnAddress: unassociated, its
//     instance gone), and notYet while unassociated with its instance alive.
//   - alreadyGone: resources whose State is already "deleted" — Resource Groups
//     Tagging API tag mappings outlive the resources they describe, so a
//     discovery sweep routinely returns ids for things no longer there.
//     Counting these as "removable" overstates both the dry-run preview and
//     the real confirmation prompt (spawn#516) — they must be split out, not
//     folded into removable just because they aren't running or an address.
//   - notYet: resources that exist but are not removed: one tagged to be kept
//     (aws.IsKeptByTag, spawn#1686); the self-hosted reaper's, which
//     `spawn reaper teardown` removes, and `spawn onboard`'s role, which
//     `spawn setup-account --remove --offboard` removes
//     (aws.ComponentRemoverOf, spawn#1821); one
//     of a kind RemoveResource has no remover for (aws.CanRemove, spawn#1821);
//     and those that cannot be removed yet, such as a placement group that
//     still has members. EC2 refuses to delete one, so offering it is a wait
//     ending in a failure. Kept OUT of `running`, which aborts the whole
//     cleanup: a group whose only members are stopped instances must not
//     block cleanup from terminating those very instances (#685). Reported,
//     not acted on; the next sweep picks it up.
//   - removable: everything else, the actual candidates for RemoveResource,
//     each of a kind it can remove (aws.CanRemove).
func splitCleanupResources(found []aws.ManagedResource) (running, addresses, alreadyGone, notYet, removable []aws.ManagedResource) {
	for _, r := range found {
		switch {
		case r.IsRunningInstance():
			running = append(running, r)
		case r.State != "deleted" && aws.IsKeptByTag(r):
			// Tagged to be kept (spore-host:permanent=true, as a
			// `spawn snapshot mount --keep` volume is, or role=service): every
			// teardown keeps it, so cleanup does too (spawn#1686).
			notYet = append(notYet, r)
		case isOtherTools(r):
			// Another tool's, found by the spawn:managed tag spawn's library
			// stamped on it (an IAM role or profile before spawn#1800, an
			// instance it launched, that launch's Elastic IP): reported,
			// never removed.
			notYet = append(notYet, r)
		case isComponentRemoved(r):
			// Spawn's, but another spawn command removes it
			// (aws.ComponentRemoverOf): the self-hosted reaper's
			// (spore-host:component=ttl-reaper), which `spawn reaper
			// teardown` or the reaper's own self-removal removes with the
			// rest of the reaper and in order, so removing some of it here
			// would leave the reaper half removed; and `spawn onboard`'s
			// spore-portal-onboard role (spore-host:component=portal-onboard),
			// which only `spawn setup-account --remove --offboard` removes
			// (spawn#1821).
			notYet = append(notYet, r)
		case aws.IsOrphanedSpawnAddress(r):
			// An Elastic IP a multi-interface EFA launch allocated whose instance
			// is gone (#661): spawn's, billing, and released here.
			removable = append(removable, r)
		case aws.IsSpawnAllocatedAddress(r) && r.State == "unassociated":
			// Spawn's, unassociated, but its instance still exists (or could not
			// be looked up): a launch between allocating and associating it, or
			// a briefly detached address. Not an orphan, so not released (#1232).
			notYet = append(notYet, r)
		case aws.IsLaunchAddress(r) && !aws.OwnedBySpawn(r):
			// A launch address an older spawn tagged spawn:managed alone: no
			// claim of spawn's (spawn#1658), so never released here.
			notYet = append(notYet, r)
		case r.ResourceType == "address":
			addresses = append(addresses, r)
		case r.ResourceType == "placement-group" && r.State == "in-use":
			notYet = append(notYet, r)
		case r.Service == "s3":
			// A bucket may hold data, and RemoveResource cannot delete one, so
			// offering it was a promise ending in "don't know how to remove".
			// --buckets removes spawn's EMPTY staging and results buckets (#1301).
			notYet = append(notYet, r)
		case aws.IsSharedSporedIdentity(r):
			// The shared spored role/profile are created once and reused by every
			// launch, so cleanup must never offer them. Latent until #708: the
			// --mine scope filtered on a tag they never carry, so they were
			// invisible here and this was unreachable. Fixing the scope made them
			// deletable — a dry run offered both — so one bug had been hiding the
			// other (#713).
			notYet = append(notYet, r)
		case r.State == "deleted":
			alreadyGone = append(alreadyGone, r)
		case !aws.OwnedBySpawn(r):
			// Found by the legacy spawn:managed tag alone (spawn#1658): only
			// spore-host:managed-by=spawn makes a resource spawn's, so it is
			// reported and never removed here.
			notYet = append(notYet, r)
		case !aws.CanRemove(r):
			// A kind RemoveResource has no remover for (a managed policy, a
			// Lambda function, an EventBridge rule, ...): offering it was a
			// promise ending in "don't know how to remove", and counting it
			// overstated the dry run and the prompt (spawn#1821).
			notYet = append(notYet, r)
		default:
			removable = append(removable, r)
		}
	}
	return running, addresses, alreadyGone, notYet, removable
}

// deletionOrderCmd orders resources dependents-first. It mirrors the package
// helper but is reachable from the cmd layer.
func deletionOrderCmd(resources []aws.ManagedResource) []aws.ManagedResource {
	return aws.DeletionOrder(resources)
}

// openCleanupLog opens ~/.spawn/cleanup-<ts>.log for append; returns ("",nil) if
// it can't (logging is best-effort and must not block cleanup).
func openCleanupLog() (string, *os.File) {
	// ~/.spawn is owner-only (#1593): it holds session tokens and keys, and
	// this was the one path that created it 0755.
	dir, err := spawnHomeSubdir()
	if err != nil {
		return "", nil
	}
	ts := time.Now().UTC().Format("20060102T150405Z")
	path := filepath.Join(dir, fmt.Sprintf("cleanup-%s.log", ts))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return "", nil
	}
	return path, f
}

func writeCleanupLog(f *os.File, line string) {
	if f == nil {
		return
	}
	_, _ = f.WriteString(strings.TrimRight(line, "\n") + "\n")
}

// keptNotYetReason is why cleanup keeps a resource aws.IsKeptByTag keeps.
func keptNotYetReason(r aws.ManagedResource) string {
	if libtags.IsService(r.Tags) {
		return "spore.host's own service (" + libtags.Role + "=" + libtags.RoleService + "); never removed"
	}
	return "tagged " + libtags.Permanent + "=" + libtags.PermanentTrue + " to be kept (e.g. by `spawn snapshot mount --keep`); never removed here, delete it yourself when you are done"
}

// isOtherTools reports whether r is another tool's (aws.OtherTool), which
// cleanup reports and never removes.
func isOtherTools(r aws.ManagedResource) bool {
	_, ok := aws.OtherTool(r)
	return ok
}

// otherToolNotYetReason is why cleanup reports another tool's resource and
// leaves it (spawn#1800): its spore-host:managed-by names that tool, whatever
// spawn's legacy spawn:managed tag says.
func otherToolNotYetReason(r aws.ManagedResource) string {
	tool, _ := aws.OtherTool(r)
	return fmt.Sprintf("%s's (tagged %s=%s), not spawn's; never removed here", tool, libtags.ManagedBy, tool)
}

// isComponentRemoved reports whether another spawn command removes r
// (aws.ComponentRemoverOf), so cleanup reports it and never removes it.
func isComponentRemoved(r aws.ManagedResource) bool {
	_, ok := aws.ComponentRemoverOf(r)
	return ok
}

// componentRemovedNotYetReason is why cleanup reports a resource another
// spawn command removes and leaves it, naming that command (spawn#1821).
func componentRemovedNotYetReason(r aws.ManagedResource) string {
	rm, _ := aws.ComponentRemoverOf(r)
	return rm.What + ": " + rm.Removal() + "; never removed here"
}

// cannotRemoveNotYetReason is why cleanup reports a resource of a kind it has
// no remover for (aws.CanRemove) and leaves it (spawn#1821).
func cannotRemoveNotYetReason(r aws.ManagedResource) string {
	return fmt.Sprintf("cleanup does not remove %s %s; reported, never removed here", r.Service, r.ResourceType)
}

// notSpawnsNotYetReason is why cleanup reports a resource it found by the
// legacy spawn:managed tag and leaves it (spawn#1658): without
// spore-host:managed-by=spawn it is not spawn's. An older spawn's resource
// is tagged so by `spawn footprint --adopt` once a person has reviewed it;
// an instance by none, so it says how to end one.
func notSpawnsNotYetReason(r aws.ManagedResource) string {
	head := fmt.Sprintf("not tagged %s=%s, so not spawn's (spawn:managed=true alone is no claim, spawn#1658); never removed here",
		libtags.ManagedBy, libtags.ToolSpawn)
	if r.ResourceType == "instance" {
		return head + ": 'spawn terminate " + r.ID + "' ends it if it is unneeded"
	}
	return head + ": review it in 'spawn footprint', and 'spawn footprint --adopt' tags it if it is spawn's"
}

func launchAddressNotYetReason(r aws.ManagedResource) string {
	inst := r.Tags[aws.ElasticIPInstanceTagKey]
	if r.LaunchInstanceState == "" {
		return fmt.Sprintf("spawn's, but its instance %s could not be checked; not released", inst)
	}
	return fmt.Sprintf("spawn's, but its instance %s is still %s; not released", inst, r.LaunchInstanceState)
}

// cleanupEIPAPI is what `spawn cleanup --elastic-ips` needs; *aws.Client is it.
type cleanupEIPAPI interface {
	FindOrphanedSpawnAddresses(ctx context.Context, region string) ([]aws.ManagedResource, error)
	GetCallerIdentityInfo(ctx context.Context) (string, string, error)
	RemoveResource(ctx context.Context, r aws.ManagedResource) error
}

// runCleanupElasticIPs releases the orphaned launch Elastic IPs in regions
// (aws.IsOrphanedSpawnAddress, the definition `spawn list`/`status` warn by) and
// nothing else (#1232). It is not gated on running instances: releasing an
// address no instance holds cannot affect one.
func runCleanupElasticIPs(ctx context.Context, cmd *cobra.Command, api cleanupEIPAPI, regions []string, onlyMine bool) error {
	out := cmd.OutOrStdout()
	var callerARN string
	if onlyMine {
		_, arn, err := api.GetCallerIdentityInfo(ctx)
		if err != nil {
			return fmt.Errorf("resolve caller identity for the default scope (or pass --all): %w", err)
		}
		callerARN = arn
	}

	var orphans []aws.ManagedResource
	hidden, unchecked := 0, 0
	for _, region := range regions {
		rs, err := api.FindOrphanedSpawnAddresses(ctx, region)
		if err != nil {
			unchecked++
			fmt.Fprintf(cmd.ErrOrStderr(), "%s  %s: %v\n", i18n.Symbol("warning"), region, err)
			continue
		}
		for _, r := range rs {
			if onlyMine && !r.OwnedBy(callerARN) {
				hidden++
				continue
			}
			orphans = append(orphans, r)
		}
	}

	if len(orphans) == 0 {
		fmt.Fprintf(out, "No orphaned spawn Elastic IPs in %s.", displayCleanupRegions(regions))
		if hidden > 0 {
			fmt.Fprintf(out, " %d launched by other principals were skipped (--all includes them).", hidden)
		}
		fmt.Fprintln(out)
		if unchecked > 0 {
			return fmt.Errorf("%d region(s) could not be checked", unchecked)
		}
		return nil
	}

	fmt.Fprintf(out, "%d orphaned spawn Elastic IP(s) (unassociated, instance gone):\n", len(orphans))
	for _, r := range orphans {
		fmt.Fprintf(out, "  %s  %s  %s  instance %s %s\n", r.ID, r.PublicIP, r.Region, r.Tags[aws.ElasticIPInstanceTagKey], r.LaunchInstanceState)
	}
	if hidden > 0 {
		fmt.Fprintf(out, "%d more launched by other principals were skipped (--all includes them).\n", hidden)
	}

	if cleanupDryRun {
		fmt.Fprintf(out, "\nDry run: %d Elastic IP(s) would be released. Re-run without --dry-run to release.\n", len(orphans))
		return nil
	}
	if !confirmYes(cleanupYes, fmt.Sprintf("Release %d Elastic IP(s)?", len(orphans))) {
		return newAborted("aborted: no Elastic IP was released (re-run with --yes)")
	}

	logPath, logFile := openCleanupLog()
	if logFile != nil {
		defer func() { _ = logFile.Close() }()
	}
	released, failed := 0, 0
	for _, r := range orphans {
		if err := api.RemoveResource(ctx, r); err != nil {
			failed++
			fmt.Fprintf(cmd.ErrOrStderr(), "  ✗ %s (%s): %v\n", r.ID, r.Region, err)
			writeCleanupLog(logFile, fmt.Sprintf("FAILED %s\t%s\taddress\t%v", r.ID, r.Region, err))
			continue
		}
		released++
		fmt.Fprintf(out, "  ✓ released %s (%s)\n", r.ID, r.Region)
		writeCleanupLog(logFile, fmt.Sprintf("REMOVED %s\t%s\taddress", r.ID, r.Region))
	}
	fmt.Fprintf(out, "\nReleased %d Elastic IP(s)", released)
	if failed > 0 {
		fmt.Fprintf(out, ", %d failed", failed)
	}
	if logPath != "" {
		fmt.Fprintf(out, " — log: %s", logPath)
	}
	fmt.Fprintln(out, ".")
	switch {
	case failed > 0:
		return fmt.Errorf("%d Elastic IP(s) could not be released", failed)
	case unchecked > 0:
		return fmt.Errorf("%d region(s) could not be checked", unchecked)
	}
	return nil
}

// bucketGraceDays is bucketsweep.Grace in days, for help text.
func bucketGraceDays() string {
	return fmt.Sprintf("%d days", int(bucketsweep.Grace.Hours()/24))
}

// runCleanupBuckets is `spawn cleanup --buckets` (#1301): spawn's staging and
// results buckets for account in each region, through bucketsweep.
//
// Two passes. The first may write only the spawn:empty-since tag (and nothing
// under --dry-run) and reports what qualifies; the second, after the
// confirmation, re-runs the whole check on each qualifying bucket with deletion
// allowed, so a bucket that changed in between is judged on what it is now.
func runCleanupBuckets(ctx context.Context, cmd *cobra.Command, account string, regions []string, s3For func(region string) bucketsweep.API, now time.Time) error {
	out, errOut := cmd.OutOrStdout(), cmd.ErrOrStderr()
	writes := !cleanupDryRun
	var due []bucketsweep.Result
	failed := 0
	for _, region := range regions {
		api := s3For(region)
		for _, b := range bucketsweep.Buckets(account, region) {
			res := bucketsweep.Sweep(ctx, api, b, bucketsweep.Options{Account: account, Now: now, Writes: writes})
			printBucketResult(out, errOut, res, writes, now)
			switch res.Action {
			case bucketsweep.WouldDelete:
				due = append(due, res)
			case bucketsweep.Failed:
				failed++
			}
		}
	}

	if cleanupDryRun || len(due) == 0 {
		if cleanupDryRun {
			fmt.Fprintf(out, "\nDry run: %d empty bucket(s) would be deleted; nothing was changed.\n", len(due))
		} else {
			fmt.Fprintf(out, "\nNo bucket has been empty for %s yet; nothing was deleted.\n", bucketGraceDays())
		}
		if failed > 0 {
			return fmt.Errorf("%d bucket(s) could not be checked", failed)
		}
		return nil
	}

	if !confirmYes(cleanupYes, fmt.Sprintf("Delete %d empty bucket(s)?", len(due))) {
		return newAborted("aborted: no bucket was deleted (re-run with --yes)")
	}
	logPath, logFile := openCleanupLog()
	if logFile != nil {
		defer func() { _ = logFile.Close() }()
	}
	deleted := 0
	for _, d := range due {
		res := bucketsweep.Sweep(ctx, s3For(d.Bucket.Region), d.Bucket, bucketsweep.Options{Account: account, Now: now, Writes: true, Delete: true})
		switch res.Action {
		case bucketsweep.Deleted:
			deleted++
			fmt.Fprintf(out, "  ✓ deleted %s (%s)\n", d.Bucket.Name, d.Bucket.Region)
			writeCleanupLog(logFile, fmt.Sprintf("REMOVED arn:aws:s3:::%s\t%s\tbucket", d.Bucket.Name, d.Bucket.Region))
		case bucketsweep.Failed:
			failed++
			fmt.Fprintf(errOut, "  ✗ %s (%s): %s: %v\n", d.Bucket.Name, d.Bucket.Region, res.Reason, res.Err)
			writeCleanupLog(logFile, fmt.Sprintf("FAILED arn:aws:s3:::%s\t%s\tbucket\t%v", d.Bucket.Name, d.Bucket.Region, res.Err))
		default:
			fmt.Fprintf(out, "  - kept %s (%s): %s %s\n", d.Bucket.Name, d.Bucket.Region, res.Action, res.Reason)
		}
	}
	fmt.Fprintf(out, "\nDeleted %d bucket(s)", deleted)
	if logPath != "" {
		fmt.Fprintf(out, " — log: %s", logPath)
	}
	fmt.Fprintln(out, ".")
	if failed > 0 {
		return fmt.Errorf("%d bucket(s) could not be checked or deleted", failed)
	}
	return nil
}

func printBucketResult(out, errOut io.Writer, res bucketsweep.Result, writes bool, now time.Time) {
	b := res.Bucket
	would := ""
	if !writes {
		would = "would be "
	}
	switch res.Action {
	case bucketsweep.Absent:
		return
	case bucketsweep.Kept:
		fmt.Fprintf(out, "  %s (%s): kept, %s\n", b.Name, b.Region, res.Reason)
	case bucketsweep.InUse:
		fmt.Fprintf(out, "  %s (%s): in use (%s)\n", b.Name, b.Region, res.Reason)
	case bucketsweep.Stamped:
		fmt.Fprintf(out, "  %s (%s): empty; %stagged %s=%s, deletable after %s\n", b.Name, b.Region, would,
			bucketsweep.EmptySinceTagKey, res.EmptySince.Format(time.RFC3339), res.EmptySince.Add(bucketsweep.Grace).Format("2006-01-02"))
	case bucketsweep.Waiting:
		fmt.Fprintf(out, "  %s (%s): empty since %s; deletable after %s\n", b.Name, b.Region,
			res.EmptySince.Format(time.RFC3339), res.EmptySince.Add(bucketsweep.Grace).Format("2006-01-02"))
	case bucketsweep.WouldDelete:
		fmt.Fprintf(out, "  %s (%s): empty since %s (%d days); will be deleted\n", b.Name, b.Region,
			res.EmptySince.Format(time.RFC3339), int(now.Sub(res.EmptySince).Hours()/24))
	case bucketsweep.Failed:
		fmt.Fprintf(errOut, "%s  %s (%s): %s: %v\n", i18n.Symbol("warning"), b.Name, b.Region, res.Reason, res.Err)
	}
}

// runCleanupInstanceRoles deletes the per-task spawn-instance-* roles and
// profiles that instancerole.Decide says are no longer needed (#1300): the
// rule the reaper applies, from the same package. It previews first, asks,
// then sweeps again with reap on, so each role is re-decided at the moment it
// is deleted rather than trusted from the preview. sources are the deferred
// launchers (the schedules, #1378) whose roles are kept; if they cannot be
// read, nothing is deleted.
//
// With pol it also deletes spawn's spored managed policies that no role has
// attached (#1573, instancerole.SweepSporedPolicies), previewed and confirmed
// with the roles. A caller that cannot list them is told so, and the roles
// are swept all the same.
func runCleanupInstanceRoles(ctx context.Context, cmd *cobra.Command, iamc instancerole.API, pol instancerole.PolicyAPI, ec2s map[string]instancerole.EC2Describer, sources []instancerole.ReferenceSource, now time.Time) error {
	out := cmd.OutOrStdout()
	inUse, err := instancerole.ProfilesInUse(ctx, ec2s)
	if err != nil {
		return fmt.Errorf("could not list instances, so no role can be shown to be unused: %w", err)
	}
	refs, err := instancerole.CollectReferences(ctx, sources...)
	if err != nil {
		return fmt.Errorf("no IAM role was deleted: %w", err)
	}
	for _, src := range refs.Absent() {
		// Not an error (#1795): a table that is not there holds no schedule.
		fmt.Fprintf(cmd.ErrOrStderr(), "note: read %s: the table does not exist, so no schedule names a role "+
			"(if your schedules are in another account, set SPAWN_INFRA_PROFILE to its profile)\n", src)
	}
	// The CLI also sweeps pre-v0.147 spawn-pool-worker-<hash> pool roles
	// (#1319), which the reaper's grants do not reach.
	opts := instancerole.Options{LegacyPoolWorkers: true}
	preview, err := instancerole.SweepWith(ctx, iamc, inUse, refs, now, false, opts)
	if err != nil {
		return err
	}
	scanned, _, would, _ := preview.Count()
	if scanned == 0 {
		fmt.Fprintf(out, "No %s* or %s* IAM roles in this account.\n", instancerole.NamePrefix, instancerole.LegacyPoolWorkerPrefix)
	} else {
		fmt.Fprintf(out, "%d %s* or %s* role(s), checked against instances in %d region(s):\n", scanned, instancerole.NamePrefix, instancerole.LegacyPoolWorkerPrefix, len(ec2s))
		tw := newTableWriter(out)
		fmt.Fprintf(tw, "  ROLE\tACTION\tCREATED\tLAST USED\tWHY KEPT\n")
		for _, d := range preview.Decisions {
			action, why := "keep", d.Reason
			if d.Err != nil {
				why = fmt.Sprintf("%s: %v", d.Reason, d.Err)
			}
			if d.Delete {
				action, why = "delete", ""
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", d.Name, action, roleDay(d.Created), roleDay(d.LastUsed), why)
		}
		tw.Flush()
	}

	// The spored managed policies the roles above carry (#1573). After the
	// roles are deleted a policy only they had is unattached, but it is only
	// deleted on the next run: IAM's attachment count is read once, here.
	wouldPol := 0
	if pol != nil {
		pols, perr := instancerole.SweepSporedPolicies(ctx, pol, now, false)
		switch {
		case perr != nil:
			fmt.Fprintf(cmd.ErrOrStderr(), "Could not list spawn's spored managed policies at %s, so none is deleted: %v\n", instancerole.SporedPolicyPath, perr)
			pol = nil
		case len(pols) > 0:
			fmt.Fprintf(out, "\n%d spored managed polic(ies) at %s:\n", len(pols), instancerole.SporedPolicyPath)
			tw := newTableWriter(out)
			fmt.Fprintf(tw, "  POLICY\tACTION\tCREATED\tATTACHED TO\tWHY KEPT\n")
			for _, d := range pols {
				action, why := "keep", d.Reason
				if d.Delete {
					action, why = "delete", ""
					wouldPol++
				}
				fmt.Fprintf(tw, "  %s\t%s\t%s\t%d role(s)\t%s\n", d.Name, action, roleDay(d.Created), d.Attachments, why)
			}
			tw.Flush()
		}
	}

	if would == 0 && wouldPol == 0 {
		fmt.Fprintln(out, "\nNothing to delete.")
		return nil
	}
	if cleanupDryRun {
		fmt.Fprintf(out, "\nDry run: %d role(s) and their instance profiles, and %d spored managed polic(ies), would be deleted. Re-run without --dry-run to delete.\n", would, wouldPol)
		return nil
	}
	if !confirmYes(cleanupYes, fmt.Sprintf("Delete %d IAM role(s) and their instance profiles, and %d spored managed polic(ies)?", would, wouldPol)) {
		return newAborted("aborted: no IAM role or policy was deleted (re-run with --yes)")
	}

	logPath, logFile := openCleanupLog()
	if logFile != nil {
		defer func() { _ = logFile.Close() }()
	}
	deleted, failed := 0, 0
	if would > 0 {
		// Read the schedules again: one created while the prompt was open must
		// keep its role.
		refs, err = instancerole.CollectReferences(ctx, sources...)
		if err != nil {
			return fmt.Errorf("no IAM role was deleted: %w", err)
		}
		res, err := instancerole.SweepWith(ctx, iamc, inUse, refs, now, true, opts)
		if err != nil {
			return err
		}
		_, deleted, _, _ = res.Count()
		for _, d := range res.Decisions {
			switch {
			case d.Deleted:
				fmt.Fprintf(out, "  ✓ deleted role and instance profile %s\n", d.Name)
				writeCleanupLog(logFile, fmt.Sprintf("REMOVED %s\tiam\trole+instance-profile", d.Name))
			case d.Delete && d.Err != nil:
				failed++
				fmt.Fprintf(cmd.ErrOrStderr(), "  ✗ %s: %v\n", d.Name, d.Err)
				writeCleanupLog(logFile, fmt.Sprintf("FAILED %s\tiam\trole+instance-profile\t%v", d.Name, d.Err))
			}
		}
	}
	deletedPol, failedPol := 0, 0
	if wouldPol > 0 && pol != nil {
		pols, err := instancerole.SweepSporedPolicies(ctx, pol, now, true)
		if err != nil {
			return fmt.Errorf("no spored managed policy was deleted: %w", err)
		}
		for _, d := range pols {
			switch {
			case d.Deleted:
				deletedPol++
				fmt.Fprintf(out, "  ✓ deleted managed policy %s\n", d.ARN)
				writeCleanupLog(logFile, fmt.Sprintf("REMOVED %s\tiam\tpolicy", d.ARN))
			case d.Delete && d.Err != nil:
				failedPol++
				fmt.Fprintf(cmd.ErrOrStderr(), "  ✗ %s: %v\n", d.ARN, d.Err)
				writeCleanupLog(logFile, fmt.Sprintf("FAILED %s\tiam\tpolicy\t%v", d.ARN, d.Err))
			}
		}
	}
	fmt.Fprintf(out, "\nDeleted %d role(s)", deleted)
	if failed > 0 {
		fmt.Fprintf(out, ", %d failed", failed)
	}
	if wouldPol > 0 {
		fmt.Fprintf(out, " and %d spored managed polic(ies)", deletedPol)
		if failedPol > 0 {
			fmt.Fprintf(out, ", %d failed", failedPol)
		}
	}
	if logPath != "" {
		fmt.Fprintf(out, " — log: %s", logPath)
	}
	fmt.Fprintln(out, ".")
	if failed > 0 || failedPol > 0 {
		return fmt.Errorf("%d IAM role(s) and %d managed polic(ies) could not be deleted", failed, failedPol)
	}
	return nil
}

// roleDay is a date for the role table; "never" for a zero time.
func roleDay(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return t.UTC().Format("2006-01-02")
}

func countTrue(bs ...bool) int {
	n := 0
	for _, b := range bs {
		if b {
			n++
		}
	}
	return n
}

// runCleanupPoolQueues is `spawn cleanup --pool-queues` (#1351): abandoned
// pools' queues and staged specs in each region, through poolqueue, the rule
// the reaper applies. It previews, asks, then sweeps again with deletion on,
// so each queue is re-decided at the moment it is deleted.
func runCleanupPoolQueues(ctx context.Context, cmd *cobra.Command, account string, regions []string, c poolqueue.Clients, now time.Time) error {
	out, errOut := cmd.OutOrStdout(), cmd.ErrOrStderr()
	inUse, err := poolqueue.WorkersInUse(ctx, c.EC2)
	if err != nil {
		return fmt.Errorf("could not list instances, so no pool can be shown to be abandoned: %w", err)
	}
	sweep := func(del bool) ([]poolqueue.Result, int) {
		var results []poolqueue.Result
		failed := 0
		for _, region := range regions {
			res, err := poolqueue.Sweep(ctx, c.SQS(region), c.S3(region), inUse,
				poolqueue.Options{Account: account, Region: region, Now: now, Delete: del})
			if err != nil {
				fmt.Fprintf(errOut, "%s  %s: %v\n", i18n.Symbol("warning"), region, err)
				failed++
				continue
			}
			results = append(results, res)
		}
		return results, failed
	}

	preview, failed := sweep(false)
	would := 0
	for _, res := range preview {
		for _, d := range res.Queues {
			action, why := "keep", d.Reason
			if d.Err != nil {
				why = fmt.Sprintf("%s: %v", d.Reason, d.Err)
				failed++
			}
			if d.Delete {
				action, why = "delete", ""
				would++
			}
			fmt.Fprintf(out, "  queue %s (%s): %s %s\n", d.Name, res.Region, action, why)
		}
		for _, d := range res.Specs {
			switch {
			case d.Err != nil:
				failed++
				fmt.Fprintf(errOut, "  specs s3://%s/%s: %s: %v\n", d.Bucket, d.Prefix, d.Reason, d.Err)
			case d.Delete:
				would++
				fmt.Fprintf(out, "  specs s3://%s/%s (%d object(s)): delete\n", d.Bucket, d.Prefix, d.Objects)
			default:
				fmt.Fprintf(out, "  specs s3://%s/%s: keep %s\n", d.Bucket, d.Prefix, d.Reason)
			}
		}
		if res.SpecsErr != nil {
			failed++
			fmt.Fprintf(errOut, "%s  %s: staged specs not checked: %v\n", i18n.Symbol("warning"), res.Region, res.SpecsErr)
		}
	}

	if would == 0 || cleanupDryRun {
		if cleanupDryRun {
			fmt.Fprintf(out, "\nDry run: %d abandoned pool queue(s) or spec set(s) would be deleted; nothing was changed.\n", would)
		} else {
			fmt.Fprintf(out, "\nNo abandoned pool queue or staged specs in %s; nothing was deleted.\n", displayCleanupRegions(regions))
		}
		if failed > 0 {
			return fmt.Errorf("%d pool queue(s), spec set(s) or region(s) could not be checked", failed)
		}
		return nil
	}
	if !confirmYes(cleanupYes, fmt.Sprintf("Delete %d abandoned pool queue(s) and spec set(s)?", would)) {
		return newAborted("aborted: no pool queue was deleted (re-run with --yes)")
	}

	logPath, logFile := openCleanupLog()
	if logFile != nil {
		defer func() { _ = logFile.Close() }()
	}
	results, failed := sweep(true)
	deleted := 0
	for _, res := range results {
		for _, d := range res.Queues {
			switch {
			case d.Deleted:
				deleted++
				fmt.Fprintf(out, "  ✓ deleted queue %s (%s)\n", d.Name, res.Region)
				writeCleanupLog(logFile, fmt.Sprintf("REMOVED %s\t%s\tsqs-queue", d.Name, res.Region))
			case d.Delete && d.Err != nil:
				failed++
				fmt.Fprintf(errOut, "  ✗ queue %s (%s): %v\n", d.Name, res.Region, d.Err)
				writeCleanupLog(logFile, fmt.Sprintf("FAILED %s\t%s\tsqs-queue\t%v", d.Name, res.Region, d.Err))
			}
		}
		for _, d := range res.Specs {
			switch {
			case d.Deleted:
				deleted++
				fmt.Fprintf(out, "  ✓ deleted %d staged spec(s) under s3://%s/%s\n", d.Objects, d.Bucket, d.Prefix)
				writeCleanupLog(logFile, fmt.Sprintf("REMOVED s3://%s/%s\t%s\tpool-specs", d.Bucket, d.Prefix, res.Region))
			case d.Delete && d.Err != nil:
				failed++
				fmt.Fprintf(errOut, "  ✗ specs s3://%s/%s: %v\n", d.Bucket, d.Prefix, d.Err)
				writeCleanupLog(logFile, fmt.Sprintf("FAILED s3://%s/%s\t%s\tpool-specs\t%v", d.Bucket, d.Prefix, res.Region, d.Err))
			}
		}
	}
	fmt.Fprintf(out, "\nDeleted %d pool queue(s) and spec set(s)", deleted)
	if logPath != "" {
		fmt.Fprintf(out, " — log: %s", logPath)
	}
	fmt.Fprintln(out, ".")
	if failed > 0 {
		return fmt.Errorf("%d pool queue(s) or spec set(s) could not be checked or deleted", failed)
	}
	return nil
}

// runCleanupScheduleParams is `spawn cleanup --schedule-params` (#1398):
// pkg/schedulesweep's rule, the one the TTL reaper applies, previewed first
// and confirmed before anything is deleted.
func runCleanupScheduleParams(ctx context.Context, cmd *cobra.Command, account string, c schedulesweep.Clients, now time.Time) error {
	out, errOut := cmd.OutOrStdout(), cmd.ErrOrStderr()
	sweep := func(del bool) (schedulesweep.Result, error) {
		res, err := schedulesweep.Sweep(ctx, c, schedulesweep.Options{Account: account, Now: now, Delete: del})
		if err != nil {
			return res, fmt.Errorf("no schedule params were deleted: %w", err)
		}
		return res, nil
	}
	report := func(res schedulesweep.Result) {
		for _, b := range res.Foreign {
			fmt.Fprintf(out, "  bucket %s: keep (not a name spawn gives a schedules bucket)\n", b)
		}
		for _, e := range res.Errors {
			fmt.Fprintf(errOut, "%s  bucket %s not checked: %v\n", i18n.Symbol("warning"), e.Bucket, e.Err)
		}
	}

	preview, err := sweep(false)
	if err != nil {
		return err
	}
	if preview.NoTable {
		// Not an error (#1795): a table that is not there holds no record.
		fmt.Fprintf(errOut, "note: the schedules table %s does not exist in %s, so no schedule names a params object\n",
			c.Table, scheduler.TableRegion)
	}
	report(preview)
	would := 0
	for _, d := range preview.Objects {
		if d.Reason == schedulesweep.KeepNotParams {
			continue
		}
		loc := "s3://" + d.Bucket + "/" + d.Key
		switch {
		case d.Err != nil:
			fmt.Fprintf(errOut, "  %s: keep, %s: %v\n", loc, d.Reason, d.Err)
		case d.Delete:
			would++
			fmt.Fprintf(out, "  %s: delete\n", loc)
		default:
			fmt.Fprintf(out, "  %s: keep, %s\n", loc, d.Reason)
		}
	}
	_, _, _, _, failed := preview.Count()

	if would == 0 || cleanupDryRun {
		if cleanupDryRun {
			fmt.Fprintf(out, "\nDry run: %d orphaned schedule params object(s) would be deleted; nothing was changed.\n", would)
		} else {
			fmt.Fprintln(out, "\nNo orphaned schedule params; nothing was deleted.")
		}
		if failed > 0 {
			return fmt.Errorf("%d schedule params object(s) or bucket(s) could not be checked", failed)
		}
		return nil
	}
	if !confirmYes(cleanupYes, fmt.Sprintf("Delete %d orphaned schedule params object(s)?", would)) {
		return newAborted("aborted: no schedule params were deleted (re-run with --yes)")
	}

	logPath, logFile := openCleanupLog()
	if logFile != nil {
		defer func() { _ = logFile.Close() }()
	}
	res, err := sweep(true)
	if err != nil {
		return err
	}
	report(res)
	deleted := 0
	for _, d := range res.Objects {
		loc := "s3://" + d.Bucket + "/" + d.Key
		switch {
		case d.Deleted:
			deleted++
			fmt.Fprintf(out, "  ✓ deleted %s\n", loc)
			writeCleanupLog(logFile, fmt.Sprintf("REMOVED %s\t%s\tschedule-params", loc, d.Region))
		case d.Delete && d.Err != nil:
			fmt.Fprintf(errOut, "  ✗ %s: %v\n", loc, d.Err)
			writeCleanupLog(logFile, fmt.Sprintf("FAILED %s\t%s\tschedule-params\t%v", loc, d.Region, d.Err))
		}
	}
	_, _, _, _, failed = res.Count()
	fmt.Fprintf(out, "\nDeleted %d orphaned schedule params object(s)", deleted)
	if logPath != "" {
		fmt.Fprintf(out, " — log: %s", logPath)
	}
	fmt.Fprintln(out, ".")
	if failed > 0 {
		return fmt.Errorf("%d schedule params object(s) or bucket(s) could not be checked or deleted", failed)
	}
	return nil
}
