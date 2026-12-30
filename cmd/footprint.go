package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"
	"github.com/spore-host/libs/footprint"

	"github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/footprintadopt"
	"github.com/spore-host/spawn/pkg/instancerole"
)

var (
	footprintRegion     string
	footprintAllRegions bool
	footprintAdopt      bool
	footprintAdoptYes   bool
	footprintAdoptOnly  []string
)

var footprintCmd = &cobra.Command{
	Use:   "footprint",
	Short: "Report everything spawn has created in this account, including the control plane",
	Long: `Report everything spawn has created in an account — not just instances.

'spawn orphans' covers the DATA plane: volumes, security groups, placement
groups, Elastic IPs — the things a launch creates and that a launch's end should
reclaim. This covers the CONTROL plane as well: the Lambdas, their log groups and
execution roles, EventBridge event buses and the rules on every bus (the default
event bus and spawn's own), EventBridge Scheduler schedules (what 'spawn
schedule' creates, in every schedule group), state tables, and the buckets spawn
auto-creates. The TTL reaper is the backstop for instances; nothing is the
backstop for the reaper (#653), so the honest first step is making the footprint
visible rather than deleting anything.

This command NEVER deletes. It is a report, and writes nothing unless
--adopt --yes is given (below). 'spawn teardown --plan' reads its JSON and,
with --mode reap, deletes what the report marks deletable.

Resources are found two ways, and each row says which:

  tag          the spawn:managed or spore-host:managed-by tag (only
               spore-host:managed-by=spawn makes a resource spawn's, and is
               what 'spawn cleanup' acts on)
  name         a spawn/spore/spored/lagotto/truffle/calque name prefix — needed because
               most of the control plane predates being tagged
  target       a schedule whose target is a spore.host Lambda
  description  a schedule named like spawn's (sched-YYYYMMDD-HHMMSS) whose
               description is spawn's

Reading schedules needs scheduler:ListSchedules (and scheduler:GetSchedule for
the description check). Without them the report says so under "Could not read"
and lists everything else.

The name half has a known blind spot, stated rather than hidden: it cannot find a
resource named differently. A few known spore.host names with no prefix (such as
the 'scheduler-handler' Lambda) are matched by exact name, but any other
differently-named resource is missed. So the totals below are a floor, not a
guarantee — three separate hand-built footprint lists during #653 were each
incomplete.

-o json is the shared spore.host footprint schema (libs/footprint, schema 1):
every resource with its ARN, type, region, name, tags, ownership, class,
deletable verdict and reason, and depends_on. It also lists what the tables
above do not: the managed policies under /spore-host/, CloudFormation stacks
named like spore.host's, spawn-pipeline-* SNS topics, anything tagged
spore-host:managed-by by any tool, and calque's queues, NFS security group and
AMIs (calque's, so never spawn's to delete).

  ownership  tagged: spore-host:managed-by=spawn, the only thing that makes
             a resource spawn's (spawn#1658). foreign: everything else
             listed, never deleted: another tool's (its spore-host:managed-by,
             or a calque-/lagotto-/truffle- name), and what only spawn's name
             or its legacy spawn:managed tag matched (an older spawn's, or
             anyone's). Those are listed because they hold a name or tag
             spawn uses, a user's AMIs, snapshots, keys and results among
             them, and because a plan keeps what they depend on; --adopt
             tags the ones that are spawn's. A resource tagged
             spore-host:role=service is spore.host's own service and never
             spawn's: it is not listed (one that also carries spawn's tag,
             or that something listed depends on, is listed as foreign).
             The legacy-name ownership is no longer reported.
  class      permanent (the two pieces of account setup: the boundary and the
             user lifecycle policy; spore-host:permanent, role=service, the
             infra account; anything a CloudFormation stack made, which the
             stack owns, unless the stack failed or could not delete it),
             user-data (results, AMIs, snapshots, a user's key or Elastic IP),
             active (in use now), residue (spawn's machinery, among it the
             self-hosted reaper's artifact bucket under its default name,
             spawn-reaper-artifacts-<account>-<region>), litter (the rest, a
             deleted stack's leftovers among it)

A listing that fails where what it lists can keep a resource (a stack and
what it made, roles, instance profiles, attachments, what instances use)
leaves a plan blind to what it would have to keep: the report lists those
failures under "Incomplete", and -o json as "gaps", and 'spawn teardown
--plan' refuses a report that has any.

Only tagged resources of a type spawn's teardown can delete, whose class is
not permanent or user-data, are deletable.

--adopt tags the rows with spawn's name but not its tag that a person has
reviewed, so that spawn can manage them from then on (spawn#1811). It is the
human-run path, and nothing automated runs it: no reaper or Lambda can.
Without --yes it is a DRY RUN that writes nothing: it lists every row it would
adopt, with the tags it would write, and every row no tool claims that it
skips, with why. Run it, review each row,
then run it again with --only naming each row to adopt, by its ARN or its
name, and --yes. --yes without --only is refused before anything is read:
the review decides each row, and there is no way to adopt every candidate at
once (a name match is no proof a row is spawn's: it can be another service's,
such as a cross-account role a live service assumes).

  candidates  ownership foreign with no spore-host:managed-by and no other
              tool's claim, a name spawn registers for the type (one
              'spawn teardown' may delete, such as spawn-instance-*,
              spored-instance-role or spawn-pool-*, or the self-hosted
              reaper's artifact bucket under its default name), class
              residue or litter
  never       user-data and permanent rows (user data stays human-only),
              active ones (run again when they are not in use), the
              boundary and the user lifecycle policy, anything tagged
              spore-host:role=service, spore-host:permanent=true or
              spore-host:managed-by, anything another tool claims
              (lagotto:managed, calque:managed=true), CloudFormation stacks
              (their tags change only by updating the stack: redeploy it
              with the tags), Scheduler schedules (they take no tags),
              instances (litter only once terminated), a name spawn does
              not register (a spore-* role, SpawnSweepCrossAccountRole),
              and types spawn registers no names for (Lambda functions,
              log groups, tables, event buses and rules, SNS topics, FSx,
              spot requests: a self-hosted reaper's are tagged by
              redeploying it)
  tags        spore-host:managed-by=spawn, spore-host:scope (the region, or
              global for IAM), spore-host:schema=1, spore-host:created (the
              resource's creation time where its listing or re-read has one,
              else now) and spore-host:adopted (now). A spore-host:* key the
              resource has keeps its value; spore-host:role is never written
  --only      repeatable, or a comma list. A value matches a row's ARN
              exactly, or its name exactly; an IAM name without regard to
              case, as IAM compares names. A name two candidates share (in
              two regions) matches neither: pass the ARN. In a dry run it
              narrows the rows listed; a value that names no candidate is
              listed as "not a candidate: <value> (<why>)" and makes the dry
              run exit non-zero, and with --yes refuses the whole run before
              any row is read or tagged

Each candidate is read again right before its write, and skipped, saying
why, if it is gone, now carries another tool's tag, role=service or
managed-by, or its tags are no longer the ones listed. An S3 bucket's tags
are merged with the ones it has (PutBucketTagging replaces the whole set);
a bucket carrying AWS system tags (aws:*) is skipped, since S3 lets no
caller write those back. --adopt refuses an incomplete footprint and
spore.host's infra account. It exits non-zero, naming each row, when a
re-read or a tag write fails, or when a row --only names is skipped at its
re-read; the other rows still run.`,
	Example: `  # This region, including the control plane
  spawn footprint

  # Every region enabled in this account
  spawn footprint --all-regions

  # Machine-readable, and a teardown plan
  spawn footprint -o json > plan.json
  spawn teardown --plan plan.json

  # Review the rows with spawn's name but not its tag that adopt would
  # tag, then tag the ones you have reviewed, each by ARN or name
  spawn footprint --all-regions --adopt
  spawn footprint --all-regions --adopt --only spored-instance-role \
    --only arn:aws:ec2:us-east-1:123456789012:volume/vol-0123456789abcdef0
  spawn footprint --all-regions --adopt --yes --only spored-instance-role,spawn-pool-run1`,
	RunE: runFootprint,
}

