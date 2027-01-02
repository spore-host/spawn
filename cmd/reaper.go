package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/tags"
	spawnaws "github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/reaperconfig"
	"github.com/spore-host/spawn/pkg/reaperdeploy"
)

var (
	reaperRegion   string
	reaperVersion  string
	reaperArtifact string
	reaperBucket   string
	reaperSchedule string
	reaperRegions  string
	reaperYes      bool

	reaperSpotRequests string
	reaperNetResources string
	reaperElasticIPs   string
	reaperInstRoles    string
	reaperPoolQueues   string
	reaperSchedParams  string
	reaperLaunchCfgs   string
	reaperAccountIdle  string
	reaperCalqueIdle   string
	reaperIdleGrace    string
	reaperSelfRemoval  string
	reaperTTLGrace     string
	reaperEmptyBuckets string
	reaperMaxAge       string
	reaperNotifyURL    string
	reaperLogRetention int32
	reaperKeepLogs     bool

	reaperKeepArtifacts  bool
	reaperForceArtifacts bool
	reaperIfIdleFor      time.Duration
)

var reaperCmd = &cobra.Command{
	Use:   "reaper",
	Short: "Manage the out-of-band TTL reaper in your own AWS account",
	Long: `Run spawn's TTL reaper inside your own AWS account.

The reaper is the backstop for what spored cannot do. spored enforces TTL, idle and
cost from INSIDE each instance — so it cannot act on an instance that is stopped, it
cannot delete a filesystem that outlives its instance, and it enforces nothing at all
if it dies. "Everything dies eventually" holds in two layers, and this is the second.

spawn's own deployment of the reaper lives in the spore.host infra account and reaches
into each launching account by assuming a role there. That requires your account to
trust an external principal, which many organizations forbid outright — so for those
accounts the reaper was simply unavailable, and nothing reclaimed a stopped instance
past its TTL or an orphaned filesystem.

These commands deploy the same reaper in your account, scanning only your account. It
assumes nothing and trusts nothing but Lambda.

It deploys UNARMED (dry-run): the schedule runs and logs what it WOULD reclaim, and
touches nothing, until you run 'spawn reaper arm'. Read a cycle of those logs first —
the reaper terminates instances, and that is not reversible.

  spawn doctor                 # does anything cover this account today?
  spawn reaper deploy          # install it, unarmed
  spawn reaper status          # deployed? armed? on what schedule? covered anyway?
  spawn reaper arm             # start actually reclaiming
  spawn reaper teardown        # remove it

Versioning: the CLI and a deployed reaper are INDEPENDENT. Upgrading spawn does
not touch a reaper already in an account, and 'spawn reaper deploy' installs the
artifact for whichever version it is asked for. So a deployed reaper can be older
than the CLI talking to it — 'spawn reaper status' prints both and says so when
they differ. Nothing breaks when they do; an older reaper still reaps. Bring them
together by re-running 'spawn reaper deploy' (spawn#654).`,
	SilenceUsage: true,
}

var reaperDeployCmd = &cobra.Command{
	Use:   "deploy",
	Short: "Deploy the TTL reaper into this AWS account (unarmed)",
	Long: `Create the reaper's execution role, upload its Lambda artifact to a bucket in
this account, create its log group with a retention (30 days by default), create
the function, and put it on a schedule. A second rule in this region invokes it
when EC2 reports an instance terminated, so a launch Elastic IP is released at
once rather than on the next sweep; other scanned regions rely on the sweep.

Deploys with dry-run ON. Nothing is reclaimed until 'spawn reaper arm'.

The artifact comes from the spawn GitHub Release matching --version (default: this
binary's version). --artifact overrides that with a local path or an explicit URL, for
mirrored or air-gapped environments.

Re-running it upgrades an existing reaper in place and keeps its settings: the
armed state, the scanned regions and every other REAPER_* variable stay as they
are unless a flag here sets them. --spot-requests, --net-resources, --max-age and
--notify-url set the matching variable; pass an empty value ("") to remove one
and return the reaper to its default. The notify URL is never printed; pass "-"
to read it from stdin instead of the command line.`,
	SilenceUsage: true,
	RunE:         runReaperDeploy,
}

var reaperArmCmd = &cobra.Command{
	Use:          "arm",
	Short:        "Let the deployed reaper actually terminate expired instances",
	SilenceUsage: true,
	RunE:         runReaperArm,
}

