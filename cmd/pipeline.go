package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	lambdasvc "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	spawnaws "github.com/spore-host/spawn/pkg/aws"
	spawnconfig "github.com/spore-host/spawn/pkg/config"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
	"github.com/spore-host/spawn/pkg/pipeline"
)

var pipelineCmd = &cobra.Command{
	Use:   "pipeline",
	Short: "Manage multi-stage pipelines",
	Long: `Manage multi-stage pipelines with DAG dependencies.

Pipelines allow you to orchestrate complex workflows where each stage runs on
separate instances with different instance types. Stages can depend on each other,
forming a directed acyclic graph (DAG).

Data can be passed between stages via:
- S3 (batch mode): Stage outputs uploaded to S3, downloaded by next stage
- Network streaming (real-time): Direct TCP/gRPC connections between stages`,
}

var validatePipelineCmd = &cobra.Command{
	Use:   "validate <file>",
	Short: "Validate a pipeline definition",
	Long: `Validate a pipeline definition file.

Checks:
- JSON syntax and structure
- Required fields present
- Stage dependencies valid (no circular dependencies)
- Instance types, regions, and other configuration valid`,
	Args: cobra.ExactArgs(1),
	RunE: runValidatePipeline,
}

var graphPipelineCmd = &cobra.Command{
	Use:   "graph <file>",
	Short: "Display pipeline DAG as ASCII art",
	Long: `Display the pipeline dependency graph as ASCII art.

Shows:
- Stage names and instance types
- Dependencies between stages
- Fan-out and fan-in patterns
- Data passing modes (S3 or streaming)`,
	Args: cobra.ExactArgs(1),
	RunE: runGraphPipeline,
}

var launchPipelineCmd = &cobra.Command{
	Use:   "launch <file>",
	Short: "Launch a pipeline",
	Long: `Launch a multi-stage pipeline.

The pipeline definition will be uploaded to S3 and a Lambda orchestrator
will be invoked to manage the pipeline execution.

Each launch is a new run with its own run id. A run's stage markers, outputs
and config live under <s3_prefix>/runs/<run-id>/, so a run never reads
another run's results, even under the same s3_prefix.

pipeline_id comes from the definition file, so launching the same file again
reuses it. If that pipeline has a run still in flight, launch refuses rather
than replacing the running pipeline's record. --replace cancels the run in
flight (its instances are terminated) and then starts the new one.

If the definition sets notification_email, the orchestrator emails it when the
run ends: completed, failed, or cancelled because its estimated cost passed
max_cost_usd. A cancel or --replace you ask for sends nothing. The mail comes
through an SNS topic, which emails the address a subscription confirmation when
the run starts; nothing is delivered until its link is followed.`,
	Args: cobra.ExactArgs(1),
	RunE: runLaunchPipeline,
}

var statusPipelineCmd = &cobra.Command{
	Use:   "status <pipeline-id>",
	Short: "Show pipeline status",
	Long: `Show the current status of a running or completed pipeline.

Displays:
- Overall pipeline status
- The current run id, which 'spawn pipeline collect --run' takes, and the
  pipeline's other runs found in its s3_bucket
- Per-stage progress
- Instance information
- Cost tracking

With --output json, prints the pipeline record with run_id and runs (every run
id found in S3, oldest first; null, with runs_error, when they could not be
listed).`,
	Args: cobra.ExactArgs(1),
	RunE: runStatusPipeline,
}

var collectPipelineCmd = &cobra.Command{
	Use:   "collect <pipeline-id>",
	Short: "Download pipeline results",
	Long: `Download the stage outputs of a pipeline run.

Downloads every stage's data_output files from the pipeline's s3_bucket, under
<s3_prefix>/runs/<run-id>/stages/<stage>/output/, to
<output-dir>/<stage>/<file>. A stage with instance_count > 1 keeps each
instance's files under its index: <output-dir>/<stage>/<index>/<file>. Stage
COMPLETE/FAILED markers are not downloaded.

The pipeline's latest run is collected unless --run names another run of the
same pipeline id. An object whose key would land outside --output-dir is
refused, and nothing is downloaded.

result_s3_bucket and result_s3_prefix are deprecated and ignored: nothing
writes there (#989).`,
	Args: cobra.ExactArgs(1),
	RunE: runCollectPipeline,
}

var listPipelineCmd = &cobra.Command{
	Use:   "list",
	Short: "List all pipelines",
	Long: `List all pipelines for the current user.

Shows pipeline ID, name, status, and cost.`,
	Args: cobra.NoArgs,
	RunE: runListPipeline,
}

var cancelPipelineCmd = &cobra.Command{
	Use:   "cancel <pipeline-id>",
	Short: "Cancel a running pipeline",
	Long: `Cancel a running pipeline and terminate all instances.

Sets the cancellation flag in DynamoDB. The orchestrator Lambda will
terminate all running instances and mark the pipeline as CANCELLED.`,
	Args: cobra.ExactArgs(1),
	RunE: runCancelPipeline,
}

var (
	flagSimpleGraph  bool
	flagGraphStats   bool
	flagJSONOutput   bool // deprecated: use --output json
	flagDetached     bool
	flagWait         bool
	flagWaitTimeout  time.Duration
	flagRegion       string
	flagOutputDir    string
	flagStage        string
	flagStatusFilter string
	flagCancelYes    bool
	flagReplace      bool
	flagCollectRun   string
)

