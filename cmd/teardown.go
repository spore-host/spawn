package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"

	"github.com/spore-host/spawn/pkg/aws"
	spawnconfig "github.com/spore-host/spawn/pkg/config"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/scheduler"
	"github.com/spore-host/spawn/pkg/teardown"
)

var (
	teardownPlan string
	teardownMode string
	teardownYes  bool
)

var teardownCmd = &cobra.Command{
	Use:   "teardown",
	Short: "Re-check and delete what a 'spawn footprint -o json' report marks deletable",
	Long: `Carry out a teardown plan: a report from 'spawn footprint -o json'.

Every resource is re-read from the account before anything happens to it,
and the delete guard is applied again to what the account says NOW. A resource
is deleted only if it is tagged spore-host:managed-by=spawn, its name is one
spawn's teardown registers, it is not spore.host's own service
(spore-host:role=service), not tagged spore-host:permanent=true, not one of
the two permanent account-setup policies (spawn-instance-boundary and
spawn-user-lifecycle, which only 'spawn setup-account --remove' removes), and
not user data. A resource that only spawn's
name or the old spawn:managed tag matched (ownership foreign since spawn#1658;
'spawn footprint --adopt' tags a reviewed one), and anything another tool owns
(calque, lagotto), is never deleted. Anything in use (a live
instance, an instance profile on one, a security group on a network interface,
a pool with workers, a policy attached to anything teardown does not remove
first) is refused, and what it depends on is skipped: both are left for now,
for a later teardown once nothing uses them, and neither is a failure. Kept
means left for good: not spawn's, spore.host's own service, permanent, user
data, or a CloudFormation stack's. A resource whose re-check cannot read what
may be using it is left too, but its row reads failed and teardown exits
non-zero. Dependents go first: an
instance before its security group and profile, a profile before its role, a
role before its policies.

A spawn-instance-* instance profile whose role is gone is deleted only when no
launch has used it for 24 hours, by the spawn:last-launch tag each launch that
creates or reuses it writes ('spawn schedule create' and 'resume' write it too,
on each profile their params name), and nothing else keeps it: no live instance holds
it and no schedule names it. Inside the 24 hours it is refused, left for now.
One with no spawn:last-launch tag, which an older spawn left, is refused too:
nothing shows that a launch is not reusing it. Right before the delete, its
instances, its role and the profile are read again, and the delete never takes
a role out of it, so IAM refuses it if a launch has put its role back. The
same tag keeps a spawn-instance-* role and profile that both exist: while the
profile's spawn:last-launch is within the 24 hours, both are left for now,
however old they are.

--mode report (the default) re-checks everything and deletes nothing: it says
what reap would do. --mode reap deletes, and needs --yes.

A plan whose footprint is incomplete is refused in either mode, before
anything is read: when a listing failed where what it lists can keep a
resource (a CloudFormation stack and what it made, a role, an instance
profile, an attachment, what an instance uses), the plan cannot see what it
would have to keep. 'spawn footprint' lists those failures under
"Incomplete", and -o json as "gaps". A report with no "gaps", from an older
spawn, is refused too.

This is the human-run path; the reaper's account-idle sweep is the automatic
one. Reap mode runs under the shared-account teardown lease, which keeps
spawn's creators from starting while a teardown deletes. It takes the lease on
every scope it may delete in: the global scope for IAM and other account-wide
resources (its lease is in us-east-1), and each region for what is in it.
While it holds them, a launch, setup or other create in one of those scopes
waits for it, and is refused if the teardown still holds the lease after the
wait. A creator whose identity cannot write the lease table is not held back:
what protects its instances is the re-check right before each delete.

Reap mode does not wait out the reaper's 24-hour grace: running it is the
decision. It never records a scope idle, since only the reaper sees all of
spawn's activity. It claims a scope that is IDLE or that no spawn creator has
marked. It locks one that is ACTIVE but that nothing uses now (no creator
marked it within the hour, and nothing holds it), which takes the lease and
leaves the scope ACTIVE. A lease that went stale (20 minutes without a
heartbeat) is taken over, and the takeover is reported. It refuses, and
deletes nothing, when a scope's lease is held by another teardown or a lock,
when the scope is in use, or when its lease cannot be read. Each lease is
renewed before every delete, and the run stops if one is lost: the reaper
ends a lock or a claim when it sees spawn active there. They are given back
when the run ends, however it ends: a lock is removed with the scope still
ACTIVE. Taking the lease of a scope no creator has marked creates its
region's lifecycle table (spore-host-lifecycle) when the region has none.
Once the leases are given back, reap removes each table it created, unless
an item is in it (another tool's, or a creator's that marked meanwhile). It
never removes one that was there before the run. When that removal is
refused or fails, reap says so and leaves the table; the exit status is the
same. Reap mode never runs in spore.host's infra account.`,
	Example: `  spawn footprint --all-regions -o json > plan.json
  # What would go, re-checked against the account
  spawn teardown --plan plan.json
  # From stdin
  spawn footprint -o json | spawn teardown --plan -`,
	RunE: runTeardown,
}

