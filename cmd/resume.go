package cmd

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"sort"
	"time"

	sdkaws "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"
	"github.com/spore-host/spawn/pkg/aws"
	spawnconfig "github.com/spore-host/spawn/pkg/config"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
	"github.com/spore-host/spawn/pkg/platform"
	"github.com/spore-host/spawn/pkg/progress"
	"github.com/spore-host/spawn/pkg/sweep"
)

var (
	resumeSweepID           string
	resumeMaxConcurrent     int
	resumeMaxConcurrentAuto bool
	resumeDetach            bool
	resumeKeepOnError       bool
	resumeTTL               string
	resumeIdleTimeout       string
	resumeCostLimit         float64
	// resumeWithheld is resume's --spot-webhook-url, --completion-webhook-url,
	// --webhook-correlation and --user-data: the settings a checkpoint
	// withholds (sweepWithheldSettings), passed again (#1400).
	resumeWithheld = func() map[string]*string {
		m := map[string]*string{}
		for _, w := range sweepWithheldSettings {
			m[w.flag] = new(string)
		}
		return m
	}()
)

// resumeWithheldValues is the withheld settings this resume was given.
func resumeWithheldValues() map[string]string {
	out := map[string]string{}
	for f, v := range resumeWithheld {
		out[f] = *v
	}
	return out
}

// resumeLifetimeFlagValues is resume's --ttl, --idle-timeout and --cost-limit.
func resumeLifetimeFlagValues() resumeLifetimeFlags {
	return resumeLifetimeFlags{ttl: resumeTTL, idleTimeout: resumeIdleTimeout, costLimit: resumeCostLimit}
}

var resumeCmd = &cobra.Command{
	Use:   "resume",
	Short: "Resume an interrupted parameter sweep",
	Long: `Resume an interrupted parameter sweep from checkpoint.

A sweep launched with --no-detach ran in the foreground: resume reads its
state from ~/.spawn/sweeps/<sweep-id>.json, queries EC2 for current instance
states, and continues launching pending parameter sets with rolling queue
orchestration.

A detached sweep (the default for spawn launch --param-file, and --detach) has
no local checkpoint: resume it with --detach, which re-invokes the sweep
orchestrator from the sweep's orchestration record.

Examples:
  # Resume sweep with original settings
  spawn resume --sweep-id hyperparam-20260115-abc123

  # Resume with different max-concurrent
  spawn resume --sweep-id <id> --max-concurrent 5

  # Resume a detached sweep (Lambda)
  spawn resume --sweep-id <id> --detach

Lifetime bounds: each relaunched member gets the lifetime flags the sweep
was launched with (--ttl, --idle-timeout, --cost-limit, --on-idle,
--no-timeout and the completion settings), and a row's own value still wins.
Passing --ttl, --idle-timeout or --cost-limit here replaces the recorded
value, but may only tighten it. A checkpoint written before spawn recorded
them gets the launch defaults: the row's own bound, else a 1h idle timeout. A
member left with no bound at all is refused.

Launch flags: each relaunched member is rebuilt from the config the sweep's
members were launched with, recorded in the checkpoint: --tag, --team,
--pre-stop, the network, storage and purchase flags, --command, the spored
settings, --plugin, --config and the rest. A setting that may carry a token is
not stored: --spot-webhook-url, --completion-webhook-url, --webhook-correlation
and an inline --user-data. A sweep launched with one must be resumed with it
passed again, and a --config or --user-data-file that has changed since refuses
the resume. A checkpoint written before spawn recorded the launch flags
resumes as before, and says which settings it cannot restore.
`,
	RunE: runResume,
}

func init() {
	resumeCmd.Flags().StringVar(&resumeSweepID, "sweep-id", "", "Sweep ID to resume (required)")
	_ = resumeCmd.MarkFlagRequired("sweep-id")
	registerResumeFlags(resumeCmd)

	rootCmd.AddCommand(resumeCmd)
}