func init() {
	rootCmd.AddCommand(pipelineCmd)
	pipelineCmd.AddCommand(validatePipelineCmd)
	pipelineCmd.AddCommand(graphPipelineCmd)
	pipelineCmd.AddCommand(launchPipelineCmd)
	pipelineCmd.AddCommand(statusPipelineCmd)
	pipelineCmd.AddCommand(collectPipelineCmd)
	pipelineCmd.AddCommand(listPipelineCmd)
	pipelineCmd.AddCommand(cancelPipelineCmd)
	cancelPipelineCmd.Flags().BoolVarP(&flagCancelYes, "yes", "y", false, "Skip the confirmation prompt")

	// Graph command flags
	graphPipelineCmd.Flags().BoolVar(&flagSimpleGraph, "simple", false, "Show simplified graph")
	graphPipelineCmd.Flags().BoolVar(&flagGraphStats, "stats", false, "Show graph statistics")
	graphPipelineCmd.Flags().BoolVar(&flagJSONOutput, "json", false, "Output as JSON")
	_ = graphPipelineCmd.Flags().MarkDeprecated("json", "use --output json instead")

	// Launch command flags
	// --detached is a historical no-op: pipeline launch invokes the orchestrator
	// Lambda and always returns immediately. Deprecated (still accepted so
	// existing scripts don't break); use --wait to block instead.
	launchPipelineCmd.Flags().BoolVar(&flagDetached, "detached", false, "Launch and return immediately")
	_ = launchPipelineCmd.Flags().MarkDeprecated("detached", "pipeline launch is always async; this flag has no effect (use --wait to block)")
	launchPipelineCmd.Flags().BoolVar(&flagWait, "wait", false,
		"Block until the pipeline reaches a terminal state, and exit non-zero if it did not succeed")
	launchPipelineCmd.Flags().DurationVar(&flagWaitTimeout, "wait-timeout", 24*time.Hour,
		"Give up waiting after this long (the pipeline keeps running; --wait then exits non-zero)")
	launchPipelineCmd.Flags().StringVar(&flagRegion, "region", "", "AWS region (default: from AWS config)")
	launchPipelineCmd.Flags().BoolVar(&flagReplace, "replace", false,
		"If the pipeline has a run in flight, cancel it (terminating its instances) and start a new run")

	// Collect command flags
	collectPipelineCmd.Flags().StringVar(&flagOutputDir, "output-dir", "./results", "Output directory for downloaded files")
	// Deprecated alias for --output-dir.
	collectPipelineCmd.Flags().StringVar(&flagOutputDir, "output", "./results", "Output directory for downloaded files")
	_ = collectPipelineCmd.Flags().MarkDeprecated("output", "use --output-dir instead")
	collectPipelineCmd.Flags().StringVar(&flagStage, "stage", "", "Download results from specific stage only")
	collectPipelineCmd.Flags().StringVar(&flagCollectRun, "run", "",
		"Run id to collect, as printed at launch (default: the pipeline's latest run)")

	// List command flags
	listPipelineCmd.Flags().StringVar(&flagStatusFilter, "status", "", "Filter by status (INITIALIZING, RUNNING, COMPLETED, FAILED, CANCELLED)")
	listPipelineCmd.Flags().BoolVar(&flagJSONOutput, "json", false, "Output as JSON")
	_ = listPipelineCmd.Flags().MarkDeprecated("json", "use --output json instead")
}

func runValidatePipeline(cmd *cobra.Command, args []string) error {
	file := args[0]

	// Load pipeline
	p, err := pipeline.LoadPipelineFromFile(file)
	if err != nil {
		return fmt.Errorf("load pipeline: %w", err)
	}

	// Validate
	if err := p.Validate(); err != nil {
		return fmt.Errorf("validation failed: %w", err)
	}
	warnPipelineDeprecations(p, os.Stderr)

	_, _ = fmt.Fprintf(os.Stdout, "✓ Pipeline is valid\n\n")
	_, _ = fmt.Fprintf(os.Stdout, "Pipeline: %s\n", p.PipelineName)
	_, _ = fmt.Fprintf(os.Stdout, "ID: %s\n", p.PipelineID)
	_, _ = fmt.Fprintf(os.Stdout, "Stages: %d\n", len(p.Stages))
	_, _ = fmt.Fprintf(os.Stdout, "S3 Bucket: %s\n", p.S3Bucket)

	// Show topological order
	order, err := p.GetTopologicalOrder()
	if err != nil {
		return fmt.Errorf("get topological order: %w", err)
	}
	_, _ = fmt.Fprintf(os.Stdout, "\nExecution order:\n")
	for i, stageID := range order {
		_, _ = fmt.Fprintf(os.Stdout, "  %d. %s\n", i+1, stageID)
	}

	// Show features
	_, _ = fmt.Fprintf(os.Stdout, "\nFeatures:\n")
	if p.HasStreamingStages() {
		_, _ = fmt.Fprintf(os.Stdout, "  • Network streaming enabled\n")
	}
	if p.HasEFAStages() {
		_, _ = fmt.Fprintf(os.Stdout, "  • EFA (Elastic Fabric Adapter) enabled\n")
	}
	if p.OnFailure == "stop" {
		_, _ = fmt.Fprintf(os.Stdout, "  • Stops on first failure\n")
	} else {
		_, _ = fmt.Fprintf(os.Stdout, "  • Continues on failure\n")
	}
	if p.MaxCostUSD != nil {
		_, _ = fmt.Fprintf(os.Stdout, "  • Budget limit: $%.2f\n", *p.MaxCostUSD)
	}
	if p.NotificationEmail != "" {
		_, _ = fmt.Fprintf(os.Stdout, "  • Email notifications to %s when the run ends\n", p.NotificationEmail)
	}

	return nil
}