var reaperStatusCmd = &cobra.Command{
	Use:          "status",
	Short:        "Report whether the reaper is deployed here, and whether it is armed",
	SilenceUsage: true,
	RunE:         runReaperStatus,
}

var reaperTeardownCmd = &cobra.Command{
	Use:   "teardown",
	Short: "Remove the reaper from this account, including its artifact bucket",
	Long: `Remove the reaper from this account: the schedule, the terminated-instance
rule, the Lambda, its role, its CloudWatch log group, and the S3 bucket holding
its artifact. --keep-logs leaves the
log group, which is the only record of what the reaper did.

The bucket used to be left behind deliberately (#653). Under "leave no trace"
that is wrong — an idle reaper that tidied everything except a bucket has left a
trace while reporting that it has not.

The original concern is answered rather than overruled. The bucket is removed
only when it is tagged spore-host:managed-by=spawn (and not
spore-host:role=service) AND contains nothing outside ttl-reaper/; a bucket that fails either check is reported and kept,
with --force-artifacts to override. A bucket a deploy before v0.168.0 made
carries only spawn:managed=true, which is no claim of spawn's (spawn#1658):
'spawn footprint --adopt' tags it once you have reviewed it. So the liberty is only taken over a bucket that is
provably spawn's and holds only spawn's artifacts.

The bucket is the one deploy used. Deploy records it on the function
(spawn:artifact-bucket); --bucket overrides that, and is needed for a reaper
deployed with --bucket by a spawn older than that record.`,
	SilenceUsage: true,
	RunE:         runReaperTeardown,
}

func init() {
	rootCmd.AddCommand(reaperCmd)
	reaperCmd.AddCommand(reaperDeployCmd, reaperArmCmd, reaperStatusCmd, reaperTeardownCmd)

	reaperCmd.PersistentFlags().StringVar(&reaperRegion, "region", "", "AWS region to operate in (default: resolved region)")

	registerReaperDeployFlags(reaperDeployCmd.Flags())

	reaperArmCmd.Flags().BoolVar(&reaperYes, "yes", false, "Skip the confirmation prompt")

	reaperTeardownCmd.Flags().StringVar(&reaperBucket, "bucket", "",
		"Artifact bucket to remove (default: the one recorded on the function at deploy time, else spawn-reaper-artifacts-<account>-<region>)")
	reaperTeardownCmd.Flags().BoolVar(&reaperKeepLogs, "keep-logs", false,
		"Leave the reaper's CloudWatch log group in place (it is removed by default)")
	reaperTeardownCmd.Flags().BoolVar(&reaperKeepArtifacts, "keep-artifacts", false,
		"Leave the artifact bucket in place (it is removed by default)")
	reaperTeardownCmd.Flags().DurationVar(&reaperIfIdleFor, "if-idle-for", 0,
		"Only tear down if nothing spawn manages has been active in this account for at least this long, by the reaper's lifecycle verdict, and at most the reaper's account-idle grace (24h unless deployed with --account-idle-grace) and 720h; otherwise report and exit 0")
	reaperTeardownCmd.Flags().BoolVar(&reaperForceArtifacts, "force-artifacts", false,
		"Remove the artifact bucket even if it is not tagged spore-host:managed-by=spawn (for buckets created before the tag existed, v0.168.0)")
}

