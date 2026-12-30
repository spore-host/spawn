package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"
	"github.com/spore-host/spawn/pkg/aws"
	spawnconfig "github.com/spore-host/spawn/pkg/config"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
	"github.com/spore-host/spawn/pkg/platform"
	"github.com/spore-host/spawn/pkg/scheduler"
	"github.com/spore-host/spawn/pkg/staging"
	"gopkg.in/yaml.v3"
)

var (
	scheduleAt        string
	scheduleCron      string
	scheduleTimezone  string
	scheduleName      string
	scheduleMaxExec   int
	scheduleEndAfter  string
	scheduleStatus    string
	scheduleRegion    string
	scheduleCancelYes bool
)

var scheduleCmd = &cobra.Command{
	Use:   "schedule",
	Short: "Manage scheduled parameter sweeps",
	Long: `Create, list, and manage scheduled executions of parameter sweeps.

Schedules run parameter sweeps at specified times via EventBridge Scheduler.
No CLI running required - sweeps launch automatically at scheduled times.

Examples:
  # One-time execution
  spawn schedule create params.yaml --at "2026-01-23T02:00:00" --timezone "America/New_York"

  # Recurring daily at 2 AM
  spawn schedule create params.yaml --cron "0 2 * * *" --name "nightly-training"

  # Recurring with execution limit
  spawn schedule create params.yaml --cron "0 */4 * * *" --max-executions 100

  # List all schedules
  spawn schedule list

  # Cancel a schedule
  spawn schedule cancel <schedule-id>
`,
}

var scheduleCreateCmd = &cobra.Command{
	Use:   "create <params-file>",
	Short: "Create a new scheduled execution",
	Long: `Create a new scheduled execution of a parameter sweep.

Either --at (one-time) or --cron (recurring) is required.

Time formats:
  --at:       ISO 8601 format (2026-01-23T02:00:00)
  --cron:     Standard cron expression (minute hour day month weekday)

Examples:
  # One-time at specific time
  spawn schedule create params.yaml --at "2026-01-23T14:30:00"

  # Every day at 2 AM Eastern
  spawn schedule create params.yaml --cron "0 2 * * *" --timezone "America/New_York"

  # Every 6 hours for 30 days
  spawn schedule create params.yaml --cron "0 */6 * * *" --max-executions 120

  # Weekdays only at 9 AM
  spawn schedule create params.yaml --cron "0 9 * * 1-5"
`,
	Args: cobra.ExactArgs(1),
	RunE: runScheduleCreate,
}

var scheduleListCmd = &cobra.Command{
	Use:   "list",
	Short: "List scheduled executions",
	Long: `List all scheduled executions for the current user.

Examples:
  # List all schedules
  spawn schedule list

  # List only active schedules
  spawn schedule list --status active
`,
	RunE: runScheduleList,
}

var scheduleDescribeCmd = &cobra.Command{
	Use:     "show <schedule-id>",
	Aliases: []string{"describe"},
	Short:   "Show details about a schedule",
	Long: `Show detailed information about a scheduled execution including
configuration, execution history, and next run time.

Examples:
  spawn schedule show sched-20260122-140530
`,
	Args: cobra.ExactArgs(1),
	RunE: runScheduleDescribe,
}

var scheduleCancelCmd = &cobra.Command{
	Use:   "cancel <schedule-id>",
	Short: "Cancel a scheduled execution",
	Long: `Cancel a scheduled execution. This deletes everything 'spawn schedule
create' made for it: the EventBridge schedule, the uploaded parameter file and
the schedule's record. No further executions will occur. Cancelling a schedule
that is already gone succeeds.

Examples:
  spawn schedule cancel sched-20260122-140530
`,
	Args: cobra.ExactArgs(1),
	RunE: runScheduleCancel,
}

var schedulePauseCmd = &cobra.Command{
	Use:   "pause <schedule-id>",
	Short: "Pause a scheduled execution",
	Long: `Pause a scheduled execution temporarily. The schedule remains but
executions are disabled. Use 'resume' to re-enable.

Examples:
  spawn schedule pause sched-20260122-140530
`,
	Args: cobra.ExactArgs(1),
	RunE: runSchedulePause,
}

var scheduleResumeCmd = &cobra.Command{
	Use:   "resume <schedule-id>",
	Short: "Resume a paused schedule",
	Long: `Resume a paused scheduled execution. Executions will continue
according to the schedule.

Examples:
  spawn schedule resume sched-20260122-140530
`,
	Args: cobra.ExactArgs(1),
	RunE: runScheduleResume,
}