func runGraphPipeline(cmd *cobra.Command, args []string) error {
	file := args[0]

	// Load pipeline
	p, err := pipeline.LoadPipelineFromFile(file)
	if err != nil {
		return fmt.Errorf("load pipeline: %w", err)
	}

	// Validate
	if err := p.Validate(); err != nil {
		return fmt.Errorf("validation failed: %w", err)
	}

	// JSON output
	if flagJSONOutput || getOutputFormat() == "json" {
		stats := p.GetGraphStats()
		data, err := json.MarshalIndent(stats, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal JSON: %w", err)
		}
		_, _ = fmt.Fprintf(os.Stdout, "%s\n", data)
		return nil
	}

	// Show statistics
	if flagGraphStats {
		stats := p.GetGraphStats()
		_, _ = fmt.Fprintf(os.Stdout, "Pipeline Statistics\n")
		_, _ = fmt.Fprintf(os.Stdout, "═══════════════════\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "Total stages:     %d\n", stats["total_stages"])
		_, _ = fmt.Fprintf(os.Stdout, "Total instances:  %d\n", stats["total_instances"])
		_, _ = fmt.Fprintf(os.Stdout, "Max fan-out:      %d\n", stats["max_fan_out"])
		_, _ = fmt.Fprintf(os.Stdout, "Max fan-in:       %d\n", stats["max_fan_in"])
		_, _ = fmt.Fprintf(os.Stdout, "Has streaming:    %v\n", stats["has_streaming"])
		_, _ = fmt.Fprintf(os.Stdout, "Has EFA:          %v\n\n", stats["has_efa"])
		return nil
	}

	// Render graph
	var graph string
	if flagSimpleGraph {
		graph, err = p.RenderSimpleGraph()
	} else {
		graph, err = p.RenderGraph()
	}
	if err != nil {
		return fmt.Errorf("render graph: %w", err)
	}

	_, _ = fmt.Fprintf(os.Stdout, "%s\n", graph)
	return nil
}

// warnPipelineDeprecations prints a warning for each deprecated field the
// definition sets.
func warnPipelineDeprecations(p *pipeline.Pipeline, w io.Writer) {
	for _, d := range p.Deprecations() {
		fmt.Fprintf(w, "⚠️  %s\n", d)
	}
}

// pipelineStageIAMConfig is the role config for a pipeline's stage instances:
// the pipeline's S3 data grant. CreateOrGetInstanceProfile adds the spored
// self-management baseline (tags, self-terminate) and SSM, and names the role
// after a hash of the policy, so pipelines sharing a bucket and prefix share
// one role rather than creating one per run.
func pipelineStageIAMConfig(p *pipeline.Pipeline) spawnaws.IAMRoleConfig {
	return spawnaws.IAMRoleConfig{
		TrustServices:    []string{"ec2"},
		InlinePolicyJSON: pipeline.StageDataPolicy(p.S3Bucket, p.S3Prefix),
		Tags:             map[string]string{"spawn:purpose": "pipeline"},
	}
}

func runLaunchPipeline(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	file := args[0]

	// Load and validate pipeline
	p, err := pipeline.LoadPipelineFromFile(file)
	if err != nil {
		return fmt.Errorf("load pipeline: %w", err)
	}

	if err := p.Validate(); err != nil {
		return fmt.Errorf("validation failed: %w", err)
	}
	warnPipelineDeprecations(p, os.Stderr)

	fmt.Fprintf(os.Stderr, "🚀 Launching pipeline: %s\n", p.PipelineName)
	fmt.Fprintf(os.Stderr, "   Pipeline ID: %s\n", p.PipelineID)
	fmt.Fprintf(os.Stderr, "   Stages: %d\n", len(p.Stages))
	if p.NotificationEmail != "" {
		fmt.Fprintf(os.Stderr, "   Notifications: %s. AWS emails it a subscription confirmation when the run starts; "+
			"nothing is delivered until the link in it is followed.\n", p.NotificationEmail)
	}
	fmt.Fprintln(os.Stderr)

	// Load AWS config
	region := flagRegion
	if region == "" {
		region = p.Stages[0].Region // Use first stage's region
		if region == "" {
			region = "us-east-1"
		}
	}

	cfg, err := spawnconfig.LoadInfraAWSConfig(ctx, region)
	if err != nil {
		return fmt.Errorf("load AWS config: %w", err)
	}
	store := pipeline.NewStore(dynamodb.NewFromConfig(cfg))

	// Refuse early, before creating anything, if the pipeline has a run in
	// flight. This read is only for the early message: the decision is the
	// conditional write below, which two concurrent launches cannot both pass.
	if !flagReplace {
		if existing, err := store.Get(ctx, p.PipelineID); err == nil && existing != nil && !existing.Status.IsTerminal() {
			return activeRunRefusal(&pipeline.ActiveRunError{PipelineID: p.PipelineID, Existing: existing})
		}
	}

	// Every launch is a new run (#943).
	runID, err := pipeline.NewRunID(time.Now())
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "   Run ID: %s\n\n", runID)

	// Get user account ID
	awsClient := spawnaws.NewClientFromConfig(cfg)
	userAccountID, err := awsClient.GetAccountID(ctx)
	if err != nil {
		return fmt.Errorf("get caller identity: %w", err)
	}

	// An efa_enabled stage on a type without EFA would fail at RunInstances,
	// mid-pipeline, after earlier stages had run and been billed. Checked here,
	// before anything is created, against EC2's own capability data (#956).
	if err := checkEFAStages(ctx, p, awsClient.ValidateInstanceTypeForEFAInRegion); err != nil {
		return err
	}
	// VPC Block Public Access (#1691), before anything is created.
	warnPipelineBlockPublicAccess(ctx, p, func(ctx context.Context, cfg spawnaws.LaunchConfig) (spawnaws.BPACheck, error) {
		return pipelineBPACheck(ctx, awsClient, cfg)
	}, os.Stderr)

	// Leave no trace (spawn#1721): mark spawn active in the lifecycle lease
	// before anything is created for the run or it is handed to the
	// orchestrator, so a teardown holding a stage region's lease is waited
	// for, and one that has not begun sees spawn in use. The reaper counts
	// the run as activity only once its record is written, below.
	//
	// The mark is made with cfg, in cfg's account: the orchestrator is
	// invoked there and launches the stages there, with its own role. In
	// spore.host's infra account Mark marks nothing, as no idle teardown
	// runs there; where the infra credentials are the caller's own (a
	// self-hosted or single-account deployment) a teardown can claim the
	// account, and the mark fences it. After the read-only refusals above
	// (an active run, a stage type without EFA), so a launch they refuse
	// writes nothing. A teardown still running in one of the scopes after
	// the mark's wait (up to 10 minutes for each scope a teardown holds)
	// refuses the launch (spawn#1726): it creates no instance, profile or
	// record; scopes already marked stay marked for up to an hour.
	if err := lifecyclemark.Mark(ctx, cfg, pipelineLeaseScopes(p, region)...); err != nil {
		return err
	}

	// The stages' instance profile, scoped to the pipeline's bucket and prefix.
	// The shared default spored profile has no access to pipeline data, so the
	// stages could neither read their inputs nor write outputs or markers
	// (#911). Created here, with the caller's credentials, as `spawn task run`
	// does, so the orchestrator Lambda needs only iam:PassRole on it.
	fmt.Fprintf(os.Stderr, "🔐 Preparing the stage instance profile...\n")
	instanceProfile, err := pipelineStageProfiles(awsClient).CreateOrGetInstanceProfile(ctx, pipelineStageIAMConfig(p))
	if err != nil {
		return fmt.Errorf("create stage instance profile: %w", err)
	}
	fmt.Fprintf(os.Stderr, "✓ Instance profile: %s\n\n", instanceProfile)

	// Step 1: Upload pipeline definition to S3
	fmt.Fprintf(os.Stderr, "📤 Uploading pipeline definition to S3...\n")
	s3Client := s3.NewFromConfig(cfg)
	bucketName := fmt.Sprintf("spawn-pipelines-%s", region)
	// Per run: a second launch used to overwrite the first run's definition
	// here, which that run's orchestrator re-reads on every cold start (#943).
	s3Key := fmt.Sprintf("pipelines/%s/runs/%s/config.json", p.PipelineID, runID)

	pipelineJSON, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal pipeline: %w", err)
	}

	_, err = s3Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(bucketName),
		Key:         aws.String(s3Key),
		Body:        bytes.NewReader(pipelineJSON),
		ContentType: aws.String("application/json"),
	})
	if err != nil {
		return fmt.Errorf("upload to S3: %w", err)
	}
	fmt.Fprintf(os.Stderr, "✓ Uploaded to s3://%s/%s\n\n", bucketName, s3Key)

	// Step 2: Create DynamoDB record
	fmt.Fprintf(os.Stderr, "💾 Creating pipeline orchestration record...\n")

	// The run's record, with every setting the orchestrator reads from it
	// rather than from the definition: notification_email among them, which
	// this used to leave out (#1733).
	state := pipeline.NewRunState(p, pipeline.RunInfo{
		RunID:           runID,
		UserID:          userAccountID,
		ConfigKey:       fmt.Sprintf("s3://%s/%s", bucketName, s3Key),
		InstanceProfile: instanceProfile,
		CreatedAt:       time.Now().UTC(),
	})

	if err := createPipelineRecord(ctx, store, state, flagReplace, os.Stderr); err != nil {
		// Nothing will read this run's definition.
		_, _ = s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucketName), Key: aws.String(s3Key)})
		var active *pipeline.ActiveRunError
		if errors.As(err, &active) {
			return activeRunRefusal(active)
		}
		return fmt.Errorf("create DynamoDB record: %w", err)
	}
	fmt.Fprintf(os.Stderr, "✓ Created orchestration record\n\n")

	// Step 3: Invoke Lambda orchestrator
	fmt.Fprintf(os.Stderr, "⚡ Invoking pipeline orchestrator Lambda...\n")
	lambdaClient := lambdasvc.NewFromConfig(cfg)
	functionName := "spawn-pipeline-orchestrator"

	payload := map[string]string{
		"pipeline_id": p.PipelineID,
		"run_id":      runID,
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal Lambda payload: %w", err)
	}

	_, err = lambdaClient.Invoke(ctx, &lambdasvc.InvokeInput{
		FunctionName:   aws.String(functionName),
		InvocationType: lambdatypes.InvocationTypeEvent, // Asynchronous
		Payload:        payloadJSON,
	})
	if err != nil {
		return fmt.Errorf("invoke Lambda: %w", err)
	}
	fmt.Fprintf(os.Stderr, "✓ Lambda orchestrator invoked\n\n")

	fmt.Fprintf(os.Stderr, "✅ Pipeline launched successfully!\n\n")
	fmt.Fprintf(os.Stderr, "Pipeline ID: %s\n\n", p.PipelineID)
	fmt.Fprintf(os.Stderr, "To check status:\n")
	fmt.Fprintf(os.Stderr, "  spawn pipeline status %s\n\n", p.PipelineID)
	fmt.Fprintf(os.Stderr, "To collect results:\n")
	fmt.Fprintf(os.Stderr, "  spawn pipeline collect %s --output ./results/\n", p.PipelineID)

	// Output just the pipeline ID to stdout for scripting
	_, _ = fmt.Fprintf(os.Stdout, "%s\n", p.PipelineID)

	if flagWait {
		return waitForPipeline(ctx, store, p.PipelineID, flagWaitTimeout)
	}
	return nil
}