func init() {
	teardownCmd.Flags().StringVar(&teardownPlan, "plan", "", "The 'spawn footprint -o json' report to carry out, or - for stdin (required)")
	teardownCmd.Flags().StringVar(&teardownMode, "mode", string(footprint.ModeReport), "report (re-check, delete nothing) or reap (delete; needs --yes)")
	teardownCmd.Flags().BoolVarP(&teardownYes, "yes", "y", false, "Confirm --mode reap")
	_ = teardownCmd.MarkFlagRequired("plan")
	rootCmd.AddCommand(teardownCmd)
}

func runTeardown(cmd *cobra.Command, _ []string) error {
	// An interrupt stops the run at its next step, and the leases are still
	// given back (teardownLeaser.giveBack), and the tables the run created
	// closed (teardownLeaser.closeTables), on contexts of their own.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mode, err := teardownModeOf(teardownMode, teardownYes)
	if err != nil {
		return err
	}
	rep, err := readTeardownPlan(cmd.InOrStdin(), teardownPlan)
	if err != nil {
		return err
	}
	client, err := aws.NewClient(ctx)
	if err != nil {
		return fmt.Errorf("initialize AWS client: %w", err)
	}
	account, caller, err := client.GetCallerIdentityInfo(ctx)
	if err != nil {
		return fmt.Errorf("resolve this account (a plan is only carried out in the account it was made for): %w", err)
	}
	refs, refNote := teardownRoleReferences(ctx)
	if refNote != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "note: %s\n", refNote)
	}
	deleter := teardown.New(client.Config(), teardown.Options{Account: account, RoleReferences: refs})
	var leaser *teardownLeaser
	if mode == footprint.ModeReap {
		if leaser, err = newTeardownLeaser(client.Config(), caller, cmd.ErrOrStderr()); err != nil {
			return fmt.Errorf("--mode reap refused, and nothing was deleted: the teardown lease's client: %w", err)
		}
	}
	res, err := executeTeardown(ctx, rep, account, mode, deleter, leaser)
	if res == nil {
		return err
	}
	if spawnOutputFormat == "json" {
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		if jerr := enc.Encode(res); jerr != nil {
			return jerr
		}
	} else {
		renderTeardown(cmd.OutOrStdout(), res)
	}
	return teardownExitError(res, err)
}

// teardownModeOf checks the mode flags: report is the default, and reap needs
// --yes.
func teardownModeOf(mode string, yes bool) (footprint.Mode, error) {
	switch footprint.Mode(mode) {
	case footprint.ModeReport:
		return footprint.ModeReport, nil
	case footprint.ModeReap:
		if !yes {
			return "", errors.New("--mode reap deletes resources; add --yes to confirm (or run --mode report to see what it would delete)")
		}
		return footprint.ModeReap, nil
	}
	return "", fmt.Errorf("--mode %q: want report or reap", mode)
}