func init() {
	// Create subcommand flags
	scheduleCreateCmd.Flags().StringVar(&scheduleAt, "at", "", "One-time execution time (ISO 8601 format)")
	addAllowBlockPublicAccessFlag(scheduleCreateCmd)
	scheduleCreateCmd.Flags().StringVar(&scheduleCron, "cron", "", "Cron expression for recurring execution")
	scheduleCreateCmd.Flags().StringVar(&scheduleTimezone, "timezone", "UTC", "IANA timezone (e.g., America/New_York)")
	scheduleCreateCmd.Flags().StringVar(&scheduleName, "name", "", "Friendly name for this schedule")
	scheduleCreateCmd.Flags().IntVar(&scheduleMaxExec, "max-executions", 0, "Maximum number of executions (0 = unlimited)")
	scheduleCreateCmd.Flags().StringVar(&scheduleEndAfter, "end-after", "", "Stop executing after this time (ISO 8601 format)")
	scheduleCreateCmd.Flags().StringVar(&scheduleRegion, "region", "us-east-1", "AWS region the sweep's instances launch in (the schedule itself always runs from us-east-1)")

	// List subcommand flags
	scheduleListCmd.Flags().StringVar(&scheduleStatus, "status", "", "Filter by status (active|paused|cancelled)")

	// Add subcommands
	scheduleCmd.AddCommand(scheduleCreateCmd)
	scheduleCmd.AddCommand(scheduleListCmd)
	scheduleCmd.AddCommand(scheduleDescribeCmd)
	scheduleCmd.AddCommand(scheduleCancelCmd)
	scheduleCancelCmd.Flags().BoolVarP(&scheduleCancelYes, "yes", "y", false, "Skip the confirmation prompt")
	scheduleCmd.AddCommand(schedulePauseCmd)
	scheduleCmd.AddCommand(scheduleResumeCmd)

	rootCmd.AddCommand(scheduleCmd)
}