// registerReaperDeployFlags is split out so a test can bind the same flags to a
// fresh FlagSet and parse a real command line.
func registerReaperDeployFlags(fs *pflag.FlagSet) {
	fs.StringVar(&reaperVersion, "version", "", "spawn release to take the reaper artifact from (default: this binary's version)")
	fs.StringVar(&reaperArtifact, "artifact", "", "Use this Lambda zip instead of downloading a release asset (local path or URL)")
	fs.StringVar(&reaperBucket, "bucket", "", "S3 bucket in THIS account to hold the artifact (default: spawn-reaper-artifacts-<account>-<region>)")
	fs.StringVar(&reaperSchedule, "schedule", "", "EventBridge schedule expression (default: keep the existing reaper's; "+reaperdeploy.DefaultSchedule+" for a new one)")
	fs.StringVar(&reaperRegions, "regions", "", "Comma-separated regions for the reaper to scan (default: keep the existing reaper's; the deploy region for a new one)")
	fs.Int32Var(&reaperLogRetention, "log-retention-days", 0,
		"Days CloudWatch keeps the reaper's logs, a value CloudWatch accepts: 1, 3, 5, 7, 14, 30, 60, 90, ... (default: keep the existing reaper's; 30 for a new one). Below 30, 'teardown --if-idle-for' can see at most that much history")
	fs.StringVar(&reaperSpotRequests, "spot-requests", "",
		"Orphaned Spot-request sweep, REAPER_SPOT_REQUESTS: "+strings.Join(reaperconfig.Modes(), "|")+" (default: keep; the reaper's default is report)")
	fs.StringVar(&reaperNetResources, "net-resources", "",
		"Network-resource sweep, REAPER_NET_RESOURCES: "+strings.Join(reaperconfig.Modes(), "|")+" (default: keep; the reaper's default is report)")
	fs.StringVar(&reaperElasticIPs, "elastic-ips", "",
		"Orphaned launch Elastic IP sweep, REAPER_ELASTIC_IPS: "+strings.Join(reaperconfig.Modes(), "|")+" (default: keep; the reaper's default is reap, or off when REAPER_NET_RESOURCES=off)")
	fs.StringVar(&reaperInstRoles, "instance-roles", "",
		"Unused per-task spawn-instance-* IAM role sweep, REAPER_INSTANCE_ROLES: "+strings.Join(reaperconfig.Modes(), "|")+" (default: keep; the reaper's default is report)")
	fs.StringVar(&reaperPoolQueues, "pool-queues", "",
		"Abandoned pool SQS queue and staged-spec sweep, REAPER_POOL_QUEUES: "+strings.Join(reaperconfig.Modes(), "|")+" (default: keep; the reaper's default is report)")
	fs.StringVar(&reaperSchedParams, "schedule-params", "",
		"Orphaned schedule params sweep (spawn-schedules-*/schedules/<id>/params.yaml with no schedule record, 30 days old), REAPER_SCHEDULE_PARAMS: "+strings.Join(reaperconfig.Modes(), "|")+" (default: keep; the reaper's default is report)")
	fs.StringVar(&reaperLaunchCfgs, "launch-configs", "",
		"Unreferenced launch config object sweep (spawn-staging-*/launch-config/config-<sha256>.json no instance or Spot request names, a day old), REAPER_LAUNCH_CONFIGS: "+strings.Join(reaperconfig.Modes(), "|")+" (default: keep; the reaper's default is report)")
	fs.StringVar(&reaperAccountIdle, "account-idle", "",
		"Account-idle sweep (judges this account idle from every activity signal and, after the grace, logs the teardown it would do; reap deletes spawn's footprint, never the boundary, permanent or service resources, volumes, AMIs, snapshots or results), REAPER_ACCOUNT_IDLE: "+strings.Join(reaperconfig.Modes(), "|")+" (default: keep; the reaper's default is report; a reap set before reap deleted is not kept unasked: the deploy is refused until you pass reap or report)")
	fs.StringVar(&reaperCalqueIdle, "calque-idle", "",
		"calque's part of the account-idle sweep (judges calque idle on its own lease item and, after the grace, logs the teardown of calque's footprint; reap deletes calque's queues, worker roles and instance profiles and calque-nfs-sg, never its instances, AMIs, snapshots or S3 objects; acts only while the account-idle sweep is not off), REAPER_CALQUE_IDLE: "+strings.Join(reaperconfig.CalqueModes(), "|")+" (default: keep; the reaper's default is report; calque has no off of its own: --account-idle off turns the sweep off, calque's part with it; a reap no deploy confirmed is not kept unasked: the deploy is refused until you pass reap or report)")
	fs.StringVar(&reaperIdleGrace, "account-idle-grace", "",
		"How long nothing spawn manages may be active before the account-idle sweep reports (or reaps) the teardown, REAPER_ACCOUNT_IDLE_GRACE, e.g. 24h or 30d; also the longest 'teardown --if-idle-for' can wait for (default: keep; the reaper's default is "+shortDuration(reaperconfig.DefaultAccountIdleGrace)+")")
	fs.StringVar(&reaperSelfRemoval, "self-removal", "",
		"The reaper's removal of itself once every scope it scans has been idle past the account-idle grace and reaped (report logs the plan; reap deletes its artifact bucket, then creates one-shot jobs that delete its function, role and log group, then deletes its rules and invoke permissions; reap acts only while --account-idle reap deletes spawn's footprint and the reaper is armed, and reports otherwise), REAPER_SELF_REMOVAL: "+strings.Join(reaperconfig.Modes(), "|")+" (default: keep; the reaper's default is report; --account-idle reap does not arm it; a reap set before reap removed the reaper is not kept unasked: the deploy is refused until you pass reap or report)")
	fs.StringVar(&reaperEmptyBuckets, "empty-buckets", "",
		"Empty spawn-staging/spawn-results bucket sweep, REAPER_EMPTY_BUCKETS: "+strings.Join(reaperconfig.Modes(), "|")+" (default: keep; the reaper's default is report)")
	fs.StringVar(&reaperTTLGrace, "ttl-grace", "",
		"How long past its TTL deadline a running instance whose spored still checks in is left for spored to end itself, REAPER_TTL_GRACE, 0 to "+shortDuration(reaperconfig.MaxTTLGrace)+" (default: keep; the reaper's default is "+shortDuration(reaperconfig.DefaultTTLGrace)+")")
	fs.StringVar(&reaperMaxAge, "max-age", "",
		"Max-age ceiling, REAPER_MAX_AGE, e.g. 336h or 14d (default: keep; the reaper's default is 7d)")
	fs.StringVar(&reaperNotifyURL, "notify-url", "",
		"URL the reaper POSTs notifications to, REAPER_NOTIFY_URL; never printed. \"-\" reads it from stdin (default: keep)")
}