// pipelineLeaseScopes is what `spawn pipeline launch` marks in the lifecycle
// lease (spawn#1721): each stage's region (EffectiveRegion, where the
// orchestrator launches it) and the orchestrator's own region (where it
// runs, and creates the run's notification topic), once each, sorted, then
// the global scope, for the stage instance profile and its role.
func pipelineLeaseScopes(p *pipeline.Pipeline, orchestratorRegion string) []string {
	seen := map[string]bool{}
	var regions []string
	add := func(r string) {
		if r != "" && !seen[r] {
			seen[r] = true
			regions = append(regions, r)
		}
	}
	add(orchestratorRegion)
	for i := range p.Stages {
		add(p.Stages[i].EffectiveRegion())
	}
	sort.Strings(regions)
	return append(regions, lifecyclemark.ScopeGlobal)
}

// stageProfileCreator creates the stages' instance profile.
type stageProfileCreator interface {
	CreateOrGetInstanceProfile(ctx context.Context, cfg spawnaws.IAMRoleConfig) (string, error)
}

// pipelineStageProfiles is what creates the stages' instance profile: the
// launch's AWS client. A seam so a test can run a launch through to the
// orchestrator invoke without IAM.
var pipelineStageProfiles = func(client *spawnaws.Client) stageProfileCreator { return client }