func init() {
	footprintCmd.Flags().StringVar(&footprintRegion, "region", "", "AWS region (default: configured region)")
	footprintCmd.Flags().BoolVar(&footprintAllRegions, "all-regions", false, "Scan every region enabled in this account (DescribeRegions), not just the configured one")
	footprintCmd.Flags().BoolVar(&footprintAdopt, "adopt", false, "Tag spore-host:managed-by=spawn on the reviewed residue and litter rows that have spawn's name and no tool's tag (a dry run without --yes)")
	footprintCmd.Flags().BoolVarP(&footprintAdoptYes, "yes", "y", false, "Apply --adopt to the rows named by --only, which it needs (without --yes, --adopt writes nothing)")
	footprintCmd.Flags().StringSliceVar(&footprintAdoptOnly, "only", nil, "With --adopt: the reviewed rows to adopt, each by ARN or name (repeatable, or a comma list; IAM names match without regard to case). --yes requires it")
	rootCmd.AddCommand(footprintCmd)
}

// footprintReport is what the human tables print. -o json is the
// libs/footprint Report built from it (spawn#1653); this shape is no longer
// written as JSON.
type footprintReport struct {
	Regions      []string                   `json:"regions"`
	Tagged       []aws.ManagedResource      `json:"tagged"`
	ControlPlane []aws.ControlPlaneResource `json:"control_plane"`
	Global       []aws.ControlPlaneResource `json:"global"`
	Notes        []string                   `json:"notes,omitempty"`
	Warnings     []string                   `json:"warnings,omitempty"`
}