func runScheduleCreate(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	paramsFile := args[0]

	// Validate flags
	if scheduleAt == "" && scheduleCron == "" {
		return fmt.Errorf("must specify either --at or --cron")
	}
	if scheduleAt != "" && scheduleCron != "" {
		return fmt.Errorf("cannot specify both --at and --cron")
	}

	fmt.Fprintf(os.Stderr, "\n📅 Creating Scheduled Execution\n\n")

	// Load AWS config for spore-host-infra, in the schedules' control-plane
	// region (the table, the EventBridge schedule and its target all live
	// there, #1383).
	cfg, err := spawnconfig.LoadInfraAWSConfig(ctx, scheduler.TableRegion)
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Get account ID
	accountID, err := aws.NewClientFromConfig(cfg).GetAccountID(ctx)
	if err != nil {
		return fmt.Errorf("failed to get caller identity: %w", err)
	}

	// Parse parameter file
	params, err := parseParamsFile(paramsFile)
	if err != nil {
		return fmt.Errorf("failed to parse parameter file: %w", err)
	}

	// Same top-level-key check the `spawn launch --param-file` path runs
	// (#530): a key that looks like a spawn/schedule setting but sits outside
	// defaults:/params: is otherwise dropped with no trace before
	// getSweepName/getMaxConcurrent/getLaunchDelay (which only ever look
	// inside defaults:) get a chance to read it.
	if err := validateTopLevelParamKeys(paramsFile, params.unknownTopLevelKeys); err != nil {
		fmt.Fprintf(os.Stderr, "\n❌ ERROR: %v\n\n", err)
		return fmt.Errorf("unusable param-file keys")
	}

	// The account the sweep's instances launch in. accountID above is the INFRA
	// account (the schedule lives there), and it was the only account the record
	// carried, so the orchestrator had no target to assume a role in (#1026).
	// Same source as `spawn launch --param-file`'s detached path.
	computeCfg, err := spawnconfig.LoadComputeAWSConfig(ctx, scheduleRegion)
	if err != nil {
		return fmt.Errorf("failed to load compute AWS config: %w", err)
	}
	computeClient := aws.NewClientFromConfig(computeCfg)
	computeAccountID, err := computeClient.GetAccountID(ctx)
	if err != nil {
		return fmt.Errorf("failed to get compute account ID: %w", err)
	}
	// Seed the launch keys the orchestrator cannot derive — above all a per-row
	// AMI (#749) — exactly as the detached launch path does before its upload.
	// What is uploaded is the seeded file, as JSON (which is also YAML). First
	// the part that only reads, with every refusal of its own, so a create it
	// refuses writes nothing, not even the lease (spawn#1722 review).
	plat, err := platform.Detect()
	if err != nil {
		return fmt.Errorf("failed to detect platform: %w", err)
	}
	boot := newDetachedBootstrap(ctx, computeClient, plat)
	// VPC Block Public Access (#1691): each member is checked where it
	// lands, now, since the orchestrator launches without the check. A
	// schedule's runs come later, so the check can go stale; said once.
	boot.publicAccessOf = scheduleBlockPublicAccessCheck(ctx, computeClient, os.Stderr)
	seed, err := prepareScheduleParams(ctx, computeClient, params, scheduleRegion, boot)
	if err != nil {
		return fmt.Errorf("scheduled sweep: %w", err)
	}

	// The schedule will launch into the compute account: mark spawn active
	// there (every region its sweeps launch in, and global for the roles it
	// may make) before anything is created for it, so an idle teardown cannot
	// claim the account between now and the first firing (spawn#1654). The
	// reaper also counts a pending schedule as activity. The regions are
	// where the orchestrator places the seeded params' rows (sweepRegions,
	// spawn#1722 review, spawn#1736): each in its own region, not only in
	// --region. The record stores them (LeaseRegions), so a resume marks them
	// again from it.
	leaseRegions := sweepRegions(seed.pf, scheduleRegion)
	if err := lifecyclemark.Mark(ctx, computeCfg, scheduleLeaseScopes(leaseRegions)...); err != nil {
		return err
	}
	seeded, err := finishScheduleParams(ctx, computeClient, seed)
	if err != nil {
		return fmt.Errorf("scheduled sweep: %w", err)
	}
	// The instance profiles the uploaded params name, as the role sweep reads
	// them for this schedule's references. They are stamped before the record
	// is written, and stored on it for a resume (spawn#1802).
	profiles := instancerole.ScheduleProfiles(seed.pf.Defaults, seed.pf.Params)
	seededFile, err := os.CreateTemp("", "spawn-schedule-params-*.json")
	if err != nil {
		return fmt.Errorf("stage seeded params: %w", err)
	}
	defer func() { _ = os.Remove(seededFile.Name()) }()
	if _, err := seededFile.Write(seeded); err != nil {
		_ = seededFile.Close()
		return fmt.Errorf("stage seeded params: %w", err)
	}
	if err := seededFile.Close(); err != nil {
		return fmt.Errorf("stage seeded params: %w", err)
	}

	// Generate schedule ID
	scheduleID := scheduler.GenerateScheduleID()

	// Upload parameter file to S3
	fmt.Fprintf(os.Stderr, "📤 Uploading parameter file...\n")
	stagingClient := staging.NewClient(cfg, accountID)
	s3Bucket, s3Key, size, sha256, err := stagingClient.UploadScheduleParams(ctx, seededFile.Name(), scheduleID, scheduleRegion)
	if err != nil {
		return fmt.Errorf("failed to upload parameter file: %w", err)
	}
	fmt.Fprintf(os.Stderr, "   Uploaded: %s (%.2f MB, SHA256: %s...)\n", s3Key, float64(size)/(1024*1024), sha256[:16])

	// Build schedule expression
	scheduleExpr := buildScheduleExpression()

	// Determine schedule type
	scheduleType := scheduler.ScheduleTypeOneTime
	if scheduleCron != "" {
		scheduleType = scheduler.ScheduleTypeRecurring
	}

	// Parse end_after if specified
	var endAfter time.Time
	if scheduleEndAfter != "" {
		endAfter, err = time.Parse(time.RFC3339, scheduleEndAfter)
		if err != nil {
			return fmt.Errorf("invalid end-after time format (use ISO 8601): %w", err)
		}
	}

	// Calculate next execution time
	nextExecTime := calculateNextExecution(scheduleExpr, scheduleTimezone)

	// Determine sweep name
	sweepName := scheduleSweepName(params)

	// Create schedule record
	record := &scheduler.ScheduleRecord{
		ScheduleID:         scheduleID,
		UserID:             accountID,
		ScheduleName:       scheduleName,
		CreatedAt:          time.Now(),
		UpdatedAt:          time.Now(),
		ScheduleExpression: scheduleExpr,
		ScheduleType:       string(scheduleType),
		Timezone:           scheduleTimezone,
		NextExecutionTime:  nextExecTime,
		S3ParamsKey:        s3Key,
		S3ParamsBucket:     s3Bucket,
		SweepName:          sweepName,
		MaxConcurrent:      params.getMaxConcurrent(),
		LaunchDelay:        params.getLaunchDelay(),
		Region:             scheduleRegion,
		AWSAccountID:       computeAccountID,
		LeaseRegions:       leaseRegions,
		InstanceProfiles:   profiles,
		Status:             string(scheduler.ScheduleStatusActive),
		ExecutionCount:     0,
		MaxExecutions:      scheduleMaxExec,
		EndAfter:           endAfter,
	}

	// Leave no trace (spawn#1802): the instance-role sweep reads the
	// schedules once, then deletes. A record written after that read is not
	// among its references, so an old, idle spawn-instance-* role this
	// schedule names could be deleted under it, and its first firing would
	// fail. So each such profile is stamped spawn:last-launch first, in the
	// compute account, as a launch that reuses it would be: the sweep's
	// re-check of the role reads the stamp and keeps it.
	stampScheduleProfiles(ctx, aws.NewLastLaunchStampIAM(computeCfg), profiles, "create")

	// Create EventBridge schedule
	fmt.Fprintf(os.Stderr, "\n⏰ Creating EventBridge schedule...\n")
	schedulerClient := scheduleTargetClient(cfg, accountID)
	scheduleARN, err := schedulerClient.CreateSchedule(ctx, record)
	if err != nil {
		return fmt.Errorf("failed to create schedule: %w", err)
	}

	fmt.Fprintf(os.Stderr, "\n✅ Schedule created successfully!\n\n")
	fmt.Fprintf(os.Stderr, "   Schedule ID:     %s\n", scheduleID)
	fmt.Fprintf(os.Stderr, "   Name:            %s\n", scheduleName)
	fmt.Fprintf(os.Stderr, "   Type:            %s\n", scheduleType)
	fmt.Fprintf(os.Stderr, "   Expression:      %s\n", scheduleExpr)
	fmt.Fprintf(os.Stderr, "   Timezone:        %s\n", scheduleTimezone)
	fmt.Fprintf(os.Stderr, "   Next execution:  %s\n", nextExecTime.Format(time.RFC3339))
	if scheduleMaxExec > 0 {
		fmt.Fprintf(os.Stderr, "   Max executions:  %d\n", scheduleMaxExec)
	}
	if !endAfter.IsZero() {
		fmt.Fprintf(os.Stderr, "   End after:       %s\n", endAfter.Format(time.RFC3339))
	}
	fmt.Fprintf(os.Stderr, "   ARN:             %s\n", scheduleARN)
	fmt.Fprintf(os.Stderr, "\n")

	return nil
}