// pipelineBPACheck is aws.Client.CheckLaunchBlockPublicAccess. A seam so
// tests need no AWS.
var pipelineBPACheck = func(ctx context.Context, client *spawnaws.Client, cfg spawnaws.LaunchConfig) (spawnaws.BPACheck, error) {
	return client.CheckLaunchBlockPublicAccess(ctx, cfg)
}

// warnPipelineBlockPublicAccess warns, per stage region, image and EFA
// setting, when VPC Block Public Access would block the pipeline's stages
// (#1691 third review): the orchestrator launches each later into its
// region's default VPC with a public IP and does not check BPA. A warning,
// not a refusal: the stages launch later, maybe after the account owner has
// added an exclusion, and the stage spec has no subnet to move them to.
func warnPipelineBlockPublicAccess(ctx context.Context, p *pipeline.Pipeline, check func(context.Context, spawnaws.LaunchConfig) (spawnaws.BPACheck, error), out io.Writer) {
	type group struct {
		cfg    spawnaws.LaunchConfig
		stages []string
	}
	var groups []*group
	byKey := map[string]*group{}
	for i := range p.Stages {
		st := &p.Stages[i]
		key := fmt.Sprintf("%s|%s|%v", st.EffectiveRegion(), st.AMI, st.EFAEnabled)
		g := byKey[key]
		if g == nil {
			// A stage names no subnet and has a public IP, so the check's
			// own text names neither as a way out (#1702).
			g = &group{cfg: spawnaws.LaunchConfig{Region: st.EffectiveRegion(), AMI: st.AMI, InstanceType: st.InstanceType, EFAEnabled: st.EFAEnabled,
				BlockPublicAccessRemedies: spawnaws.BPARemedies{NoSubnetChoice: true, PublicIPOnly: true}}}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.stages = append(g.stages, st.StageID)
	}
	for _, g := range groups {
		stages, region := strings.Join(g.stages, ", "), g.cfg.Region
		c, err := check(ctx, g.cfg)
		switch {
		case err != nil:
			fmt.Fprintf(out, "⚠️  could not check VPC Block Public Access in %s for stage(s) %s (%v). If it blocks them, they cannot "+
				"reach S3 or EC2 and retire at boot. More: %s\n", region, stages, err, spawnaws.BlockPublicAccessDocURL)
		case c.Blocked:
			vpc := c.Target.VPCID
			if vpc == "" {
				vpc = "<vpc-id>"
			}
			fmt.Fprintf(out, "⚠️  VPC Block Public Access is %s in %s and blocks stage(s) %s: the orchestrator launches them later into "+
				"the default VPC %s with a public IP, without checking BPA, so they cannot reach S3 or EC2 and retire at boot. A stage "+
				"names no subnet, so ask the account owner for an allow-bidirectional exclusion on that VPC, which weakens the control "+
				"they chose:\n    aws ec2 create-vpc-block-public-access-exclusion --region %s --vpc-id %s --internet-gateway-exclusion-mode allow-bidirectional\n"+
				"   More: %s\n", c.BPA.Mode, region, stages, vpc, region, vpc, spawnaws.BlockPublicAccessDocURL)
		case c.Unknown != "":
			fmt.Fprintf(out, "⚠️  VPC Block Public Access is %s in %s, and %s. If it blocks stage(s) %s, they cannot reach S3 or EC2 "+
				"and retire at boot. More: %s\n", c.BPA.Mode, region, c.Unknown, stages, spawnaws.BlockPublicAccessDocURL)
		}
	}
}

// checkEFAStages checks every efa_enabled stage's instance type supports EFA in
// the stage's region, with check (EC2 DescribeInstanceTypes, through pkg/aws).
func checkEFAStages(ctx context.Context, p *pipeline.Pipeline, check func(ctx context.Context, instanceType, region string) error) error {
	for i := range p.Stages {
		st := &p.Stages[i]
		if !st.EFAEnabled {
			continue
		}
		if err := check(ctx, st.InstanceType, st.EffectiveRegion()); err != nil {
			return fmt.Errorf("stage %s has efa_enabled: %w", st.StageID, err)
		}
	}
	return nil
}

// pipelineRecordStore is the slice of pipeline.Store that creating a run's
// record needs, so the --replace sequence is testable without DynamoDB.
type pipelineRecordStore interface {
	Put(ctx context.Context, state *pipeline.PipelineState) error
	Replace(ctx context.Context, state *pipeline.PipelineState, prevRunID string) error
	Get(ctx context.Context, pipelineID string) (*pipeline.PipelineState, error)
	SetCancelRequestedForRun(ctx context.Context, pipelineID, runID string) error
}

// How long --replace waits for the run it cancelled to finish, and how often it
// looks. The orchestrator polls every 10s and then terminates the instances.
var (
	replaceCancelWait = 5 * time.Minute
	replacePollEvery  = 5 * time.Second
)

// createPipelineRecord writes the new run's record. Without replace it is a
// conditional create that fails with *pipeline.ActiveRunError if a run is in
// flight. With replace, the run in flight is cancelled first and given
// replaceCancelWait to finish, so its own orchestrator terminates its instances
// and records it CANCELLED; then the new record replaces it, conditionally on
// it still being that run.
//
// If the old run has not finished by then, it is replaced anyway: its
// orchestrator, on its next poll, sees the record now belongs to another run,
// terminates its own instances and stops, and the instances' TTL tags are the
// backstop if it is not running at all.
func createPipelineRecord(ctx context.Context, store pipelineRecordStore, state *pipeline.PipelineState, replace bool, out io.Writer) error {
	err := store.Put(ctx, state)
	var active *pipeline.ActiveRunError
	if !errors.As(err, &active) || !replace {
		return err
	}
	prev := active.Existing
	if prev == nil {
		return fmt.Errorf("%w, and it could not be read to cancel it", active)
	}

	fmt.Fprintf(out, "⚠️  Cancelling run %q of pipeline %s (status %s) to replace it...\n", prev.RunID, prev.PipelineID, prev.Status)
	if !prev.CancelRequested {
		if err := store.SetCancelRequestedForRun(ctx, prev.PipelineID, prev.RunID); err != nil {
			return fmt.Errorf("cancel the run in flight: %w", err)
		}
	}

	deadline := time.Now().Add(replaceCancelWait)
	for {
		cur, err := store.Get(ctx, prev.PipelineID)
		if err == nil && (cur == nil || cur.RunID != prev.RunID || cur.Status.IsTerminal()) {
			if cur != nil && cur.RunID == prev.RunID {
				fmt.Fprintf(out, "✓ Run %q finished %s\n", prev.RunID, cur.Status)
			}
			break
		}
		if time.Now().After(deadline) {
			fmt.Fprintf(out, "⚠️  Run %q has not finished after %s; replacing it anyway. Its orchestrator "+
				"terminates its instances when it sees it was replaced, and their TTL is the backstop.\n",
				prev.RunID, replaceCancelWait)
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(replacePollEvery):
		}
	}
	return store.Replace(ctx, state, prev.RunID)
}

// activeRunRefusal is the error a launch over a run in flight reports.
func activeRunRefusal(active *pipeline.ActiveRunError) error {
	return fmt.Errorf("%w.\n\nLaunching again would replace that run's record. Either wait for it "+
		"(spawn pipeline status %s), cancel it (spawn pipeline cancel %s), or launch with --replace "+
		"to cancel it and start a new run", active, active.PipelineID, active.PipelineID)
}

// pipelineGetter is the slice of the store waitForPipeline needs, so the wait
// loop is testable without DynamoDB.
type pipelineGetter interface {
	Get(ctx context.Context, pipelineID string) (*pipeline.PipelineState, error)
}

// waitForPipelinePollInterval is how often --wait re-reads the pipeline's state.
// Pipelines run for minutes to hours and the read is a single GetItem, so this is
// about not hammering DynamoDB rather than about latency.
var waitForPipelinePollInterval = 15 * time.Second

// waitForPipeline blocks until the pipeline reaches a terminal state, returning
// a non-nil error unless it succeeded.
//
// --wait existed as a registered flag that was never read (#807): the launch path
// invokes the orchestrator with InvocationType: Event and returned immediately,
// so a CI step written as
//
//	spawn pipeline launch p.json --wait && ./collect-results.sh
//
// exited 0 at once and ran the next step against a pipeline that had not started.
// Exiting non-zero on FAILED is the half that makes the flag worth having; a
// version that merely blocked would still let that `&&` succeed on a failed run.
func waitForPipeline(ctx context.Context, store pipelineGetter, pipelineID string, timeout time.Duration) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	fmt.Fprintf(os.Stderr, "\nWaiting for pipeline %s (poll every %s, giving up after %s)...\n",
		pipelineID, waitForPipelinePollInterval, timeout)

	ticker := time.NewTicker(waitForPipelinePollInterval)
	defer ticker.Stop()

	var lastStatus pipeline.PipelineStatus
	for {
		state, err := store.Get(ctx, pipelineID)
		switch {
		case err != nil:
			// A transient read failure must not be reported as a pipeline
			// failure; keep polling until the deadline and say what happened.
			fmt.Fprintf(os.Stderr, "  (status read failed: %v — retrying)\n", err)
		case state == nil:
			// The orchestrator writes the record asynchronously, so "not there
			// yet" is normal immediately after launch.
			fmt.Fprintf(os.Stderr, "  (pipeline record not written yet — retrying)\n")
		default:
			if state.Status != lastStatus {
				fmt.Fprintf(os.Stderr, "  %s — %d/%d stages\n",
					state.Status, state.CompletedStages, state.TotalStages)
				lastStatus = state.Status
			}
			if state.Status.IsTerminal() {
				if state.Status.Succeeded() {
					fmt.Fprintf(os.Stderr, "\n✅ Pipeline %s completed\n", pipelineID)
					return nil
				}
				return fmt.Errorf("pipeline %s finished %s (%d/%d stages completed, %d failed)",
					pipelineID, state.Status, state.CompletedStages, state.TotalStages, state.FailedStages)
			}
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("gave up waiting for pipeline %s after %s (last status %q) — it is still "+
				"running; check with `spawn pipeline status %s`",
				pipelineID, timeout, lastStatus, pipelineID)
		case <-ticker.C:
		}
	}
}