// registerResumeFlags declares the flags runResume reads, on any command that
// delegates to it. Both the deprecated `spawn resume` and its replacement
// `spawn sweep resume` call this, so a flag added here reaches both spellings
// and a user who follows the deprecation notice keeps every option (#935).
// --sweep-id is not included: `spawn sweep resume` takes it positionally.
func registerResumeFlags(c *cobra.Command) {
	c.Flags().IntVar(&resumeMaxConcurrent, "max-concurrent", 0, "Override max concurrent instances (0 = use original)")
	c.Flags().BoolVar(&resumeMaxConcurrentAuto, "max-concurrent-auto", false, "Re-derive max concurrent instances from the account's real AWS quota headroom for the pending parameter sets' instance type(s)/region, instead of the original or a user-supplied number (spawn#494). Not yet supported with --detach.")
	c.Flags().BoolVar(&resumeDetach, "detach", false, "Resume a detached sweep (the default for a parameter sweep): re-invoke the sweep orchestrator from its record. A --no-detach sweep resumes without it")
	c.Flags().BoolVar(&resumeKeepOnError, "keep-on-error", false, "Keep a relaunched instance whose spored never came up instead of terminating it. It then has no TTL/idle/cost-limit enforcement until spored is confirmed running")
	c.Flags().StringVar(&resumeTTL, "ttl", "", "Time to live for each relaunched member (e.g. 4h, 1d), replacing the sweep's --ttl; may not be longer than it. A row's own ttl: still wins. Not supported with --detach")
	c.Flags().StringVar(&resumeIdleTimeout, "idle-timeout", "", "Idle timeout for each relaunched member, replacing the sweep's --idle-timeout; may not be longer than it. A row's own idle_timeout: still wins. Not supported with --detach")
	c.Flags().Float64Var(&resumeCostLimit, "cost-limit", 0, "Cost limit in USD for each relaunched member, replacing the sweep's --cost-limit; may not be higher than it. A row's own cost_limit: still wins. Not supported with --detach")
	c.Flags().BoolVar(&resumeAllowMissingEndpoints, "allow-missing-endpoints", false, "With --detach, for a sweep launched with --no-public-ip: "+
		"resume even when a pinned subnet no longer has a VPC endpoint or NAT route its members need. The resume re-checks each "+
		"pending member's subnet first, and refuses if one fails. A foreground resume uses the sweep's own --allow-missing-endpoints")
	// --allow-block-public-access (#1691): an old checkpoint does not record
	// the launch's, and BPA may have come on since a new one was written.
	// Added to every pending member's own, foreground or --detach.
	addAllowBlockPublicAccessFlag(c)
	for _, w := range sweepWithheldSettings {
		c.Flags().StringVar(resumeWithheld[w.flag], w.flag, "", fmt.Sprintf("The sweep's --%s, passed again: the checkpoint does not store it, since it may carry a token. Required when the sweep was launched with it. Not supported with --detach", w.flag))
	}
}