// newReaperDeployer builds a Deployer and resolves account/region. Split out so each
// command shares one construction path.
func newReaperDeployer(ctx context.Context) (*reaperdeploy.Deployer, string, string, error) {
	d, account, region, _, err := newReaperDeployerWithConfig(ctx)
	return d, account, region, err
}

// newReaperDeployerWithConfig is a seam so status/teardown can be tested with
// fake clients.
var newReaperDeployerWithConfig = func(ctx context.Context) (*reaperdeploy.Deployer, string, string, sdkaws.Config, error) {
	client, err := spawnaws.NewClientWithRegion(ctx, reaperRegion)
	if err != nil {
		return nil, "", "", sdkaws.Config{}, fmt.Errorf("initialize AWS client: %w", err)
	}
	region := client.Config().Region
	if region == "" {
		return nil, "", "", sdkaws.Config{}, fmt.Errorf("no region resolved; pass --region or set AWS_REGION")
	}
	accountID, _, err := client.GetCallerIdentityInfo(ctx)
	if err != nil {
		return nil, "", "", sdkaws.Config{}, fmt.Errorf("resolve account: %w", err)
	}
	return reaperdeploy.New(client.Config()), accountID, region, client.Config(), nil
}

// reaperCoverage is a seam over aws.DetectReaperCoverage — the same probe
// `spawn doctor` uses — so status can be tested without AWS.
var reaperCoverage = spawnaws.DetectReaperCoverage

func runReaperDeploy(cmd *cobra.Command, _ []string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	d, account, region, err := newReaperDeployer(ctx)
	if err != nil {
		return err
	}

	ver := reaperVersion
	if ver == "" {
		ver = version()
	}
	opts, err := reaperDeployOptions(cmd.Flags(), account, region, ver, os.Stdin)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Deploying the TTL reaper into account %s (%s)\n", account, region)

	res, err := d.Deploy(ctx, opts)
	if err != nil {
		return err
	}
	for _, a := range res.Actions {
		fmt.Fprintf(out, "  + %s\n", a)
	}

	writeReaperDeployState(out, res.DryRun, region)
	return nil
}

// reaperDeployFlags maps each settable REAPER_* variable to its flag.
var reaperDeployFlags = map[string]struct {
	flag string
	val  *string
}{
	reaperconfig.EnvSpotRequests:     {"spot-requests", &reaperSpotRequests},
	reaperconfig.EnvNetResources:     {"net-resources", &reaperNetResources},
	reaperconfig.EnvElasticIPs:       {"elastic-ips", &reaperElasticIPs},
	reaperconfig.EnvMaxAge:           {"max-age", &reaperMaxAge},
	reaperconfig.EnvTTLGrace:         {"ttl-grace", &reaperTTLGrace},
	reaperconfig.EnvEmptyBuckets:     {"empty-buckets", &reaperEmptyBuckets},
	reaperconfig.EnvInstanceRoles:    {"instance-roles", &reaperInstRoles},
	reaperconfig.EnvPoolQueues:       {"pool-queues", &reaperPoolQueues},
	reaperconfig.EnvScheduleParams:   {"schedule-params", &reaperSchedParams},
	reaperconfig.EnvLaunchConfigs:    {"launch-configs", &reaperLaunchCfgs},
	reaperconfig.EnvAccountIdle:      {"account-idle", &reaperAccountIdle},
	reaperconfig.EnvCalqueIdle:       {"calque-idle", &reaperCalqueIdle},
	reaperconfig.EnvAccountIdleGrace: {"account-idle-grace", &reaperIdleGrace},
	reaperconfig.EnvSelfRemoval:      {"self-removal", &reaperSelfRemoval},
	reaperconfig.EnvNotifyURL:        {"notify-url", &reaperNotifyURL},
}