// readTeardownPlan reads and checks a footprint report from path, or from in
// for "-". A report whose footprint is incomplete is refused (spawn#1689): a
// listing that failed where its rows can keep a resource (pkg/aws
// FootprintGap: stacks and what they made, roles, profiles, attachments,
// what instances use) leaves the plan blind to what it would have kept, so
// it could delete a dependency of something it cannot see. So is a report
// with no "gaps" key, which a spawn older than this one wrote without
// recording them. The reaper's account-idle sweep holds such a plan the
// same way. Both modes refuse: report mode would show a plan reap may not
// make.
func readTeardownPlan(in io.Reader, path string) (*footprint.Report, error) {
	r := in
	if path != "-" {
		f, err := os.Open(path) //nolint:gosec // the user's own plan file
		if err != nil {
			return nil, fmt.Errorf("read the plan: %w", err)
		}
		defer f.Close()
		r = f
	}
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read the plan: %w", err)
	}
	rep, err := footprint.Decode(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("read the plan: %w", err)
	}
	if err := planComplete(body); err != nil {
		return nil, err
	}
	return rep, nil
}

// planComplete refuses a report whose "gaps" (footprintGapsKey) is missing
// or lists any gap. Nothing has been re-checked or deleted when it does.
func planComplete(body []byte) error {
	var wire struct {
		Gaps *[]aws.FootprintGap `json:"gaps"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return fmt.Errorf("read the plan's gaps: %w", err)
	}
	switch {
	case wire.Gaps == nil:
		return errors.New("the plan does not say whether its footprint is complete: it has no \"gaps\", so it was made by a spawn " +
			"older than this one, which did not record listings that failed. Nothing was re-checked or deleted; run " +
			"'spawn footprint -o json' again with this spawn")
	case len(*wire.Gaps) > 0:
		var why []string
		for _, g := range *wire.Gaps {
			why = append(why, g.Warning)
		}
		return fmt.Errorf("the plan's footprint is incomplete, so it is held: %d listing(s) failed where what they list can keep a "+
			"resource from deletion (a stack and what it made, a role, an instance profile, an attachment, what an instance uses), "+
			"so the plan cannot see what it would have to keep. Nothing was re-checked or deleted. Fix the access or the failure, "+
			"then run 'spawn footprint -o json' again:\n  %s", len(why), strings.Join(why, "\n  "))
	}
	return nil
}

// teardownRoleReferences collects the schedules that name per-task roles, as
// 'spawn cleanup --instance-roles' does. When they cannot be read, the
// references stay uncollected, and no per-task role or profile is deleted.
func teardownRoleReferences(ctx context.Context) (instancerole.References, string) {
	infraCfg, err := spawnconfig.LoadInfraAWSConfig(ctx, scheduler.TableRegion)
	if err != nil {
		return instancerole.References{}, teardownRefsUnreadable(err)
	}
	return collectTeardownRoleReferences(ctx, instancerole.NewScheduleSource(infraCfg))
}

// collectTeardownRoleReferences is teardownRoleReferences' read of src. A
// schedules table that does not exist is read, and names no role (#1795):
// the note says so.
func collectTeardownRoleReferences(ctx context.Context, src instancerole.ReferenceSource) (instancerole.References, string) {
	refs, err := instancerole.CollectReferences(ctx, src)
	if err != nil {
		return instancerole.References{}, teardownRefsUnreadable(err)
	}
	if abs := refs.Absent(); len(abs) > 0 {
		return refs, fmt.Sprintf("read %s: the table does not exist, so no schedule names a spawn-instance-* role "+
			"(if your schedules are in another account, set SPAWN_INFRA_PROFILE to its profile)", strings.Join(abs, ", "))
	}
	return refs, ""
}

func teardownRefsUnreadable(err error) string {
	return fmt.Sprintf("the schedules that may name spawn-instance-* roles could not be read, so none of those roles "+
		"or profiles is deleted (they are in spawn's infra account; set SPAWN_INFRA_PROFILE to its profile, or to \"\" if it is this account): %v", err)
}

// executeTeardown checks rep against the account it is carried out in, and
// runs it: footprint.NewPlan with spawn's patterns, then footprint.Execute,
// which records what is in use refused, with why (teardown.InUse). Report
// mode takes no lease, and leaser may be nil. Reap mode runs under the
// teardown lease of every scope it may delete in (teardown_lease.go), taken
// before anything is deleted and given back however the run ends; when one
// cannot be taken it refuses, a *leaseRefusedError, with nothing deleted.
// After the give-back it closes each lifecycle table the run created, when
// nothing is in it; a close that fails is a note, never an error.
func executeTeardown(ctx context.Context, rep *footprint.Report, account string, mode footprint.Mode, deleter footprint.Deleter, leaser *teardownLeaser) (res *footprint.Result, err error) {
	switch {
	case rep.Tool != fs.Tool:
		return nil, fmt.Errorf("the plan is %s's footprint, not spawn's; run '%s teardown' instead", rep.Tool, rep.Tool)
	case rep.Account != account:
		return nil, fmt.Errorf("the plan was made for account %q and this is %q; run 'spawn footprint -o json' here", rep.Account, account)
	case mode == footprint.ModeReap && (account == "" || account == fs.InfraAccountID):
		return nil, fmt.Errorf("refusing to reap in account %q: spore.host's infra account, or one that could not be identified, "+
			"holds spore.host's own service, which shares spawn's tags", account)
	}
	plan, err := footprint.NewPlan(fs.Tool, fs.Patterns, rep.Resources)
	if err != nil {
		return nil, fmt.Errorf("order the plan: %w", err)
	}
	if mode != footprint.ModeReap {
		return footprint.Execute(ctx, plan, mode, deleter, nil)
	}
	scopes := teardownScopes(plan)
	if len(scopes) == 0 {
		// Nothing the guard lets through: every row is kept, refused or
		// skipped as planned, unread, in either mode, so no lease is needed
		// and none is taken. Execute's reap mode wants one, so the run is
		// report's, which here deletes and reads exactly what reap would.
		res, err := footprint.Execute(ctx, plan, footprint.ModeReport, deleter, nil)
		if res != nil {
			res.Mode = footprint.ModeReap
		}
		return res, err
	}
	// Registered first, so it runs last: once every lease is given back,
	// whether take refused or the run ended, each lifecycle table this run
	// created is closed if nothing is in it. It only ever notes.
	defer leaser.closeTables(ctx)
	leases, err := leaser.take(ctx, scopes)
	if err != nil {
		return nil, err
	}
	defer func() {
		if gerr := leaser.giveBack(ctx, leases); gerr != nil {
			err = errors.Join(err, gerr)
		}
	}()
	return leases.execute(ctx, plan, deleter)
}

// renderTeardown prints what Execute did, one line per resource.
func renderTeardown(w io.Writer, res *footprint.Result) {
	verb := "would delete"
	if res.Mode == footprint.ModeReap {
		verb = "deleted"
	}
	n := res.Count(footprint.OutcomeWouldDelete) + res.Count(footprint.OutcomeDeleted)
	fmt.Fprintf(w, "spawn teardown --mode %s: %s %d of %d; kept %d, refused %d, skipped %d, already gone %d, failed %d\n\n",
		res.Mode, verb, n, len(res.Actions), res.Count(footprint.OutcomeKept), res.Count(footprint.OutcomeRefused),
		res.Count(footprint.OutcomeSkipped), res.Count(footprint.OutcomeGone), res.Count(footprint.OutcomeFailed))
	tw := newTableWriter(w)
	fmt.Fprintf(tw, "  OUTCOME\tTYPE\tNAME\tWHY\n")
	for _, a := range res.Actions {
		why := a.Reason
		if a.Err != nil {
			why = a.Err.Error()
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", a.Outcome, a.Type, a.Name, why)
	}
	tw.Flush()
	if res.Mode == footprint.ModeReport {
		fmt.Fprintf(w, "\nNothing was deleted. --mode reap --yes deletes the would-delete rows, re-checking each first.\n")
	}
}

// teardownExitError is the command's error: each failed or stopped step's, a
// lost lease, and a lease that could not be given back. A step refused as in
// use (teardown.InUse, a footprint.RefusalError) has none: that is the
// teardown working as meant.
func teardownExitError(res *footprint.Result, err error) error {
	if err == nil {
		return nil
	}
	var real []error
	for _, a := range res.Actions {
		if a.Err != nil {
			real = append(real, a.Err)
		}
	}
	if errors.Is(err, lifecycle.ErrLeaseLost) {
		real = append(real, lifecycle.ErrLeaseLost)
	}
	var notGivenBack *leaseGiveBackError
	if errors.As(err, &notGivenBack) {
		real = append(real, notGivenBack)
	}
	if len(real) == 0 {
		return nil
	}
	return fmt.Errorf("teardown: %w", errors.Join(real...))
}