func runResume(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()

	if resumeMaxConcurrentAuto && resumeMaxConcurrent > 0 {
		return fmt.Errorf("--max-concurrent-auto and --max-concurrent are mutually exclusive — pick one")
	}

	// Check if detached mode requested - handle early since detached sweeps have no local state
	if resumeDetach {
		// --max-concurrent-auto needs the pending parameter sets' instance
		// types, which for a detached sweep live in S3 (SweepRecord only
		// stores an S3ParamsKey, not the params themselves) — no download
		// helper exists yet (only the upload side, UploadParamsToS3), and
		// there's currently no override path from resume into the stored
		// SweepRecord.MaxConcurrent the Lambda orchestrator reads. spawn#494
		// tracks this as a separate follow-up; reject explicitly for now
		// rather than silently ignoring the flag.
		if resumeMaxConcurrentAuto {
			return fmt.Errorf("--max-concurrent-auto is not yet supported with --detach (spawn#494)")
		}
		if err := refuseDetachedLifetimeFlags(resumeLifetimeFlagValues()); err != nil {
			return err
		}
		if err := refuseDetachedWithheldFlags(resumeWithheldValues()); err != nil {
			return err
		}
		return resumeSweepDetached(ctx, resumeSweepID)
	}
	// A foreground resume rebuilds each member from the recorded config,
	// which carries the launch's own --allow-missing-endpoints.
	if resumeAllowMissingEndpoints {
		return errors.New("--allow-missing-endpoints on resume applies only with --detach: a foreground resume uses the " +
			"value the sweep was launched with")
	}

	// Load sweep state (for locally-orchestrated sweeps)
	state, err := loadSweepState(resumeSweepID)
	if err != nil {
		// Only a --no-detach sweep writes a local checkpoint; a detached one
		// (the default) resumes from its orchestration record (#1535).
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("failed to load sweep state: %w\n"+
				"Only a --no-detach sweep has a local checkpoint. A detached sweep (the default) resumes with: spawn resume --sweep-id %s --detach",
				err, resumeSweepID)
		}
		return fmt.Errorf("failed to load sweep state: %w", err)
	}

	fmt.Fprintf(os.Stderr, "\n📋 Resuming Parameter Sweep\n")
	fmt.Fprintf(os.Stderr, "   Sweep ID: %s\n", state.SweepID)
	fmt.Fprintf(os.Stderr, "   Sweep Name: %s\n", state.SweepName)
	fmt.Fprintf(os.Stderr, "   Created: %s\n", state.CreatedAt.Format(time.RFC3339))
	fmt.Fprintf(os.Stderr, "   Total Params: %d\n", state.TotalParams)
	fmt.Fprintf(os.Stderr, "   Completed: %d\n", state.Completed)
	fmt.Fprintf(os.Stderr, "   Running: %d\n", state.Running)
	fmt.Fprintf(os.Stderr, "   Pending: %d\n", state.Pending)
	fmt.Fprintf(os.Stderr, "   Failed: %d\n\n", state.Failed)

	// Load the original parameters: the param file, or the inline --params
	// document the checkpoint holds (#1540).
	var paramFormat *ParamFileFormat
	switch {
	case state.ParamFile != "":
		paramFormat, err = parseParamFile(state.ParamFile)
		if err != nil {
			return fmt.Errorf("failed to reload parameter file %q: %w", state.ParamFile, err)
		}
	case state.InlineParams != "":
		paramFormat, err = parseInlineParams(state.InlineParams)
		if err != nil {
			return fmt.Errorf("failed to reload the sweep's inline --params: %w", err)
		}
	default:
		return fmt.Errorf("parameter file path not found in sweep state")
	}

	// Same top-level-key check launchParameterSweep runs (#530). The original
	// launch would already have refused a file with a dangerous top-level key,
	// but the file on disk can change between launch and resume, and resume
	// reloads it fresh rather than trusting the saved state.
	if err := validateTopLevelParamKeys(sweepParamSource(state.ParamFile), paramFormat.UnknownTopLevelKeys); err != nil {
		fmt.Fprintf(os.Stderr, "\n❌ ERROR: %v\n\n", err)
		return fmt.Errorf("unusable param-file keys")
	}
	// The config the members were launched with (#1400), with the settings it
	// withholds passed again; nil for an older checkpoint. Refused here, before
	// any AWS call, when it cannot be reproduced.
	member, err := restoreMemberRecord(state.Member, resumeWithheldValues(), state.SweepID)
	if err != nil {
		return err
	}
	// A checkpoint from a launch with chat notifications replays them only
	// with the opt-in (chat_gate.go); without it they are dropped, with a
	// notice, and the rest of the sweep resumes.
	stripChatFromResumedBase(member)
	noteOldCheckpointSettings(state)
	// The profile the original CLI IAM flags resolved to: the param file never
	// held it, so without this a resumed row fell back to
	// spored-instance-profile (#1385). Before the nested-role check, which then
	// sees the same profile the original launch did.
	applyRecordedIAM(state.iamRecord(), paramFormat)
	// The CLI lifetime flags the sweep launched with, from the checkpoint, and
	// resume's own --ttl/--idle-timeout/--cost-limit over them (#1394). Folded
	// into the defaults before the nested-role check, which then sees the TTL
	// the original launch did.
	lifetime, err := planResumeLifetime(state.lifetimeRecord(), member, paramFormat, resumeLifetimeFlagValues())
	if err != nil {
		return err
	}
	noteOldCheckpointLifetime(state, resumeLifetimeFlagValues())
	// Resume rebuilds each row from the file and the checkpoint, so a row
	// naming a nested-spawn role needs a TTL from either (#1375).
	if err := refuseNestedSweepRowsWithoutTTL(paramFormat, ""); err != nil {
		return err
	}

	// Validate parameter count matches
	if len(paramFormat.Params) != state.TotalParams {
		return fmt.Errorf("parameter count mismatch: state file has %d params but parameter file has %d",
			state.TotalParams, len(paramFormat.Params))
	}

	// Resolve the region of every launched instance and the fallback for
	// pending ones (#495). This used to be an unchecked
	// Defaults["region"].(string) — a panic for a param file with no region
	// default — followed by a silent us-east-1 fallback, which reconciled
	// against, and launched into, a region the sweep may never have used.
	regions, err := resolveResumeRegions(state, paramFormat, spawnRegion, spawnconfig.SharedRegion())
	if err != nil {
		return err
	}
	// Resolved before any AWS client exists: a sweep with no knowable
	// region is refused without touching the network.

	// Initialize AWS client
	awsClient, err := aws.NewClient(ctx)
	if err != nil {
		return fmt.Errorf("failed to initialize AWS client: %w", err)
	}

	// Query EC2 to reconcile state
	fmt.Fprintf(os.Stderr, "🔍 Querying EC2 to reconcile instance states...\n")

	// Query every region the sweep's instances live in.
	var allInstances []aws.InstanceInfo
	for _, r := range regions.distinct() {
		found, err := awsClient.ListInstances(ctx, r, "")
		if err != nil {
			return fmt.Errorf("failed to query instances in %s: %w", r, err)
		}
		allInstances = append(allInstances, found...)
	}

	// Build map of instance ID -> current state
	instanceStates := make(map[string]string)
	profileByID := make(map[string]string)
	for _, inst := range allInstances {
		if inst.InstanceID != "" {
			instanceStates[inst.InstanceID] = inst.State
			profileByID[inst.InstanceID] = inst.IAMRole
		}
	}
	// The profile each of the sweep's own instances still visible in EC2 was
	// launched with: the only evidence of the original IAM flags a checkpoint
	// written before #1385 has.
	origProfiles := make(map[int]string)
	for _, inst := range state.Instances {
		if p := profileByID[inst.InstanceID]; p != "" {
			origProfiles[inst.Index] = p
		}
	}
	if err := refuseOldCheckpointRoleDrift(state, paramFormat, origProfiles); err != nil {
		return err
	}

	// Update state based on EC2 reality
	stillRunning, completed, failed, pending := reconcileSweepState(state, instanceStates)

	fmt.Fprintf(os.Stderr, "✅ Reconciled state:\n")
	fmt.Fprintf(os.Stderr, "   Still running: %d\n", len(stillRunning))
	fmt.Fprintf(os.Stderr, "   Completed: %d\n", len(completed))
	fmt.Fprintf(os.Stderr, "   Failed: %d\n", len(failed))
	fmt.Fprintf(os.Stderr, "   Pending: %d\n\n", len(pending))

	if len(pending) == 0 {
		fmt.Fprintf(os.Stderr, "✅ No pending parameters. Sweep is complete!\n")
		return nil
	}

	// Override max-concurrent if specified
	maxConcurrent := state.MaxConcurrent
	if resumeMaxConcurrent > 0 {
		maxConcurrent = resumeMaxConcurrent
		fmt.Fprintf(os.Stderr, "🔧 Overriding max-concurrent: %d -> %d\n\n", state.MaxConcurrent, maxConcurrent)
	}

	// Build launch configs for pending parameters
	plat, err := platform.Detect()
	if err != nil {
		return fmt.Errorf("failed to detect platform: %w", err)
	}
	// Each member with the bounds the original launch gave it; refused, before
	// anything is created, if one would be weaker or unbounded (#1394).
	launchConfigs, err := lifetime.members(paramFormat, state, pending)
	if err != nil {
		return err
	}

	for i, config := range launchConfigs {
		idx := pending[i]
		// Set region: the parameter file's own (per-set or default) region
		// wins, then the resolved fallback. With neither there is no region
		// to launch into, and guessing one is how a sweep lands in the wrong
		// account region (#495).
		if config.Region == "" {
			config.Region = regions.fallback
		}
		if config.Region == "" {
			return fmt.Errorf("cannot determine a region for pending parameter set %d: "+
				"the parameter file sets no region and the sweep state records none — pass --region", idx)
		}

		// Set name
		if config.Name == "" {
			config.Name = fmt.Sprintf("%s-%d", state.SweepName, idx)
		}
	}

	// --max-concurrent-auto (#494): now that the pending launch configs are
	// built (each with a resolved InstanceType/Region/Spot), derive a real
	// quota-backed ceiling instead of the original or a user-typed number.
	if resumeMaxConcurrentAuto && len(launchConfigs) > 0 {
		region := launchConfigs[0].Region
		regionClient, rerr := aws.NewClientWithRegion(ctx, region)
		if rerr != nil {
			return fmt.Errorf("--max-concurrent-auto: create AWS client for %s: %w", region, rerr)
		}
		derived, rerr := resolveAutoMaxConcurrentFromConfigs(ctx, launchConfigs, region, regionClient)
		if rerr != nil {
			return fmt.Errorf("--max-concurrent-auto: %w", rerr)
		}
		fmt.Fprintf(os.Stderr, "✓ --max-concurrent-auto: derived %d (account quota headroom in %s)\n", derived, region)
		fmt.Fprintf(os.Stderr, "🔧 Overriding max-concurrent: %d -> %d\n\n", state.MaxConcurrent, derived)
		maxConcurrent = derived
	}

	// We need to setup shared resources (AMI, SSH key, IAM role) for the pending configs
	// Use the first pending config as template
	if len(launchConfigs) == 0 {
		fmt.Fprintf(os.Stderr, "✅ No pending parameters to launch.\n")
		return nil
	}

	firstConfig := launchConfigs[0]

	// Detect AMI
	if firstConfig.AMI == "" {
		ami, err := awsClient.GetRecommendedAMI(ctx, firstConfig.Region, firstConfig.InstanceType)
		if err != nil {
			return fmt.Errorf("failed to detect AMI: %w", err)
		}
		for _, cfg := range launchConfigs {
			if cfg.AMI == "" {
				cfg.AMI = ami
			}
		}
	}

	// The user-data builder reads the bootstrap flags as globals, which this
	// process never parsed: point it at the recorded ones (#1400).
	defer lifetime.installBootstrap()()

	// Each member's target OS, from its AMI or the recorded --os, as the
	// launch resolves it: its bootstrap depends on it.
	osByAMI := map[string]string{}
	for _, cfg := range launchConfigs {
		k := cfg.Region + "|" + cfg.AMI
		if _, ok := osByAMI[k]; !ok {
			osByAMI[k] = resolveTargetOS(ctx, awsClient, cfg.Region, cfg.AMI, osFlag)
		}
		cfg.TargetOS = osByAMI[k]
		if err := windowsLifecycleGuard(cfg); err != nil {
			return err
		}
	}
	// Look up each member's --fsx-id before anything is created, as the
	// launch does; the user-data step reuses the answers.
	storage := newSweepStorage(awsClient, os.Stderr)
	for i, cfg := range launchConfigs {
		if _, _, err := storage.member(ctx, cfg); err != nil {
			return fmt.Errorf("parameter set %d: %w", pending[i], err)
		}
	}
	// --efa: each member's EFA interface count, resolved as the launch
	// resolved it (#1407), and the Elastic IPs the multi-card ones need.
	if err := resolveSweepEFA(launchConfigs, pending, memoEFACapacity(ctx, awsClient)); err != nil {
		return err
	}
	if err := preflightSweepElasticIPs(ctx, awsClient, launchConfigs, os.Stderr); err != nil {
		return err
	}
	// resume's --allow-block-public-access (#1691), beside each member's own.
	for _, cfg := range launchConfigs {
		cfg.AllowBlockPublicAccess = cfg.AllowBlockPublicAccess || allowBlockPublicAccess
	}
	// --no-public-ip (#1433): each member's subnet, pinned and checked for the
	// endpoints or NAT route a private instance needs. Before the EFA subnets,
	// which then find it set.
	if err := preflightSweepNoPublicIP(ctx, awsClient, launchConfigs, pending, os.Stderr); err != nil {
		return err
	}
	// And each multi-card member's subnet, or the refusal (#1410).
	if err := resolveSweepEFASubnets(ctx, awsClient, launchConfigs, pending, os.Stderr); err != nil {
		return err
	}
	// VPC Block Public Access (#1691): each pending member with a public IP.
	if err := preflightSweepBlockPublicAccess(ctx, awsClient, launchConfigs, pending, os.Stderr); err != nil {
		return err
	}

	// Setup SSH key
	if firstConfig.KeyName == "" {
		keyName, err := setupSSHKey(ctx, awsClient, firstConfig.Region, firstConfig.AMI, plat)
		if err != nil {
			return fmt.Errorf("failed to setup SSH key: %w", err)
		}
		for _, cfg := range launchConfigs {
			if cfg.KeyName == "" {
				cfg.KeyName = keyName
			}
		}
	}

	// Setup IAM role: spored's shared profile for every member without one.
	// (This checked only the first config, so a later member without an
	// iam_role: launched with no profile at all when the first had one.)
	if slices.ContainsFunc(launchConfigs, func(c *aws.LaunchConfig) bool { return c.IamInstanceProfile == "" }) {
		instanceProfile, err := awsClient.SetupSporedIAMRole(ctx)
		if err != nil {
			return fmt.Errorf("failed to setup IAM role: %w", err)
		}
		for _, cfg := range launchConfigs {
			if cfg.IamInstanceProfile == "" {
				cfg.IamInstanceProfile = instanceProfile
			}
		}
	}

	// The egress proxy of every VPC a pending member counts on (#1515), as the
	// launch found or created it, before any member is relaunched: the one it
	// used may have expired since.
	if err := ensureSweepEgressProxies(ctx, awsClient, launchConfigs, pending, member.egressProxyIdle(),
		progress.NewProgress(), os.Stderr); err != nil {
		return err
	}

	// Build user-data for each config, with its storage mounts, through the
	// launch's renderer (#1400).
	if err := renderForegroundSweepUserData(ctx, plat, launchConfigs, storage); err != nil {
		return err
	}

	// Continue rolling queue from checkpoint
	fmt.Fprintf(os.Stderr, "🚀 Continuing rolling queue...\n\n")

	// Calculate how many slots are available
	activeSlots := len(stillRunning)
	availableSlots := maxConcurrent - activeSlots

	if availableSlots <= 0 {
		fmt.Fprintf(os.Stderr, "⏳ Max concurrent limit reached (%d active). Waiting for instances to terminate...\n", activeSlots)
	} else {
		fmt.Fprintf(os.Stderr, "📊 %d slots available (max: %d, active: %d)\n\n", availableSlots, maxConcurrent, activeSlots)
	}

	// Use the existing rolling queue implementation
	fmt.Fprintf(os.Stderr, "🚀 Launching %d pending parameters with rolling queue...\n\n", len(pending))

	// Call the rolling queue launcher
	state.Completed, state.Running, state.Failed = len(completed), len(stillRunning), len(failed)
	// Each relaunched member's spored is verified, as on a fresh sweep (#1305).
	guard := newFleetGuard("sweep resume", os.Stderr, awsClient, clientFleetVerifier(awsClient), resumeKeepOnError)
	resumedInstances, failures, successCount, err := relaunchPending(ctx, awsClient, state, launchConfigs, pending, maxConcurrent, guard, awsClient)
	if pe := (*resumeProfileError)(nil); errors.As(err, &pe) {
		return err // refused before the first launch: nothing to report or clean up
	}

	// Report results
	fmt.Fprintf(os.Stderr, "\n✅ Resume complete!\n")
	fmt.Fprintf(os.Stderr, "   Successfully launched: %d\n", successCount)
	if len(failures) > 0 {
		fmt.Fprintf(os.Stderr, "   Failed: %d\n", len(failures))
		for _, msg := range failures {
			fmt.Fprintf(os.Stderr, "     • %s\n", msg)
		}
	}

	// Display all resumed instances
	if len(resumedInstances) > 0 {
		fmt.Fprintf(os.Stderr, "\nResumed instances:\n")
		for _, inst := range resumedInstances {
			fmt.Fprintf(os.Stderr, "  • %s (%s) - %s\n", inst.Name, inst.InstanceID, inst.State)
		}
	}

	fmt.Fprintf(os.Stderr, "   %s\n", guard.summary())

	if err != nil {
		return guard.finish(ctx, fmt.Errorf("sweep resumed with errors: %w", err))
	}

	return nil
}