// reaperDeployOptions turns the flags into deploy options. Only flags the user
// actually passed become settings, so a re-deploy without them keeps whatever
// the existing reaper has (#1154). The same goes for --regions: omitted means
// "keep", and the deploy region is only a default for a reaper that has none.
func reaperDeployOptions(fs *pflag.FlagSet, account, region, ver string, stdin io.Reader) (reaperdeploy.Options, error) {
	opts := reaperdeploy.Options{
		AccountID:      account,
		Region:         region,
		Version:        ver,
		Artifact:       reaperArtifact,
		Bucket:         reaperBucket,
		Schedule:       reaperSchedule,
		Regions:        reaperRegions,
		DefaultRegions: region,

		LogRetentionDays: reaperLogRetention,
	}
	for env, f := range reaperDeployFlags {
		if !fs.Changed(f.flag) {
			continue
		}
		v := *f.val
		if env == reaperconfig.EnvNotifyURL && v == "-" {
			line, err := readSecretLine(stdin)
			if err != nil {
				return opts, fmt.Errorf("--notify-url -: %w", err)
			}
			v = line
		}
		// reaperconfig's errors never contain a secret's value.
		if err := reaperconfig.Validate(env, v); err != nil {
			return opts, fmt.Errorf("--%s: %w", f.flag, err)
		}
		if opts.Settings == nil {
			opts.Settings = map[string]string{}
		}
		opts.Settings[env] = v
	}
	return opts, nil
}

// readSecretLine reads one line, so a secret need not appear on the command
// line (and so in shell history and the process list).
func readSecretLine(in io.Reader) (string, error) {
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return "", errors.New("nothing on stdin")
	}
	return line, nil
}

// writeReaperDeployState says whether the deployed reaper is armed. A redeploy
// keeps an existing reaper's state, so an armed one must not be told it is in
// dry run and needs arming (#1086).
func writeReaperDeployState(out io.Writer, dryRun bool, region string) {
	if !dryRun {
		fmt.Fprintf(out, "\n✅ ARMED: kept armed from the existing deployment; it reclaims expired resources.\n")
		fmt.Fprintf(out, "   Watch a cycle: aws logs tail /aws/lambda/%s --follow --region %s\n", reaperdeploy.FunctionName, region)
		return
	}
	fmt.Fprintf(out, "\n⚠️  DRY RUN: it will log what it WOULD reclaim and touch nothing.\n")
	fmt.Fprintf(out, "   Read a cycle, then arm it:\n")
	fmt.Fprintf(out, "     aws logs tail /aws/lambda/%s --follow --region %s\n", reaperdeploy.FunctionName, region)
	fmt.Fprintf(out, "     spawn reaper arm\n")
	fmt.Fprintf(out, "\n   'spawn doctor' should now report this account as covered.\n")
}

func runReaperArm(cmd *cobra.Command, _ []string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	d, account, region, err := newReaperDeployer(ctx)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()

	if !reaperYes {
		fmt.Fprintf(out, "%s\n\n", reaperdeploy.ArmWarning(account, region))
		if !confirmReaperArm(os.Stdin, out) {
			return newAborted("aborted: the reaper stays in dry-run")
		}
	}
	if err := d.Arm(ctx); err != nil {
		return err
	}
	fmt.Fprintf(out, "Armed. The reaper will reclaim expired spawn-managed resources in %s from its next run.\n", account)
	return nil
}