func runScheduleList(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()

	// Load AWS config for spore-host-infra
	cfg, err := spawnconfig.LoadInfraAWSConfig(ctx, "us-east-1")
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Get account ID
	accountID, err := aws.NewClientFromConfig(cfg).GetAccountID(ctx)
	if err != nil {
		return fmt.Errorf("failed to get caller identity: %w", err)
	}

	schedulerClient := scheduler.NewClient(cfg, "", "", accountID)
	schedules, err := schedulerClient.ListSchedulesByUser(ctx, accountID)
	if err != nil {
		return fmt.Errorf("failed to list schedules: %w", err)
	}

	// Filter by status if specified
	if scheduleStatus != "" {
		filtered := []scheduler.ScheduleRecord{}
		for _, s := range schedules {
			if s.Status == scheduleStatus {
				filtered = append(filtered, s)
			}
		}
		schedules = filtered
	}

	if len(schedules) == 0 {
		fmt.Fprintf(os.Stderr, "No schedules found.\n")
		return nil
	}

	fmt.Fprintf(os.Stderr, "\n📅 Scheduled Executions\n\n")
	fmt.Fprintf(os.Stderr, "%-25s %-20s %-12s %-12s %-20s\n",
		"SCHEDULE ID", "NAME", "STATUS", "TYPE", "NEXT EXECUTION")
	fmt.Fprintf(os.Stderr, "%s\n", strings.Repeat("-", 100))

	for _, s := range schedules {
		nextExec := s.NextExecutionTime.Format("2006-01-02 15:04 MST")
		name := s.ScheduleName
		if name == "" {
			name = "-"
		}
		fmt.Fprintf(os.Stderr, "%-25s %-20s %-12s %-12s %-20s\n",
			s.ScheduleID, name, s.Status, s.ScheduleType, nextExec)
	}
	fmt.Fprintf(os.Stderr, "\n")

	return nil
}

func runScheduleDescribe(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	scheduleID := args[0]

	// Load AWS config for spore-host-infra
	cfg, err := spawnconfig.LoadInfraAWSConfig(ctx, "us-east-1")
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Get account ID
	accountID, err := aws.NewClientFromConfig(cfg).GetAccountID(ctx)
	if err != nil {
		return fmt.Errorf("failed to get caller identity: %w", err)
	}

	schedulerClient := scheduler.NewClient(cfg, "", "", accountID)

	// Get schedule details
	schedule, err := schedulerClient.GetSchedule(ctx, scheduleID)
	if err != nil {
		return fmt.Errorf("failed to get schedule: %w", err)
	}

	// Get execution history
	history, err := schedulerClient.GetExecutionHistory(ctx, scheduleID, 10)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to get execution history: %v\n", err)
	}

	// Display schedule details
	fmt.Fprintf(os.Stderr, "\n📅 Schedule Details\n\n")
	fmt.Fprintf(os.Stderr, "Schedule ID:        %s\n", schedule.ScheduleID)
	fmt.Fprintf(os.Stderr, "Name:               %s\n", schedule.ScheduleName)
	fmt.Fprintf(os.Stderr, "Status:             %s\n", schedule.Status)
	fmt.Fprintf(os.Stderr, "Type:               %s\n", schedule.ScheduleType)
	fmt.Fprintf(os.Stderr, "Expression:         %s\n", schedule.ScheduleExpression)
	fmt.Fprintf(os.Stderr, "Timezone:           %s\n", schedule.Timezone)
	fmt.Fprintf(os.Stderr, "Next execution:     %s\n", schedule.NextExecutionTime.Format(time.RFC3339))
	fmt.Fprintf(os.Stderr, "Created:            %s\n", schedule.CreatedAt.Format(time.RFC3339))
	fmt.Fprintf(os.Stderr, "Updated:            %s\n", schedule.UpdatedAt.Format(time.RFC3339))
	fmt.Fprintf(os.Stderr, "\nSweep Configuration:\n")
	fmt.Fprintf(os.Stderr, "  Sweep name:       %s\n", schedule.SweepName)
	fmt.Fprintf(os.Stderr, "  Region:           %s\n", schedule.Region)
	fmt.Fprintf(os.Stderr, "  Max concurrent:   %d\n", schedule.MaxConcurrent)
	fmt.Fprintf(os.Stderr, "  Launch delay:     %s\n", schedule.LaunchDelay)
	fmt.Fprintf(os.Stderr, "\nExecution Stats:\n")
	fmt.Fprintf(os.Stderr, "  Total executions: %d\n", schedule.ExecutionCount)
	if schedule.MaxExecutions > 0 {
		fmt.Fprintf(os.Stderr, "  Max executions:   %d\n", schedule.MaxExecutions)
	}
	if !schedule.EndAfter.IsZero() {
		fmt.Fprintf(os.Stderr, "  End after:        %s\n", schedule.EndAfter.Format(time.RFC3339))
	}
	if schedule.LastSweepID != "" {
		fmt.Fprintf(os.Stderr, "  Last sweep ID:    %s\n", schedule.LastSweepID)
	}

	// Display execution history
	if len(history) > 0 {
		fmt.Fprintf(os.Stderr, "\nRecent Executions (last %d):\n", len(history))
		fmt.Fprintf(os.Stderr, "%-20s %-30s %-10s\n", "EXECUTION TIME", "SWEEP ID", "STATUS")
		fmt.Fprintf(os.Stderr, "%s\n", strings.Repeat("-", 70))
		for _, h := range history {
			fmt.Fprintf(os.Stderr, "%-20s %-30s %-10s\n",
				h.ExecutionTime.Format("2006-01-02 15:04:05"),
				h.SweepID,
				h.Status)
			if h.ErrorMessage != "" {
				fmt.Fprintf(os.Stderr, "  Error: %s\n", h.ErrorMessage)
			}
		}
	}

	fmt.Fprintf(os.Stderr, "\n")
	return nil
}