func resumeSweepDetached(ctx context.Context, sweepID string) error {
	fmt.Fprintf(os.Stderr, "\n🔄 Resuming sweep in detached mode...\n")
	fmt.Fprintf(os.Stderr, "   Sweep ID: %s\n\n", sweepID)

	// Load spore-host-infra config for DynamoDB and Lambda
	cfg, err := spawnconfig.LoadInfraAWSConfig(ctx, "us-east-1")
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Query current sweep state from DynamoDB
	fmt.Fprintf(os.Stderr, "📊 Querying current sweep state...\n")
	state, err := sweep.QuerySweepStatus(ctx, cfg, sweepID)
	if err != nil {
		return fmt.Errorf("failed to query sweep state: %w", err)
	}

	// Display current status
	fmt.Fprintf(os.Stderr, "\n   Sweep Name: %s\n", state.SweepName)
	fmt.Fprintf(os.Stderr, "   Status: %s\n", state.Status)
	fmt.Fprintf(os.Stderr, "   Progress: %d/%d launched\n", state.Launched, state.TotalParams)
	fmt.Fprintf(os.Stderr, "   Failed: %d\n", state.Failed)
	fmt.Fprintf(os.Stderr, "   Next to launch: %d\n\n", state.NextToLaunch)

	// Validate resumable
	if state.Status == "COMPLETED" {
		return fmt.Errorf("sweep already completed (status: COMPLETED)")
	}

	if state.NextToLaunch >= state.TotalParams {
		// Check if there are still active instances
		activeCount := 0
		for _, inst := range state.Instances {
			if inst.State == "pending" || inst.State == "running" {
				activeCount++
			}
		}
		if activeCount == 0 {
			return fmt.Errorf("all parameters already launched (%d/%d)", state.NextToLaunch, state.TotalParams)
		}
		fmt.Fprintf(os.Stderr, "ℹ️  All parameters launched, but %d instances still running\n", activeCount)
		fmt.Fprintf(os.Stderr, "   Re-invoking Lambda to monitor completion...\n\n")
	}

	// --no-public-ip (#1468): the pinned subnets the orchestrator will launch
	// into are re-checked, as at --detach, before anything is re-created or
	// re-invoked. The params are read (best-effort), not rewritten.
	// In the compute account, where the members launch (#1538).
	computeClient := func(ctx context.Context) (*aws.Client, error) { return newComputeClient(ctx, "") }
	params, err := detachedResumeRecheck(ctx, cfg, state, resumeAllowMissingEndpoints, computeClient, os.Stderr)
	if err != nil {
		return err
	}

	// Every refusal that can be decided before the lease's mark is decided
	// before it, with reads only (spawn#1675 review). A mark has no undo: a
	// resume that stops after it leaves spawn marked active, holding off an
	// idle teardown for the hour a pulse lasts, while nothing runs.
	//
	// The orchestrator relaunches through SpawnSweepCrossAccountRole: the same
	// account-boundary check a detached launch makes first (#1535, #1583). A
	// resume with credentials for an account the role may never be in, or
	// trust, writes nothing there, not even the lease.
	role, err := checkResumedSweepRole(ctx, state.AWSAccountID, sweepID)
	if err != nil {
		return err
	}
	// The CLI IAM flags' profile may have been deleted as idle since the sweep
	// last ran (#1385). One that is gone and cannot be rebuilt refuses here.
	profileClient := func(ctx context.Context) (resumeProfileEnsurer, error) { return computeClient(ctx) }
	profile, err := checkDetachedResumeProfile(ctx, sweepID, profileClient)
	if err != nil {
		return err
	}

	// Leave no trace (spawn#1675): mark spawn active in the compute account,
	// in every region the orchestrator may launch in and globally, before
	// anything is re-created or it is re-invoked. A sweep resumed here may be
	// FAILED or CANCELLED, which the reaper's account-idle sweep counts as
	// finished, so without the mark nothing would make the relaunches wait
	// for a teardown of those regions, or a teardown wait for them.
	// With no scopes (credentials for another account) Mark marks nothing;
	// it is called on every path all the same, so what follows runs after
	// it (spawn#1754).
	markCfg, scopes := detachedResumeLeaseScopes(ctx, state, params, computeClient)
	if err := lifecyclemark.Mark(ctx, markCfg, scopes...); err != nil {
		return err
	}

	// After the mark, not before: a mark waits (up to lifecycle's 10 minutes)
	// for a teardown that holds the lease, and the role or the profile may be
	// gone after that wait: a teardown reaps idle spawn-instance-* profiles
	// (the role is not in its footprint today, but the order holds if it
	// joins). Each is re-created if it is gone. A failure here is the one kind
	// that leaves the pulse, as a launch that fails after its mark does.
	if err := ensureResumedSweepRole(ctx, role, sweepID); err != nil {
		return err
	}
	if err := ensureDetachedResumeProfile(ctx, profile); err != nil {
		return err
	}

	// Re-invoke Lambda orchestrator
	fmt.Fprintf(os.Stderr, "🚀 Re-invoking Lambda orchestrator...\n")
	if err := sweep.InvokeSweepOrchestrator(ctx, cfg, sweepID); err != nil {
		return fmt.Errorf("failed to invoke Lambda: %w", err)
	}

	fmt.Fprintf(os.Stderr, "\n✅ Sweep resumed in detached mode!\n")
	fmt.Fprintf(os.Stderr, "   Lambda will continue orchestration from checkpoint\n")
	fmt.Fprintf(os.Stderr, "   Check status: spawn status --sweep-id %s\n\n", sweepID)

	return nil
}