func runFootprint(cmd *cobra.Command, args []string) error {
	if err := checkFootprintAdoptFlags(footprintAdopt, footprintAdoptYes, footprintAdoptOnly, spawnOutputFormat); err != nil {
		return err
	}
	ctx := context.Background()
	client, err := aws.NewClient(ctx)
	if err != nil {
		return fmt.Errorf("initialize AWS client: %w", err)
	}

	// Reuses the resolver `spawn orphans`/`cleanup` use, so --all-regions means
	// the same set of regions in all three rather than a second opinion.
	regions, err := resolveCleanupRegions(ctx, client, footprintRegion, footprintAllRegions)
	if err != nil {
		return fmt.Errorf("resolve regions: %w", err)
	}

	rep, full, gaps := gatherFootprintReport(ctx, client, regions)

	if footprintAdopt {
		return adoptFootprint(ctx, cmd.OutOrStdout(), full, gaps, createdByARN(rep),
			footprintadopt.New(client.Config(), full.Account), footprintAdoptOnly, footprintAdoptYes, time.Now())
	}

	// The root -o/--output, not a local --json: the repo's flag convention
	// (spawn#40) keeps one spelling across every command, and
	// TestFlagConventions enforces it.
	if spawnOutputFormat == "json" {
		return writeFootprintJSON(os.Stdout, full, gaps)
	}
	renderFootprint(os.Stdout, rep)
	renderFootprintVerdicts(os.Stdout, full)
	renderFootprintGaps(os.Stdout, gaps, rep.Notes)
	return nil
}

// gatherFootprintReport runs the footprint's scans for regions: the tables
// `spawn footprint` prints, the libs/footprint report, and its gaps (pkg/aws
// FootprintGap), the scans' and the report's own.
func gatherFootprintReport(ctx context.Context, client *aws.Client, regions []string) (footprintReport, *footprint.Report, []aws.FootprintGap) {
	// The same scans the reaper's account-idle sweep plans from (spawn#1654).
	in := client.GatherFootprint(ctx, regions)
	rep := footprintReport{Tagged: in.Tagged, ControlPlane: in.ControlPlane, Global: in.Global, Notes: in.Notes}
	seenRegion := map[string]bool{}
	for _, cp := range in.ControlPlane {
		if cp.Region != "" && !seenRegion[cp.Region] {
			seenRegion[cp.Region] = true
			rep.Regions = append(rep.Regions, cp.Region)
		}
	}

	for _, r := range append(append([]aws.ControlPlaneResource{}, rep.ControlPlane...), rep.Global...) {
		if r.Warn != "" {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s %s: %s", r.Kind, r.Name, r.Warn))
		}
	}

	account, err := client.GetAccountID(ctx)
	if err != nil {
		rep.Notes = append(rep.Notes, fmt.Sprintf("account: %v (ARNs built from it are left without one)", err))
	}
	// GatherFootprint's own input, not one rebuilt from its fields: that
	// would drop the scans' gaps, and a plan made from the report would not
	// know it is incomplete (spawn#1689).
	in.Account, in.Notes, in.Now = account, rep.Notes, time.Now()
	full, gaps := client.FootprintReportWithGaps(ctx, in)
	return rep, full, gaps
}