func runReaperStatus(cmd *cobra.Command, _ []string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	d, account, region, cfg, err := newReaperDeployerWithConfig(ctx)
	if err != nil {
		return err
	}
	info, err := d.Inspect(ctx)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	// No reaper of our own here is not the same as no reaper: the template
	// reaper, one in another region, or a member role for a central one may
	// cover this account. Ask the probe doctor uses before saying NOT DEPLOYED
	// (#1157).
	var coverage *spawnaws.ReaperCoverage
	if !info.Deployed {
		c := reaperCoverage(ctx, cfg)
		coverage = &c
	}
	fmt.Fprint(out, renderReaperStatusWithCoverage(info, account, region, coverage))

	// Idleness last, and only when something is actually deployed: "this reaper
	// has had nothing to do" is meaningless for an account that has none
	// (spawn#772).
	//
	// Best-effort — a log group that cannot be read must not turn a working
	// status report into an error. IdlenessAdvice says "could not tell" rather
	// than implying idleness, which matters because this is the line someone
	// would act on by deleting things.
	if info.Deployed {
		if msg := reaperdeploy.IdlenessAdvice(d.DetectIdleness(ctx, time.Now()), time.Now()); msg != "" {
			fmt.Fprintf(out, "\n%s\n", msg)
		}
	}
	return nil
}

// renderReaperStatus is pure, so the output contract is testable.
func renderReaperStatus(info reaperdeploy.Info, account, region string) string {
	return renderReaperStatusWithCoverage(info, account, region, nil)
}

// renderReaperStatusWithCoverage adds the coverage verdict for an account
// with no `spawn reaper deploy` reaper. nil means coverage was not checked.
func renderReaperStatusWithCoverage(info reaperdeploy.Info, account, region string, coverage *spawnaws.ReaperCoverage) string {
	return renderReaperStatusWithCLI(info, account, region, version(), coverage)
}

// renderReaperStatusWithCLI takes the CLI version explicitly so the skew wording
// is testable without depending on how this binary was built (spawn#654).
func renderReaperStatusWithCLI(info reaperdeploy.Info, account, region, cliVersion string, coverage *spawnaws.ReaperCoverage) string {
	var b strings.Builder
	fmt.Fprintf(&b, "TTL reaper in account %s (%s)\n", account, region)
	if !info.Deployed {
		switch {
		case coverage != nil && coverage.Covered:
			// Covered by something other than `spawn reaper deploy` — the
			// template reaper, a reaper in another region, or a member role.
			// Saying NOT DEPLOYED here contradicted `spawn doctor` (#1157).
			fmt.Fprintf(&b, "  No reaper from 'spawn reaper deploy' (%s) in this region, but this\n", reaperdeploy.FunctionName)
			fmt.Fprintf(&b, "  account is COVERED: %s.\n", coverage.How)
			fmt.Fprintf(&b, "  Nothing to deploy. 'spawn doctor' reports the same verdict.\n")
		case coverage != nil && !coverage.Determined:
			fmt.Fprintf(&b, "  No reaper from 'spawn reaper deploy' (%s) in this region, and whether\n", reaperdeploy.FunctionName)
			fmt.Fprintf(&b, "  another one covers this account could not be determined (%s).\n", coverage.Why)
			fmt.Fprintf(&b, "  If nothing does, deploy one:\n")
			fmt.Fprintf(&b, "    spawn reaper deploy\n")
		default:
			fmt.Fprintf(&b, "  NOT DEPLOYED — nothing out-of-band reclaims expired instances or orphaned\n")
			fmt.Fprintf(&b, "  filesystems here. spored still enforces TTL from inside each instance, but it\n")
			fmt.Fprintf(&b, "  cannot act on a stopped instance and does nothing if it dies.\n")
			if coverage != nil && coverage.How != "" {
				fmt.Fprintf(&b, "  Found, but not scanning %s: %s.\n", region, coverage.How)
			}
			fmt.Fprintf(&b, "    spawn reaper deploy\n")
		}
		return b.String()
	}
	fmt.Fprintf(&b, "  Function:  %s\n", reaperdeploy.FunctionName)
	// Version, plus how it relates to THIS CLI. The two are deployed
	// independently and nothing synchronises them, so skew is the normal state
	// and worth surfacing rather than leaving to be discovered (spawn#654).
	skew := compareReaperVersion(info.Version, cliVersion)
	if info.Version != "" {
		fmt.Fprintf(&b, "  Version:   %s\n", info.Version)
	} else {
		fmt.Fprintf(&b, "  Version:   unknown\n")
	}
	b.WriteString(renderReaperSkew(skew))
	if info.Armed {
		fmt.Fprintf(&b, "  State:     ARMED — it reclaims expired spawn-managed resources\n")
	} else {
		fmt.Fprintf(&b, "  State:     DRY RUN — it logs what it would reclaim and touches nothing\n")
		fmt.Fprintf(&b, "               arm it with: spawn reaper arm\n")
	}
	if info.Schedule != "" {
		state := "enabled"
		if !info.RuleEnabled {
			// A disabled rule means the reaper never runs, armed or not — worth
			// saying, because "armed" alone would read as protected.
			state = "DISABLED — it will not run"
		}
		fmt.Fprintf(&b, "  Schedule:  %s (%s)\n", info.Schedule, state)
	} else {
		fmt.Fprintf(&b, "  Schedule:  none found — the function exists but nothing invokes it\n")
	}
	if info.Regions != "" {
		fmt.Fprintf(&b, "  Scanning:  %s\n", info.Regions)
	}
	// #1287: whether a terminated instance's launch Elastic IP is released at
	// once or waits for the next sweep.
	if info.InstanceEvents {
		fmt.Fprintf(&b, "  Events:    terminated instances here release their launch Elastic IP at once\n")
	} else {
		fmt.Fprintf(&b, "  Events:    none — launch Elastic IPs wait for the sweep; spawn reaper deploy adds the rule\n")
	}
	return b.String()
}