// detachedResumeLeaseScopes is what resuming the detached sweep rec marks in
// the lifecycle lease (spawn#1675), and the compute config to mark it with:
// detachedResumeRegions and ScopeGlobal, as launchSweepDetached marks its
// regions and global before the orchestrator first launches. params are the
// sweep's uploaded params, nil when they could not be read.
//
// The members launch in the record's account. Credentials for another
// account cannot mark that account's lease (checkResumedSweepRole has
// already said whose they are), so then nothing is marked, and spawn's
// diagnostic log says so, as it does for a failed mark: the lease never
// stops a launch, and never prints to the user.
func detachedResumeLeaseScopes(ctx context.Context, rec *sweep.SweepRecord, params *ParamFileFormat,
	computeClient func(context.Context) (*aws.Client, error)) (sdkaws.Config, []string) {
	client, err := computeClient(ctx)
	if err != nil {
		log.Printf("lifecyclemark: not marking spawn active for resumed sweep %s: no compute credentials (%v). "+
			"The orchestrator relaunches unmarked, not fenced from an idle teardown.", rec.SweepID, err)
		return sdkaws.Config{}, nil
	}
	if ok, why := leaseAccountIs(ctx, client, rec.AWSAccountID); !ok {
		log.Printf("lifecyclemark: not marking spawn active for resumed sweep %s: its members launch in account %s, "+
			"and %s. The orchestrator relaunches there unmarked, not fenced from an idle teardown.", rec.SweepID, rec.AWSAccountID, why)
		return sdkaws.Config{}, nil
	}
	return client.Config(), append(detachedResumeRegions(rec, params), lifecyclemark.ScopeGlobal)
}