func runScheduleCancel(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	scheduleID := args[0]

	if !confirmYes(scheduleCancelYes, fmt.Sprintf("Cancel schedule %s?", scheduleID)) {
		return newAborted("aborted: schedule %s was left active", scheduleID)
	}

	fmt.Fprintf(os.Stderr, "\n🛑 Cancelling Schedule\n")
	fmt.Fprintf(os.Stderr, "   Schedule ID: %s\n\n", scheduleID)

	// Load AWS config for spore-host-infra
	cfg, err := spawnconfig.LoadInfraAWSConfig(ctx, "us-east-1")
	if err != nil {
		return fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Get account ID
	accountID, err := aws.NewClientFromConfig(cfg).GetAccountID(ctx)
	if err != nil {
		return fmt.Errorf("failed to get caller identity: %w", err)
	}

	schedulerClient := scheduler.NewClient(cfg, "", "", accountID)

	// Delete schedule
	if err := schedulerClient.DeleteSchedule(ctx, scheduleID); err != nil {
		return fmt.Errorf("failed to delete schedule: %w", err)
	}

	fmt.Fprintf(os.Stderr, "✅ Schedule cancelled successfully!\n\n")
	return nil
}

func runSchedulePause(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	scheduleID := args[0]

	schedulerClient, err := scheduleStatusClient(ctx, scheduleID, "Pausing")
	if err != nil {
		return err
	}
	if err := schedulerClient.PauseSchedule(ctx, scheduleID); err != nil {
		return fmt.Errorf("failed to update schedule status: %w", err)
	}
	fmt.Fprintf(os.Stderr, "✅ Schedule %s successfully!\n\n", scheduler.ScheduleStatusPaused)
	return nil
}

// runScheduleResume re-enables a paused schedule, which then fires again.
// Its own path, not the pause's: a write that makes a schedule fire is held
// to the lifecycle lease (TestEveryOrchestratorHandoffMarksTheLease in
// internal/iamcoverage), and one that stops it is not.
func runScheduleResume(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	scheduleID := args[0]

	schedulerClient, err := scheduleStatusClient(ctx, scheduleID, "Resuming")
	if err != nil {
		return err
	}
	// Leave no trace (spawn#1722): a paused schedule is not pending to the
	// reaper's account-idle sweep, so its account can have gone idle, and an
	// idle teardown can be running there. Resuming makes it fire again, and
	// each firing launches a sweep in the record's account, each member in
	// its row's region. So spawn is marked active in every region the
	// schedule's params name (stored on its record by create), and globally,
	// before the schedule is ENABLED:
	// a teardown holding a region's lease is waited for, and one that has
	// not begun sees spawn in use.
	//
	// First the refusals that only read, so a resume they refuse writes
	// nothing, not even the lease (a mark has no undo): a schedule that is
	// gone, one that is cancelled or completed, and one from before create
	// stored its regions whose params cannot be read (its regions would not
	// be known). ResumeSchedule's conditional write still decides the status.
	rec, err := schedulerClient.GetSchedule(ctx, scheduleID)
	if err != nil {
		return fmt.Errorf("failed to read schedule: %w", err)
	}
	if err := refuseScheduleResume(rec); err != nil {
		return err
	}
	markCfg, scopes, profiles, err := scheduleResumeLeaseScopes(ctx, schedulerClient, rec)
	if err != nil {
		return err
	}
	// With no scopes (no credentials for the record's account) Mark marks
	// nothing; it is called on every path all the same, so the resume below
	// runs after it (spawn#1754).
	if err := lifecyclemark.Mark(ctx, markCfg, scopes...); err != nil {
		return err
	}
	if len(scopes) > 0 {
		// Then, still before the record goes active, each spawn-instance-*
		// profile the schedule's params name is stamped spawn:last-launch,
		// with the same credentials, for the record's account (spawn#1802).
		// A paused schedule names no role to the instance-role sweep, and a
		// sweep that read the schedules just before this resume does not see
		// it go active; the stamp is what that sweep's re-check of the role
		// sees. Without credentials for the record's account, nothing is
		// marked, and nothing is stamped either.
		stampScheduleProfiles(ctx, aws.NewLastLaunchStampIAM(markCfg), profiles, "resume")
	}
	if err := schedulerClient.ResumeSchedule(ctx, scheduleID); err != nil {
		return fmt.Errorf("failed to update schedule status: %w", err)
	}
	fmt.Fprintf(os.Stderr, "✅ Schedule %s successfully!\n\n", scheduler.ScheduleStatusActive)
	return nil
}

// refuseScheduleResume refuses, from the record alone, a resume
// ResumeSchedule's conditional write would refuse: only a paused (or
// already active) schedule can be resumed.
func refuseScheduleResume(rec *scheduler.ScheduleRecord) error {
	switch scheduler.ScheduleStatus(rec.Status) {
	case scheduler.ScheduleStatusPaused, scheduler.ScheduleStatusActive:
		return nil
	}
	return fmt.Errorf("schedule %s is %s, not paused (only a paused schedule can be resumed; "+
		"a cancelled or completed one cannot run again — create a new schedule)", rec.ScheduleID, rec.Status)
}

// scheduleLeaseScopes is what a schedule whose sweeps launch in regions
// marks in the lifecycle lease: each of those regions, then global. Its
// regions are sweepRegions of its params: each row's region, the defaults'
// region, and the record's region for a row with neither (an egress proxy
// goes in its member's region). `spawn schedule create` marks these and
// stores the regions on the record (LeaseRegions); `spawn schedule resume`
// marks them again from it (spawn#1722 review).
func scheduleLeaseScopes(regions []string) []string {
	return append(append([]string(nil), regions...), lifecyclemark.ScopeGlobal)
}

// scheduleResumeLeaseScopes is what resuming the schedule rec marks in the
// lifecycle lease (spawn#1722), and the config to mark it with: the regions
// `spawn schedule create` marked, then global. The mark is made with the
// compute credentials, in rec's region, and only when they are for the
// record's account (leaseAccountIs, the rule spawn#1675 set for a detached
// resume). Otherwise nothing is marked, and spawn's diagnostic log says why.
// It also returns the instance profiles the resume stamps with the same
// config (scheduleResumeProfiles, spawn#1802).
//
// The regions are the record's own (LeaseRegions), so no other call is made
// for them. A record written before create stored them has none, and its
// regions are read from its uploaded params, with the infra credentials the
// schedule was created with (downloadScheduleParams). That read needs
// s3:GetObject on the params, which no spore.host policy grants, so it can
// fail. A failed read refuses the resume before anything is written: the
// regions the schedule launches in are not known, marking fewer would leave
// the others unfenced, and marking more (every region, say) would create a
// lease table in each. The refusal says how to re-create the schedule so its
// record carries them.
//
// A record without an account (written before #1026) is marked nowhere, and
// its params are not read: scheduler-handler starts no sweep from one, so
// nothing launches.
func scheduleResumeLeaseScopes(ctx context.Context, sc *scheduler.Client, rec *scheduler.ScheduleRecord) (awssdk.Config, []string, []string, error) {
	if rec.AWSAccountID == "" {
		return awssdk.Config{}, nil, nil, nil
	}
	client, err := newComputeClient(ctx, rec.Region)
	if err != nil {
		log.Printf("lifecyclemark: not marking spawn active for resumed schedule %s: no compute credentials (%v). "+
			"Its sweeps launch unmarked, not fenced from an idle teardown.", rec.ScheduleID, err)
		return awssdk.Config{}, nil, nil, nil
	}
	if ok, why := leaseAccountIs(ctx, client, rec.AWSAccountID); !ok {
		log.Printf("lifecyclemark: not marking spawn active for resumed schedule %s: its sweeps launch in account %s, "+
			"and %s. They launch there unmarked, not fenced from an idle teardown.", rec.ScheduleID, rec.AWSAccountID, why)
		return awssdk.Config{}, nil, nil, nil
	}
	if len(rec.LeaseRegions) > 0 {
		return client.Config(), scheduleLeaseScopes(rec.LeaseRegions), scheduleResumeProfiles(rec, nil), nil
	}
	pf, err := downloadScheduleParams(ctx, sc, rec)
	if err != nil {
		where := fmt.Sprintf("s3://%s/%s", rec.ParamsBucketName(scheduler.ParamsBucketTemplate), rec.S3ParamsKey)
		return awssdk.Config{}, nil, nil, fmt.Errorf("schedule %s was not resumed. Nothing was changed. "+
			"It was created before spawn stored a schedule's regions on its record, so they have to be read from "+
			"its params at %s, and that failed: %w. spawn marks each region a schedule launches in, in the lifecycle "+
			"lease, before the schedule fires again, so it does not resume one whose regions it does not know. "+
			"To resume it, either re-create it with `spawn schedule cancel %s` then `spawn schedule create` with "+
			"the same params, which stores its regions; or, if your infra credentials have s3:GetObject on %s, "+
			"run the resume again", rec.ScheduleID, where, err, rec.ScheduleID, where)
	}
	return client.Config(), scheduleLeaseScopes(sweepRegions(pf, rec.Region)), scheduleResumeProfiles(rec, pf), nil
}

// scheduleResumeProfiles are the instance profiles resuming rec stamps
// (stampScheduleProfiles, spawn#1802): the ones its record stores
// (InstanceProfiles). A record written before create stored them has none;
// its profiles are then those its params pf name, when the resume read them
// for its regions (pf is nil when it did not). A record that stores its
// regions and no profiles gets no stamp: its params are not read for them
// alone, a read no spore.host policy grants, and spawn's diagnostic log
// says so. Such a schedule is resumed as it was before the stamp existed.
func scheduleResumeProfiles(rec *scheduler.ScheduleRecord, pf *ParamFileFormat) []string {
	switch {
	case len(rec.InstanceProfiles) > 0:
		return rec.InstanceProfiles
	case pf != nil:
		return instancerole.ScheduleProfiles(pf.Defaults, pf.Params)
	}
	log.Printf("schedule %s: not stamping %s on the instance profiles its params name: its record names none "+
		"(a record from before `spawn schedule create` stored them, spawn#1802, names none)", rec.ScheduleID, instancerole.LastLaunchTagKey)
	return nil
}

// stampScheduleProfiles is what `spawn schedule create` and `spawn schedule
// resume` do just before they write the schedule's record (spawn#1802): they
// stamp spawn:last-launch on each spawn-instance-* instance profile in
// profiles, the ones the schedule's params name, with api, IAM in the
// account the schedule launches in (aws.StampLastLaunch, the stamp a launch
// writes on a profile it reuses). Only spawn's own are stamped, never
// another tool's.
//
// The instance-role sweep reads the schedules once, then re-reads each role
// and its profile right before it deletes. A record written after the first
// read is not among its references; the stamp is on the profile, so the
// re-read sees it and keeps the role for 24 hours.
//
// Best-effort, as a launch's stamp is: a profile it could not stamp (an
// identity that may not iam:TagInstanceProfile it, say) is a warning, and
// the command (op: "create" or "resume") goes on. The record keeps the role
// from every sweep that reads it.
func stampScheduleProfiles(ctx context.Context, api aws.LastLaunchStampAPI, profiles []string, op string) {
	_, failed := aws.StampLastLaunch(ctx, api, profiles)
	names := make([]string, 0, len(failed))
	for n := range failed {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(os.Stderr, "⚠️  could not stamp %s on instance profile %s (%v). The %s goes on. Once the schedule's "+
			"record is active it keeps the profile's role, but a role sweep that read the schedules before then could "+
			"still delete the role if it has been idle for 24 hours, and the schedule's launches with it would fail (#1802)\n",
			instancerole.LastLaunchTagKey, n, failed[n], op)
	}
}

// downloadScheduleParams reads the schedule rec's uploaded params with sc
// (ReadParams, as scheduler-handler reads them), in the infra account the
// schedule was created in. A variable so tests need no S3.
var downloadScheduleParams = func(ctx context.Context, sc *scheduler.Client, rec *scheduler.ScheduleRecord) (*ParamFileFormat, error) {
	b, err := sc.ReadParams(ctx, rec)
	if err != nil {
		return nil, err
	}
	var pf struct {
		Defaults map[string]interface{}   `yaml:"defaults"`
		Params   []map[string]interface{} `yaml:"params"`
	}
	// The uploaded file is JSON, which is also YAML; scheduler-handler
	// decodes it the same way.
	if err := yaml.Unmarshal(b, &pf); err != nil {
		return nil, fmt.Errorf("decode params: %w", err)
	}
	return &ParamFileFormat{Defaults: pf.Defaults, Params: pf.Params}, nil
}

// scheduleStatusClient says what is being done to the schedule and returns
// the client that pauses or resumes it.
func scheduleStatusClient(ctx context.Context, scheduleID, action string) (*scheduler.Client, error) {
	fmt.Fprintf(os.Stderr, "\n⏸️  %s Schedule\n", action)
	fmt.Fprintf(os.Stderr, "   Schedule ID: %s\n\n", scheduleID)

	// Load AWS config for spore-host-infra
	cfg, err := spawnconfig.LoadInfraAWSConfig(ctx, "us-east-1")
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Get account ID
	accountID, err := aws.NewClientFromConfig(cfg).GetAccountID(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get caller identity: %w", err)
	}

	// UpdateSchedule replaces the whole schedule, target included, so it
	// needs the same target CreateSchedule set.
	return scheduleTargetClient(cfg, accountID), nil
}

// scheduleTargetClient is the scheduler client for calls that set a
// schedule's target (create, pause, resume).
//
// The target is the one scheduler-handler, in the infra account's us-east-1
// (scheduler.TableRegion), whatever --region says: it is the only place the
// handler is deployed, next to the record it reads. --region is where the
// sweep's instances go, carried on the record (Region) for the orchestrator.
// This used to put --region in the ARN, so a schedule for any other region
// targeted a function that does not exist (#1383).
func scheduleTargetClient(cfg awssdk.Config, accountID string) *scheduler.Client {
	return scheduler.NewClient(cfg, scheduler.HandlerARN(accountID), scheduler.ExecutionRoleARN(accountID), accountID)
}

// Helper functions

type parsedParams struct {
	defaults map[string]interface{}
	params   []map[string]interface{}
	// unknownTopLevelKeys is every key in the file that is neither defaults:
	// nor params:. This parser is separate from pkg/params.ParseParamFile (the
	// `spawn launch --param-file` path) — it has its own struct, and its own
	// silent-drop bug (#530) — so it needs its own copy of the same detection,
	// decoding a second time into a generic map for exactly the reason
	// pkg/params/parser.go does.
	unknownTopLevelKeys []string
}

// scheduleSeed is a schedule's params seeded as far as reading takes them
// (prepareScheduleParams); finishScheduleParams seeds the rest and encodes
// them. Together they return the schedule's params with the launch keys the
// orchestrator needs seeded, encoded as the orchestrator reads them. The
// scheduler-handler stages these bytes, converted only from YAML to JSON, so
// whatever is not seeded here is not seeded at all.
//
// That includes each member's spored bootstrap and instance profile (#1323): a
// schedule's members launch through the same orchestrator as any detached
// sweep, which refuses a member with no bootstrap.
type scheduleSeed struct {
	pf   *ParamFileFormat // what is uploaded
	view *ParamFileFormat // the members' view, without the schedule-only keys
}

// prepareScheduleParams is the part of seeding a schedule's params that
// creates nothing, and so every refusal of its own: a profile the
// orchestrator cannot pass, each member's AMI (looked up, not created), and
// each member's bootstrap, with its guards and the VPC Block Public Access
// check. `spawn schedule create` runs it before it marks the lifecycle lease,
// so a create it refuses writes nothing, not even the lease (spawn#1722
// review); as `spawn schedule resume` refuses before it marks.
func prepareScheduleParams(ctx context.Context, client *aws.Client, p *parsedParams, region string, boot detachedBootstrap) (*scheduleSeed, error) {
	pf := &ParamFileFormat{Defaults: p.defaults, Params: p.params}
	if err := refuseUnpassableDetachedProfiles(pf); err != nil {
		return nil, err
	}
	if err := seedDetachedLaunchKeys(ctx, client, pf, &aws.LaunchConfig{}, region); err != nil {
		return nil, err
	}
	// The schedule's own settings sit in defaults: beside the launch keys
	// (getSweepName, getMaxConcurrent, getLaunchDelay); they are not member
	// settings, so the member configs are built without them. The bootstrap
	// does not read a member's instance profile beyond refusing one the
	// orchestrator cannot pass, so it renders the same before
	// finishScheduleParams settles the default one (as a detached launch's
	// does, before its prompt).
	view := &ParamFileFormat{Defaults: map[string]interface{}{}, Params: pf.Params}
	for k, v := range pf.Defaults {
		if !scheduleOnlyKeys[k] {
			view.Defaults[k] = v
		}
	}
	if err := seedDetachedBootstrap(view, aws.LaunchConfig{}, scheduledSweepIDPlaceholder, scheduleSweepName(p), boot); err != nil {
		return nil, err
	}
	return &scheduleSeed{pf: pf, view: view}, nil
}

// finishScheduleParams seeds what prepareScheduleParams left, which creates:
// spored's instance profile, for members with no iam_role (created if
// missing). Then it encodes the params. After the lease mark.
func finishScheduleParams(ctx context.Context, profiles sporedProfileEnsurer, s *scheduleSeed) ([]byte, error) {
	if err := ensureDetachedInstanceProfile(ctx, profiles, s.pf); err != nil {
		return nil, err
	}
	delete(s.pf.Defaults, detachedUserDataKey)
	if ud, ok := s.view.Defaults[detachedUserDataKey]; ok {
		s.pf.Defaults[detachedUserDataKey] = ud
	}
	return json.Marshal(s.pf)
}

// scheduleSweepName is the sweep name a schedule's runs carry: --name, else the
// file's defaults: sweep_name.
func scheduleSweepName(p *parsedParams) string {
	if scheduleName != "" {
		return scheduleName
	}
	return p.getSweepName()
}

// scheduleOnlyKeys are the defaults: keys a schedule reads for itself.
var scheduleOnlyKeys = map[string]bool{"sweep_name": true, "max_concurrent": true, "launch_delay": true}

func parseParamsFile(filename string) (*parsedParams, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}

	var result struct {
		Defaults map[string]interface{}   `yaml:"defaults"`
		Params   []map[string]interface{} `yaml:"params"`
	}

	if err := yaml.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}

	parsed := &parsedParams{
		defaults: result.Defaults,
		params:   result.Params,
	}

	var raw map[string]interface{}
	if err := yaml.Unmarshal(data, &raw); err == nil {
		for k := range raw {
			if k != "defaults" && k != "params" {
				parsed.unknownTopLevelKeys = append(parsed.unknownTopLevelKeys, k)
			}
		}
		sort.Strings(parsed.unknownTopLevelKeys)
	}

	return parsed, nil
}

func (p *parsedParams) getSweepName() string {
	if name, ok := p.defaults["sweep_name"].(string); ok {
		return name
	}
	return "sweep"
}

func (p *parsedParams) getMaxConcurrent() int {
	if max, ok := p.defaults["max_concurrent"].(int); ok {
		return max
	}
	return 10
}

func (p *parsedParams) getLaunchDelay() string {
	if delay, ok := p.defaults["launch_delay"].(string); ok {
		return delay
	}
	return "10s"
}

func buildScheduleExpression() string {
	if scheduleAt != "" {
		// One-time execution: at(YYYY-MM-DDTHH:mm:ss)
		return fmt.Sprintf("at(%s)", scheduleAt)
	}
	// Recurring execution: cron expression
	return fmt.Sprintf("cron(%s)", scheduleCron)
}

func calculateNextExecution(expr, tz string) time.Time {
	// For one-time schedules, parse the at() expression
	if strings.HasPrefix(expr, "at(") {
		timeStr := strings.TrimPrefix(strings.TrimSuffix(expr, ")"), "at(")
		t, err := time.Parse(time.RFC3339, timeStr)
		if err == nil {
			return t
		}
	}

	// For recurring schedules, return current time (Lambda will calculate next)
	return time.Now()
}