func runReaperTeardown(cmd *cobra.Command, _ []string) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	// Refused before any AWS call: idleness is measured within the log window,
	// so a longer --if-idle-for could never fire and would no-op forever (#1215).
	if err := checkIfIdleFor(reaperIfIdleFor); err != nil {
		return err
	}
	d, account, region, err := reaperTeardownDeployer(ctx)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()

	// --if-idle-for exists so removal can be SCHEDULED without the Lambda being
	// able to delete things (spawn#772).
	//
	// The obvious reading of "self-remove" is a reaper that deletes itself when
	// idle. That needs lambda:DeleteFunction, iam:DeleteRole, events:DeleteRule
	// and s3:DeleteBucket added to the 11 EC2/FSx/SSM actions it has today — and
	// #613's audit of the in-account reaper is quotable because the policy is
	// minimal, in an account whose organization forbids external trust. Granting a
	// scheduled function iam:DeleteRole to save a human one command is the wrong
	// trade.
	//
	// So the capability lives here, under the caller's own credentials, which
	// already carry those permissions. Put it in a cron if you want it automatic.
	if reaperIfIdleFor > 0 {
		lr, lerr := reaperTeardownLease(ctx)
		if why := d.IdleTeardownRefusal(ctx, lr, lerr, region, reaperIfIdleFor, time.Now()); why != "" {
			// A scheduled no-op, not a failure: exit 0.
			fmt.Fprintf(out, "Not tearing down: %s.\n", why)
			return nil
		}
		fmt.Fprintf(out, "Idle for at least %s — tearing down.\n", reaperIfIdleFor)
	}

	// The artifact bucket is whatever deploy used: --bucket here, else the
	// bucket the function was tagged with at deploy time, else the default.
	// Teardown used to assume the default, so a reaper deployed with --bucket
	// left its bucket behind while reporting a clean teardown (#1157).
	bucket := reaperTeardownBucket(ctx, cmd.Flags(), d, account, region)
	// spawn's residue marker (spore-host/libs#118), read before the
	// teardown: a self-removal that committed wrote it, naming the residue
	// this teardown removes. Cleared after, only as read.
	marker, hasMarker := readResidueMarker(ctx, out)
	removed, err := d.Teardown(ctx, reaperdeploy.TeardownOptions{
		Bucket:         bucket,
		KeepArtifacts:  reaperKeepArtifacts,
		ForceArtifacts: reaperForceArtifacts,
		KeepLogs:       reaperKeepLogs,
	})
	removed = clearResidueMarker(ctx, out, marker, hasMarker && err == nil, removed, account, region)
	for _, r := range removed {
		fmt.Fprintf(out, "  - %s\n", r)
	}
	if err != nil {
		return err
	}
	if len(removed) == 0 {
		fmt.Fprintf(out, "Nothing to remove in account %s (%s).\n", account, region)
		return nil
	}
	fmt.Fprintf(out, "\nNothing out-of-band reclaims resources in this account now — 'spawn doctor' will say so.\n")
	return nil
}

// residueMarkerRead is spawn's residue marker as read before a teardown.
type residueMarkerRead struct {
	m reaperdeploy.ResidueMarker
	r lifecycle.Residue
}