// leaseAccountIs is the account rule for marking the lifecycle lease on an
// orchestrator's behalf (spawn#1675): the mark is made with client's
// credentials only when they are for account, the one the orchestrator
// launches in. An empty account (a record from before it was recorded) is
// taken to be theirs. When they are not, why says whose they are, for
// spawn's diagnostic log. In spore.host's infra account lifecyclemark marks
// nothing anyway.
func leaseAccountIs(ctx context.Context, client *aws.Client, account string) (ok bool, why string) {
	if account == "" {
		return true, ""
	}
	got, err := client.GetAccountID(ctx)
	if err != nil {
		return false, fmt.Sprintf("their account could not be read (%v)", err)
	}
	if got != account {
		return false, fmt.Sprintf("these credentials are for account %s", got)
	}
	return true, ""
}

// detachedResumeRegions is every region the orchestrator may launch in when
// the detached sweep rec is resumed: the record's own region (where a
// single-region sweep's members go), each multi-region queue's, each
// recorded member's, each egress proxy's (the orchestrator ensures the proxy
// before it launches), and, when its uploaded params could be read, every
// region they name (sweepRegions, which the launch marked). Sorted, without
// duplicates.
//
// It is a superset of where the pending members go, as resolveResumeRegions
// is for a foreground resume: the params are read best-effort, so the
// record's regions must stand without them, and marking a region nothing
// relaunches in only keeps it in use for the hour a mark lasts.
func detachedResumeRegions(rec *sweep.SweepRecord, params *ParamFileFormat) []string {
	seen := map[string]bool{}
	var out []string
	add := func(r string) {
		if r != "" && !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	add(rec.Region)
	for r := range rec.RegionStatus {
		add(r)
	}
	for _, inst := range rec.Instances {
		add(inst.Region)
	}
	for _, p := range rec.EgressProxies {
		add(p.Region)
	}
	if params != nil {
		for _, r := range sweepRegions(params, "") {
			add(r)
		}
	}
	sort.Strings(out)
	return out
}

// resumeRegionSet is where a resumed sweep's instances live: the region of
// each launched instance, and the region pending parameter sets that name none
// of their own are launched into.
type resumeRegionSet struct {
	byInstance map[string]string
	fallback   string
}

// distinct returns the regions to reconcile, sorted.
func (r resumeRegionSet) distinct() []string {
	seen := map[string]bool{}
	var out []string
	for _, reg := range r.byInstance {
		if !seen[reg] {
			seen[reg] = true
			out = append(out, reg)
		}
	}
	sort.Strings(out)
	return out
}

// paramSetRegion is the region parameter set idx asks for: its own "region",
// else the file's default. Checked assertions — a missing or non-string value
// is "no region", never a panic (#495).
func paramSetRegion(pf *ParamFileFormat, idx int) string {
	if pf != nil && idx >= 0 && idx < len(pf.Params) {
		if r, ok := pf.Params[idx]["region"].(string); ok && r != "" {
			return r
		}
	}
	if pf != nil {
		if r, ok := pf.Defaults["region"].(string); ok && r != "" {
			return r
		}
	}
	return ""
}

// resolveResumeRegions works out where a sweep being resumed lives (#495).
//
// flagRegion is --region as typed; configRegion is the resolved shared config
// region (--region > SPORE_REGION/AWS_REGION > spore config), the same source
// the original launch read (resolveLaunchRegion).
//
// A launched instance's region is, in order: the region recorded for it in the
// sweep state (from its LaunchResult), the region its parameter set asks for,
// or configRegion. If none of those exists the instance cannot be reconciled
// and this is an error, not a guess.
//
// The fallback for pending sets that name no region is --region, else the
// sweep's one recorded region if every launched instance agrees on it, else
// configRegion. It may be empty; the caller then refuses to launch a set with
// no region. There is no hard-coded default: us-east-1 was one (#495).
func resolveResumeRegions(state *SweepState, pf *ParamFileFormat, flagRegion, configRegion string) (resumeRegionSet, error) {
	set := resumeRegionSet{byInstance: map[string]string{}}
	recorded := map[string]bool{}
	for _, inst := range state.Instances {
		if inst.InstanceID == "" {
			continue
		}
		reg := inst.Region
		if reg != "" {
			recorded[reg] = true
		}
		if reg == "" {
			reg = paramSetRegion(pf, inst.Index)
		}
		if reg == "" {
			reg = configRegion
		}
		if reg == "" {
			return set, fmt.Errorf("cannot determine the region of sweep instance %s (parameter set %d): "+
				"the sweep state does not record it and the parameter file sets no region — pass --region",
				inst.InstanceID, inst.Index)
		}
		set.byInstance[inst.InstanceID] = reg
	}
	set.fallback = flagRegion
	if set.fallback == "" && len(recorded) == 1 {
		for reg := range recorded {
			set.fallback = reg
		}
	}
	if set.fallback == "" {
		set.fallback = configRegion
	}
	return set, nil
}

// relaunchPending launches the pending parameter sets of a loaded sweep.
// launchConfigs[i] is parameter set pending[i]. The new instances are merged
// into state — the loaded one, never a fresh one — so the records of the
// parameters that already ran, the sweep's TotalParams and its metadata all
// survive; a fresh state here made a second resume relaunch completed work
// (#1248).
//
// guard verifies each relaunched member's spored and terminates one that never
// comes up, as on a fresh sweep (#1305); the caller defers guard.finish.
//
// Before the first launch, every member is checked for a bound
// (refuseUnboundedResume), and every spawn-created instance profile the members
// name is made to exist again through iam (ensureResumeProfiles): the idle-role
// sweep may have deleted one since the sweep last ran (#1385).
func relaunchPending(ctx context.Context, l sweepLauncher, state *SweepState, launchConfigs []*aws.LaunchConfig, pending []int, maxConcurrent int, guard *fleetGuard, iam resumeProfileEnsurer) ([]*aws.LaunchResult, []string, int, error) {
	// No member reaches the queue without a TTL, idle timeout or cost limit
	// (#1394); runResume refused it already, this is the backstop.
	if err := refuseUnboundedResume(launchConfigs, pending); err != nil {
		return nil, nil, 0, &resumeProfileError{err}
	}
	if err := ensureResumeProfiles(ctx, iam, state.iamRecord(), sweepParamSource(state.ParamFile), launchConfigs); err != nil {
		return nil, nil, 0, &resumeProfileError{err}
	}
	return launchWithRollingQueue(ctx, l, guard, state, launchConfigs, pending, maxConcurrent, state.LaunchDelay)
}

// reconcileSweepState classifies every parameter index of the sweep against
// the EC2 states of its recorded instances (instance ID -> state). An index
// with no record is pending: it is what `spawn resume` launches. That is only
// right if every launch, including a resume's, records its instance under the
// parameter index it ran (#1248).
func reconcileSweepState(state *SweepState, instanceStates map[string]string) (stillRunning, completed, failed, pending []int) {
	for i := 0; i < state.TotalParams; i++ {
		// Find this parameter index in state
		found := false
		for _, inst := range state.Instances {
			if inst.Index == i {
				found = true
				// Check if instance still running
				if inst.InstanceID != "" && inst.State == sweepInstanceFailed {
					// Launched, but spored never came up and it was terminated
					// (#1305): a failure, not a completion.
					failed = append(failed, i)
				} else if inst.InstanceID != "" {
					ec2State, exists := instanceStates[inst.InstanceID]
					if exists && (ec2State == "running" || ec2State == "pending") {
						stillRunning = append(stillRunning, i)
					} else if exists && ec2State == "terminated" {
						completed = append(completed, i)
					} else if exists {
						// stopping, stopped, etc.
						failed = append(failed, i)
					} else {
						// Instance not found in EC2 - assume terminated
						completed = append(completed, i)
					}
				} else {
					// Never launched successfully
					failed = append(failed, i)
				}
				break
			}
		}
		if !found {
			// Parameter index not in state -> pending
			pending = append(pending, i)
		}
	}

	return stillRunning, completed, failed, pending
}