func runStatusPipeline(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	pipelineID := args[0]

	// Load AWS config
	cfg, err := spawnconfig.LoadInfraAWSConfig(ctx, "")
	if err != nil {
		return fmt.Errorf("load AWS config: %w", err)
	}

	// Query DynamoDB for pipeline state
	state, err := pipeline.NewStore(dynamodb.NewFromConfig(cfg)).Get(ctx, pipelineID)
	if err != nil {
		return fmt.Errorf("query DynamoDB: %w", err)
	}
	if state == nil {
		return fmt.Errorf("pipeline not found: %s", pipelineID)
	}

	runs, runsErr := statusRunIDs(ctx, s3.NewFromConfig(cfg), state)
	return writePipelineStatus(os.Stdout, os.Stderr, state, runs, runsErr, getOutputFormat() == "json")
}

// statusRunIDs lists the runs of the pipeline that have data in its s3_bucket,
// for `spawn pipeline status` (#1014). One ListObjectsV2 of common prefixes per
// 1000 runs.
func statusRunIDs(ctx context.Context, client s3.ListObjectsV2APIClient, state *pipeline.PipelineState) ([]string, error) {
	if state.S3Bucket == "" {
		return []string{}, nil
	}
	return pipeline.ListRunIDs(ctx, client, state.S3Bucket, state.S3Prefix)
}