// readResidueMarker reads spawn's residue marker with the caller's
// credentials. A failed read is noted and the teardown goes on: the marker,
// if any, is then left for spawn's last mile.
func readResidueMarker(ctx context.Context, out io.Writer) (residueMarkerRead, bool) {
	m, err := reaperTeardownResidue(ctx)
	if err != nil {
		fmt.Fprintf(out, "Not reading spawn's residue marker (spore-host/libs#118): %v\n", err)
		return residueMarkerRead{}, false
	}
	r, ok, err := m.GetResidue(ctx, tags.ToolSpawn)
	if err != nil {
		fmt.Fprintf(out, "Not reading spawn's residue marker (spore-host/libs#118): %v\n", err)
		return residueMarkerRead{}, false
	}
	return residueMarkerRead{m: m, r: r}, ok
}

// clearResidueMarker clears spawn's residue marker, as read before the
// teardown, after a teardown (do: one that removed everything it set out
// to, with a marker read) that left none of the self-removal's residue, and
// returns the teardown's list with what it did appended. A marker it cannot
// clear is left, with a note: it keeps the us-east-1 lifecycle table, which
// costs nothing, and spawn's last mile clears it.
func clearResidueMarker(ctx context.Context, out io.Writer, marker residueMarkerRead, do bool, removed []string, account, region string) []string {
	if !do || leftAnyResidue(removed) {
		return removed
	}
	line, err := reaperdeploy.ClearResidueAfterTeardown(ctx, marker.m, marker.r, account, region)
	if err != nil {
		fmt.Fprintf(out, "Could not clear spawn's residue marker: %v. It keeps the us-east-1 lifecycle table, which costs nothing; spawn's last mile clears it.\n", err)
		return removed
	}
	return append(removed, line)
}

// leftAnyResidue reports whether a teardown's list says it left part of the
// self-removal's residue (the schedule group, with no Scheduler client).
func leftAnyResidue(removed []string) bool {
	for _, r := range removed {
		if strings.HasPrefix(r, "left schedule group ") {
			return true
		}
	}
	return false
}

// reaperTeardownResidue is the residue marker's client over the caller's
// credentials; a seam for tests.
var reaperTeardownResidue = func(ctx context.Context) (reaperdeploy.ResidueMarker, error) {
	client, err := spawnaws.NewClientWithRegion(ctx, reaperRegion)
	if err != nil {
		return nil, err
	}
	return reaperdeploy.NewResidueMarker(client.Config())
}

// reaperTeardownBucket picks the artifact bucket teardown removes.
func reaperTeardownBucket(ctx context.Context, fs *pflag.FlagSet, d *reaperdeploy.Deployer, account, region string) string {
	if fs.Changed("bucket") && strings.TrimSpace(reaperBucket) != "" {
		return strings.TrimSpace(reaperBucket)
	}
	if info, err := d.Inspect(ctx); err == nil && info.ArtifactBucket != "" {
		return info.ArtifactBucket
	}
	return reaperdeploy.DefaultBucketName(account, region)
}

// reaperTeardownDeployer is newReaperDeployer, as a seam so a test can count
// whether teardown reached AWS.
var reaperTeardownDeployer = newReaperDeployer

// reaperTeardownLease is the lifecycle client --if-idle-for reads the
// verdict with, over the caller's credentials; a seam for tests.
var reaperTeardownLease = func(ctx context.Context) (reaperdeploy.LeaseReader, error) {
	client, err := spawnaws.NewClientWithRegion(ctx, reaperRegion)
	if err != nil {
		return nil, err
	}
	return reaperdeploy.NewLeaseReader(client.Config())
}

// checkIfIdleFor refuses an --if-idle-for the idle check can never satisfy.
func checkIfIdleFor(d time.Duration) error {
	if w := reaperdeploy.IdleWindow(); d > w {
		return fmt.Errorf("--if-idle-for %s can never trigger: teardown confirms the reaper runs from its logs, "+
			"which cover at most %s (%d days), so it never waits longer. Use %s or less",
			d, w, int(w.Hours()/24), w)
	}
	return nil
}

// confirmReaperArm requires an explicit "yes". Arming makes a scheduled process
// start terminating instances; a bare Enter must not do that.
func confirmReaperArm(in io.Reader, out io.Writer) bool {
	fmt.Fprint(out, "Type 'yes' to arm: ")
	var answer string
	if _, err := fmt.Fscanln(in, &answer); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(answer), "yes")
}

// shortDuration prints a whole-minute duration the way a user types it: 1h, 10m.
func shortDuration(d time.Duration) string {
	return strings.NewReplacer("h0m0s", "h", "m0s", "m").Replace(d.String())
}