// footprintGapsKey is the key `spawn footprint -o json` adds to the
// libs/footprint report for its gaps (pkg/aws FootprintGap, spawn#1689): the
// listings that failed where their rows can keep a resource, so a plan made
// from the report has a blind spot. footprint.Decode ignores keys it does not
// know; `spawn teardown --plan` reads this one, and refuses a report with a
// gap, or with no such key (an older spawn's, which did not record them).
const footprintGapsKey = "gaps"

// writeFootprintJSON writes the libs/footprint report with its gaps as one
// more key, "gaps" (always an array), the shape `spawn teardown --plan` reads
// back (readTeardownPlan).
func writeFootprintJSON(w io.Writer, rep *footprint.Report, gaps []aws.FootprintGap) error {
	body, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	if gaps == nil {
		gaps = []aws.FootprintGap{}
	}
	g, err := json.Marshal(gaps)
	if err != nil {
		return err
	}
	// The report is an object (libs/footprint's wire form): the gaps go in
	// as its last member, so its own keys keep their order.
	body = bytes.TrimSpace(body)
	if len(body) < 2 || body[0] != '{' || body[len(body)-1] != '}' {
		return fmt.Errorf("footprint: the report is not a JSON object")
	}
	sep := ","
	if bytes.Equal(body, []byte("{}")) {
		sep = ""
	}
	joined := make([]byte, 0, len(body)+len(g)+16)
	joined = append(joined, body[:len(body)-1]...)
	joined = append(joined, sep+`"`+footprintGapsKey+`":`...)
	joined = append(joined, g...)
	joined = append(joined, '}')
	var out bytes.Buffer
	if err := json.Indent(&out, joined, "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	_, err = w.Write(out.Bytes())
	return err
}

// renderFootprintGaps says, under the teardown view, that the footprint is
// incomplete and that `spawn teardown --plan` refuses a plan made from it.
// A gap already printed under "Could not read" (printed, the notes) is
// counted, not printed again (spawn#1689 review).
func renderFootprintGaps(w io.Writer, gaps []aws.FootprintGap, printed []string) {
	if len(gaps) == 0 {
		return
	}
	above := map[string]bool{}
	for _, n := range printed {
		above[n] = true
	}
	var rest []string
	for _, g := range gaps {
		if !above[g.Warning] {
			rest = append(rest, g.Warning)
		}
	}
	fmt.Fprintf(w, "Incomplete (%d) — listings that failed where what they list can keep a resource, so 'spawn teardown --plan' refuses a plan made now", len(gaps))
	if n := len(gaps) - len(rest); n > 0 {
		fmt.Fprintf(w, "; %d of them under \"Could not read\" above", n)
	}
	fmt.Fprintln(w)
	for _, r := range rest {
		fmt.Fprintf(w, "  !  %s\n", r)
	}
	fmt.Fprintln(w)
}

// renderFootprintVerdicts is the teardown view of the report: every resource
// with its ownership and class, and whether 'spawn teardown' would delete it.
func renderFootprintVerdicts(w io.Writer, rep *footprint.Report) {
	if len(rep.Resources) == 0 {
		return
	}
	deletable := 0
	byClass := map[footprint.Class]int{}
	for _, r := range rep.Resources {
		byClass[r.Class]++
		if r.Deletable {
			deletable++
		}
	}
	fmt.Fprintf(w, "Teardown view (%d) — %d deletable by 'spawn teardown'; litter %d, residue %d, active %d, user-data %d, permanent %d\n",
		len(rep.Resources), deletable, byClass[footprint.ClassLitter], byClass[footprint.ClassResidue],
		byClass[footprint.ClassActive], byClass[footprint.ClassUserData], byClass[footprint.ClassPermanent])
	tw := newTableWriter(w)
	fmt.Fprintf(tw, "  TYPE\tNAME\tREGION\tOWNERSHIP\tCLASS\tDELETABLE\tREASON\n")
	for _, r := range rep.Resources {
		yes := "no"
		if r.Deletable {
			yes = "yes"
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Type, r.Name, r.Region, r.Ownership, r.Class, yes, r.Reason)
	}
	tw.Flush()
	fmt.Fprintln(w)
}

// renderFootprint writes the human report. Split out so the wording — which is
// the point of this command — is testable without AWS.
func renderFootprint(w io.Writer, rep footprintReport) {
	fmt.Fprintf(w, "spawn footprint — a report, nothing is deleted\n\n")

	if len(rep.Tagged) == 0 && len(rep.ControlPlane) == 0 && len(rep.Global) == 0 {
		fmt.Fprintf(w, "Nothing found.\n\n")
		// Never let an empty result read as a clean account without saying what
		// was actually looked at (#708).
		fmt.Fprintf(w, "That means: no resource tagged spawn:managed or spore-host:managed-by, and nothing matching a\n")
		fmt.Fprintf(w, "spawn/spore/spored/lagotto/truffle/calque name prefix. It does NOT mean the account\n")
		fmt.Fprintf(w, "is empty — a resource named differently would not appear here.\n")
		renderFootprintNotes(w, rep)
		return
	}

	if len(rep.Tagged) > 0 {
		fmt.Fprintf(w, "Tagged spawn:managed or spore-host:managed-by=spawn (%d) — `spawn cleanup` acts only on those tagged spore-host:managed-by=spawn\n", len(rep.Tagged))
		tw := newTableWriter(w)
		fmt.Fprintf(tw, "  SERVICE\tTYPE\tID\tREGION\tSTATE\n")
		for _, r := range rep.Tagged {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", r.Service, r.ResourceType, r.ID, r.Region, r.State)
		}
		tw.Flush()
		fmt.Fprintln(w)
	}

	if len(rep.ControlPlane) > 0 {
		fmt.Fprintf(w, "Control plane, by region (%d) — NOT covered by `spawn cleanup` or the reaper\n", len(rep.ControlPlane))
		tw := newTableWriter(w)
		fmt.Fprintf(tw, "  SERVICE\tKIND\tNAME\tREGION\tDETAIL\tWHY\n")
		for _, r := range rep.ControlPlane {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\t%s\n", r.Service, r.Kind, r.Name, r.Region, r.Detail, r.Why)
		}
		tw.Flush()
		fmt.Fprintln(w)
	}

	if len(rep.Global) > 0 {
		fmt.Fprintf(w, "Global (%d) — account-wide, not per-region\n", len(rep.Global))
		tw := newTableWriter(w)
		fmt.Fprintf(tw, "  SERVICE\tKIND\tNAME\tAGE\tWHY\n")
		for _, r := range rep.Global {
			age := "—"
			if !r.Created.IsZero() {
				age = fmt.Sprintf("%dd", int(time.Since(r.Created).Hours()/24))
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", r.Service, r.Kind, r.Name, age, r.Why)
		}
		tw.Flush()
		// Name the deleter of the per-task roles (#1300), so the rows above are
		// not read as clutter nothing will ever remove.
		perTask := 0
		for _, r := range rep.Global {
			if r.Service == "iam" && r.Kind == "role" && instancerole.IsCandidate(r.Name) {
				perTask++
			}
		}
		if perTask > 0 {
			fmt.Fprintf(w, "  %d per-task %s* role(s): each is deleted with its instance profile once no\n", perTask, instancerole.NamePrefix)
			fmt.Fprintf(w, "  instance uses it and it has been unused for 24h, by the TTL reaper\n")
			fmt.Fprintf(w, "  (REAPER_INSTANCE_ROLES=reap) or 'spawn cleanup --instance-roles'.\n")
		}
		fmt.Fprintln(w)
	}

	if len(rep.Warnings) > 0 {
		fmt.Fprintf(w, "Worth a look (%d)\n", len(rep.Warnings))
		for _, warn := range rep.Warnings {
			fmt.Fprintf(w, "  ⚠  %s\n", warn)
		}
		fmt.Fprintln(w)
	}

	renderFootprintNotes(w, rep)

	fmt.Fprintf(w, "The name-matched rows are a FLOOR, not a complete list: a resource named\n")
	fmt.Fprintf(w, "outside the known prefixes and exact names does not appear.\n")
}

func renderFootprintNotes(w io.Writer, rep footprintReport) {
	if len(rep.Notes) == 0 {
		return
	}
	// Printed, not swallowed: a service the caller cannot read is a HOLE in the
	// inventory, and an inventory with an unreported hole is worse than none.
	fmt.Fprintf(w, "Could not read (%d) — these are gaps in the report, not absences\n", len(rep.Notes))
	for _, n := range rep.Notes {
		fmt.Fprintf(w, "  !  %s\n", n)
	}
	fmt.Fprintln(w)
}