// pipelineStatusView is `spawn pipeline status --output json`: the pipeline
// record, with run_id always present (it is omitted from the record when
// empty, on records written before run ids) and the run ids found in S3,
// oldest first. runs is null, and runs_error says why, when they could not be
// listed.
type pipelineStatusView struct {
	*pipeline.PipelineState
	RunID     string   `json:"run_id"`
	Runs      []string `json:"runs"`
	RunsError string   `json:"runs_error,omitempty"`
}

// statusOtherRunsShown caps the "Other runs" line; JSON lists every run.
const statusOtherRunsShown = 10

// writePipelineStatus renders `spawn pipeline status`. The text header names
// the run id, which `spawn pipeline collect --run` takes, and the pipeline's
// other runs (#1014); it used to show neither, so the id was only in the
// record.
func writePipelineStatus(out, errOut io.Writer, state *pipeline.PipelineState, runs []string, runsErr error, asJSON bool) error {
	if asJSON {
		view := pipelineStatusView{PipelineState: state, RunID: state.RunID, Runs: runs}
		if runsErr != nil {
			view.Runs = nil
			view.RunsError = runsErr.Error()
		}
		data, err := json.MarshalIndent(view, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal JSON: %w", err)
		}
		_, _ = fmt.Fprintf(out, "%s\n", data)
		return nil
	}

	_, _ = fmt.Fprintf(out, "Pipeline: %s\n", state.PipelineName)
	_, _ = fmt.Fprintf(out, "ID: %s\n", state.PipelineID)
	if state.RunID != "" {
		_, _ = fmt.Fprintf(out, "Run: %s\n", state.RunID)
	} else {
		_, _ = fmt.Fprintf(out, "Run: - (launched before run ids; collect it without --run)\n")
	}
	_, _ = fmt.Fprintf(out, "Status: %s\n", state.Status)
	_, _ = fmt.Fprintf(out, "Created: %s\n", state.CreatedAt.Format(time.RFC3339))
	_, _ = fmt.Fprintf(out, "Updated: %s\n", state.UpdatedAt.Format(time.RFC3339))
	if runsErr != nil {
		_, _ = fmt.Fprintf(errOut, "⚠️  Could not list this pipeline's other runs: %v\n", runsErr)
	} else {
		var others []string
		for _, id := range runs {
			if id != state.RunID {
				others = append(others, id)
			}
		}
		if len(others) > 0 {
			shown, older := others, 0
			if len(others) > statusOtherRunsShown {
				older = len(others) - statusOtherRunsShown
				shown = others[older:] // the newest: run ids sort by launch time
			}
			// Newest first, so the line reads back from the current run.
			_, _ = fmt.Fprintf(out, "Other runs:")
			for i := len(shown) - 1; i >= 0; i-- {
				_, _ = fmt.Fprintf(out, " %s", shown[i])
			}
			if older > 0 {
				_, _ = fmt.Fprintf(out, " (and %d older; --output json lists all)", older)
			}
			_, _ = fmt.Fprintf(out, "\n  collect one with: spawn pipeline collect %s --run <run-id>\n", state.PipelineID)
		}
	}
	_, _ = fmt.Fprintf(out, "\n")

	// Progress
	_, _ = fmt.Fprintf(out, "Progress: %d/%d stages completed", state.CompletedStages, state.TotalStages)
	if state.FailedStages > 0 {
		_, _ = fmt.Fprintf(out, " (%d failed)", state.FailedStages)
	}
	_, _ = fmt.Fprintf(out, "\n")

	// Cost: an estimate at on-demand rates (#930), and labelled as one.
	_, _ = fmt.Fprintf(out, "Estimated cost: $%.2f", state.CurrentCostUSD)
	if state.MaxCostUSD != nil && *state.MaxCostUSD > 0 {
		_, _ = fmt.Fprintf(out, " / $%.2f", *state.MaxCostUSD)
	}
	_, _ = fmt.Fprintf(out, " (finished stages, at on-demand rates)\n\n")

	// Stages table
	if len(state.Stages) > 0 {
		_, _ = fmt.Fprintf(out, "STAGE                STATUS       INSTANCES  EST COST  DURATION\n")
		_, _ = fmt.Fprintf(out, "─────────────────────────────────────────────────────────────────\n")
		for _, stage := range state.Stages {
			// Calculate duration
			duration := ""
			if stage.LaunchedAt != nil {
				if stage.CompletedAt != nil {
					duration = formatDurationFromTime(stage.CompletedAt.Sub(*stage.LaunchedAt))
				} else {
					duration = formatDurationFromTime(time.Since(*stage.LaunchedAt))
				}
			}

			instanceStr := "-"
			if len(stage.Instances) > 0 {
				instanceStr = fmt.Sprintf("%d", len(stage.Instances))
			}

			costStr := "-"
			if stage.StageCostUSD > 0 {
				costStr = fmt.Sprintf("$%.2f", stage.StageCostUSD)
			}

			_, _ = fmt.Fprintf(out, "%-20s %-12s %-10s %-9s %s\n",
				truncate(stage.StageID, 20), stage.Status, instanceStr, costStr, duration)
		}
	}

	return nil
}

// Helper functions for extracting fields
func formatDurationFromTime(duration time.Duration) string {
	if duration < time.Minute {
		return fmt.Sprintf("%ds", int(duration.Seconds()))
	} else if duration < time.Hour {
		return fmt.Sprintf("%dm", int(duration.Minutes()))
	}
	return fmt.Sprintf("%.1fh", duration.Hours())
}

func runCollectPipeline(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	pipelineID := args[0]

	fmt.Fprintf(os.Stderr, "📦 Collecting results for pipeline: %s\n", pipelineID)
	fmt.Fprintf(os.Stderr, "   Output directory: %s\n\n", flagOutputDir)

	// Load AWS config
	cfg, err := spawnconfig.LoadInfraAWSConfig(ctx, "")
	if err != nil {
		return fmt.Errorf("load AWS config: %w", err)
	}

	// Query DynamoDB for pipeline state
	state, err := pipeline.NewStore(dynamodb.NewFromConfig(cfg)).Get(ctx, pipelineID)
	if err != nil {
		return fmt.Errorf("query DynamoDB: %w", err)
	}
	if state == nil {
		return fmt.Errorf("pipeline not found: %s", pipelineID)
	}

	return pipeline.CollectRunOutputs(ctx, s3.NewFromConfig(cfg), state, pipeline.CollectOptions{
		RunID:     flagCollectRun,
		StageID:   flagStage,
		OutputDir: flagOutputDir,
	}, os.Stderr)
}

func runListPipeline(cmd *cobra.Command, args []string) error {
	ctx := context.Background()

	// Load AWS config
	cfg, err := spawnconfig.LoadInfraAWSConfig(ctx, "")
	if err != nil {
		return fmt.Errorf("load AWS config: %w", err)
	}

	// Get user account ID for filtering
	userAccountID, err := spawnaws.NewClientFromConfig(cfg).GetAccountID(ctx)
	if err != nil {
		return fmt.Errorf("get caller identity: %w", err)
	}

	// Query DynamoDB for the caller's pipelines
	pipelines, err := pipeline.NewStore(dynamodb.NewFromConfig(cfg)).ListByUser(ctx, userAccountID)
	if err != nil {
		return fmt.Errorf("scan DynamoDB: %w", err)
	}

	// Filter by status if specified
	if flagStatusFilter != "" {
		filtered := pipelines[:0]
		for _, p := range pipelines {
			if string(p.Status) == flagStatusFilter {
				filtered = append(filtered, p)
			}
		}
		pipelines = filtered
	}

	if len(pipelines) == 0 {
		_, _ = fmt.Fprintf(os.Stdout, "No pipelines found\n")
		return nil
	}

	// JSON output
	if flagJSONOutput || getOutputFormat() == "json" {
		data, err := json.MarshalIndent(pipelines, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal JSON: %w", err)
		}
		_, _ = fmt.Fprintf(os.Stdout, "%s\n", data)
		return nil
	}

	// Table output
	_, _ = fmt.Fprintf(os.Stdout, "PIPELINE ID                    NAME                          STATUS       EST COST  CREATED\n")
	_, _ = fmt.Fprintf(os.Stdout, "──────────────────────────────────────────────────────────────────────────────────────────────────\n")
	for _, p := range pipelines {
		// Format created time
		createdTime := "-"
		if !p.CreatedAt.IsZero() {
			createdTime = p.CreatedAt.Format("2006-01-02 15:04")
		}

		costStr := fmt.Sprintf("$%.2f", p.CurrentCostUSD)

		_, _ = fmt.Fprintf(os.Stdout, "%-30s %-29s %-12s %-9s %s\n",
			truncate(p.PipelineID, 30),
			truncate(p.PipelineName, 29),
			string(p.Status),
			costStr,
			createdTime)
	}

	return nil
}

func runCancelPipeline(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	pipelineID := args[0]

	if !confirmYes(flagCancelYes, fmt.Sprintf("Cancel pipeline %s and terminate its instances? This cannot be undone.", pipelineID)) {
		return newAborted("aborted: the pipeline was left unchanged")
	}

	fmt.Fprintf(os.Stderr, "⚠️  Cancelling pipeline: %s\n", pipelineID)

	// Load AWS config
	cfg, err := spawnconfig.LoadInfraAWSConfig(ctx, "")
	if err != nil {
		return fmt.Errorf("load AWS config: %w", err)
	}

	// Set cancellation flag in DynamoDB
	if err := pipeline.NewStore(dynamodb.NewFromConfig(cfg)).SetCancelRequested(ctx, pipelineID); err != nil {
		return fmt.Errorf("update DynamoDB: %w", err)
	}

	fmt.Fprintf(os.Stderr, "✓ Cancellation requested\n\n")
	fmt.Fprintf(os.Stderr, "The orchestrator Lambda will terminate all running instances.\n")
	fmt.Fprintf(os.Stderr, "This may take a few minutes.\n\n")
	fmt.Fprintf(os.Stderr, "To check status:\n")
	fmt.Fprintf(os.Stderr, "  spawn pipeline status %s\n", pipelineID)

	return nil
}
