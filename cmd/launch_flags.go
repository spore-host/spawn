package cmd

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spore-host/spawn/pkg/aws"
	spawnconfig "github.com/spore-host/spawn/pkg/config"
	"github.com/spore-host/spawn/pkg/egressproxy"
)

var (
	// Instance config
	instanceType string
	region       string
	az           string
	ami          string
	osFlag       string
	nestedVirt   bool
	imdsHopLimit int
	allowCIDR    string

	// Network (empty = auto-create)
	vpcID    string
	subnetID string
	sgIDs    []string

	// SSH key
	keyPair string

	// Behavior
	spot                 bool
	spotMaxPrice         string
	useReservation       bool
	reservationID        string
	capacityBlock        bool
	hibernate            bool
	ttl                  string
	idleTimeout          string
	hibernateOnIdle      bool
	onIdle               string
	preStop              string
	preStopTimeout       string
	spotWebhookURL       string
	completionWebhookURL string
	webhookCorrelation   string
	webhookTimeout       string
	onComplete           string
	completionFile       string
	completionDelay      string
	sessionTimeout       string

	// Meta
	name             string
	userData         string
	userDataFile     string
	dnsName          string
	dnsDomain        string
	dnsAPIEndpoint   string
	dnsFunctionARN   string
	noDNS            bool
	noTimeout        bool
	slackWorkspaceID string // for lifecycle notifications via spore-bot
	notifyPlatform   string // chat platform for lifecycle notifications: slack (default) / teams / discord (#2)
	activePorts      string // comma-separated ports to monitor for active connections (e.g. "8787,8888")
	activeProcesses  string // comma-separated process names to monitor (e.g. "rsession,jupyter")

	// spored settings it reads from tags at boot (#1308)
	idleCPUThreshold string // "" = spored's 5%; a string so an explicit 0 is seen and refused
	metricsEnabled   bool
	metricsPort      int
	metricsBind      string
	metricsPath      string
	tracingEnabled   bool
	tracingExporter  string
	tracingSampling  string // "" = spored's 0.1; a string so an explicit 0 is kept

	// Job array
	count         int
	jobArrayName  string
	instanceNames string
	command       string
	minViable     int // job array: min members that must come up (default 1 = per-member independent)

	// MPI
	mpiEnabled            bool
	mpiProcessesPerNode   int
	mpiCommand            string
	mpiSkipInstall        bool
	mpiPlacementGroup     string
	mpiAutoPlacementGroup bool
	efaEnabled            bool
	efaInterfaces         int
	efaSecondaryType      string
	efaGroup              string
	noPublicIP            bool
	allowMissingEndpoints bool
	// allowBlockPublicAccess is --allow-block-public-access (#1691).
	allowBlockPublicAccess bool
	bootstrapEgress        string
	egressProxyIdle        time.Duration

	// Shared storage
	efsID           string
	efsMountPoint   string
	efsProfile      string
	efsMountOptions string

	// Attached EBS data volumes from snapshots (#144)
	attachVolumes []string

	// FSx Lustre
	fsxCreate          bool
	fsxLifecycle       string // ephemeral | durable — REQUIRED with --fsx-create (#193)
	fsxTTL             string // required when --fsx-lifecycle=durable
	fsxID              string
	fsxSkipValidate    bool
	fsxRecall          string
	fsxStorageCapacity int32
	fsxThroughput      int32
	fsxS3Bucket        string
	fsxImportPath      string
	fsxExportPath      string
	fsxMountPoint      string

	// Parameter sweep
	paramFile              string
	params                 string
	cartesian              bool
	maxConcurrent          int
	maxConcurrentAuto      bool
	maxConcurrentPerRegion int
	launchDelay            string
	detach                 bool
	noDetach               bool
	sweepName              string
	estimateOnly           bool
	autoYes                bool
	distributionMode       string
	budget                 float64
	costLimit              float64
	// allowCostLimitOverrun lets a launch proceed when the storage it creates
	// exceeds --cost-limit on its own (#616). Explicit, because the alternative
	// to refusing is what #613 did: respect the cap to the letter while
	// committing ~70x it in storage the cap never counted.
	allowCostLimitOverrun bool

	// Region constraints
	regionsInclude    []string
	regionsExclude    []string
	regionsGeographic []string

	// Batch queue
	batchQueueFile string
	queueTemplate  string
	templateVars   map[string]string

	// IAM
	iamRole            string
	iamPolicy          []string
	iamManagedPolicies []string
	iamPolicyFile      string
	iamTrustServices   []string
	iamRoleTags        []string
	iamAllowFullAccess bool

	// s3ReadBuckets / s3WriteBuckets name the S3 buckets this launch's workload
	// needs, so spawn can grant exactly those (#614).
	//
	// `spawn task run` already does this: it derives a least-privilege policy from
	// the spec's DECLARED inputs/outputs (pkg/taskiam's StagingPolicy). A
	// --command is an opaque shell string, so nothing can be derived from it —
	// which is why a launch reading the caller's own bucket used to 403, and why
	// the only workarounds were --iam-policy s3:ReadOnly (Resource "*": every
	// bucket in the account) or AmazonS3FullAccess. These flags give launch the
	// same declarative capability, reusing the same policy builder.
	s3ReadBuckets  []string
	s3WriteBuckets []string
	// instanceProfile names an EXISTING instance profile to attach verbatim,
	// bypassing all of the above resolution (no create/reuse/hash lookup, no
	// AWS IAM calls at all). See #550: two launches with no IAM flags at all
	// can still resolve to different profiles (a fresh spawn-instance-<hash>
	// role vs. a pre-existing shared spored-instance-profile — see
	// pkg/aws.SetupSporedIAMRole / CreateOrGetInstanceProfile for the exact
	// heuristic), which is invisible until a workload 403s deep into a paid
	// run. This flag makes the choice explicit and deterministic instead of
	// relying on the heuristic converging the way the caller expects.
	instanceProfile string
	// nestedSpawn (--nested-spawn, #39) attaches the opt-in role that lets a
	// spawn CLI on the instance launch and manage children. See
	// pkg/aws.NestedSpawnRolePrefix.
	nestedSpawn bool

	// Mode
	interactive      bool
	quiet            bool
	waitForRunning   bool
	waitForSSH       bool
	waitForSSHSet    bool // --wait-for-ssh was given at all (#1296); set in runLaunch
	skipRegionCheck  bool
	terminateOnError bool
	keepOnError      bool // resolved in runLaunch from --keep-on-error / --terminate-on-error (#1298)
	keepOnErrorFlag  bool

	// Workflow integration
	outputIDFile string
	wait         bool
	waitTimeout  string

	// Compliance (parsed from flags)
	complianceMode   string
	complianceStrict bool

	// Team sharing
	launchTeamID string
	launchTags   []string

	// Plugin declarations
	launchConfigFile string
	launchPlugins    []string

	// Strata software environment
	strataFormation string
	strataProfile   string
	strataRegistry  string

	// EBS root volume
	launchVolumeSize int32

	// Dry run (#569): resolve the full LaunchConfig the same way a real launch
	// would, print it, and exit without making any AWS mutation. --print-config
	// is a plain alias (not deprecated) — some callers read it more naturally
	// when the point is "show me the config", others when the point is
	// "don't actually launch"; both flags set the same variable.
	launchDryRun bool
)

var launchCmd = &cobra.Command{
	Use: "launch <name>",
	// Accept the name as EITHER the positional or --name (#499).
	//
	// Both have always existed and runLaunch already reads both (--name wins,
	// the positional fills in), but ExactArgs(1) rejected the documented form:
	// --name is described in its own help as "required", and passing it alone
	// failed with "accepts 1 arg(s), received 0" — a message that never mentions
	// the name, so a caller following the built-in documentation got an error
	// pointing at nothing.
	Args:    launchNameArgs,
	RunE:    runLaunch,
	Aliases: []string{"", "run", "create"},
	// Short and Long will be set after i18n initialization
}

// launchNameArgs accepts the spore name as either the positional argument or
// --name, and rejects the ambiguous and missing cases with a message that names
// the thing that is actually wrong (#499).
//
// Cobra's ExactArgs(1) could not express this: it sees only the positional
// count, so --name alone was indistinguishable from supplying nothing.
func launchNameArgs(cmd *cobra.Command, args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("too many arguments: expected a single spore name, got %d (%s)",
			len(args), strings.Join(args, " "))
	}
	flagName, _ := cmd.Flags().GetString("name")

	// Both given and disagreeing is a mistake worth surfacing rather than
	// silently preferring one — the instance's Name tag, DNS record and hostname
	// all come from this, so picking the wrong one is not cosmetic.
	if len(args) == 1 && flagName != "" && args[0] != flagName {
		return fmt.Errorf("conflicting names: positional %q and --name %q — pass one", args[0], flagName)
	}
	if len(args) == 0 && flagName == "" && !paramSweepArgs(cmd) {
		return fmt.Errorf("a spore name is required: pass it positionally (spawn launch my-spore) " +
			"or with --name my-spore")
	}
	return nil
}

// paramSweepArgs reports whether cmd's flags make this a parameter sweep, by
// isSweepLaunch's rule, read from the parsed flags rather than the globals.
//
// A sweep needs no spore name (#1532): each member is named by its row's
// name:, else <sweep-name>-<index> (defaultSweepMember), which is what the
// examples rely on. A name given anyway is used as before, as every member's
// Name tag unless its row sets one, and the conflicting-names check above
// still applies.
func paramSweepArgs(cmd *cobra.Command) bool {
	get := func(flag string) string { v, _ := cmd.Flags().GetString(flag); return v }
	return (get("param-file") != "" || get("params") != "") &&
		get("batch-queue") == "" && get("queue-template") == ""
}

func init() {
	rootCmd.AddCommand(launchCmd)

	// Instance config
	launchCmd.Flags().StringVar(&instanceType, "instance-type", "", "Instance type")
	// This LOCAL --region shadows the persistent one on the root command, which
	// binds a different variable and is documented as overriding
	// SPORE_REGION/AWS_REGION and the shared config (cmd/root.go). On `launch` —
	// the command where it matters most — the local flag wins, and nothing read
	// the resolved value, so the documented precedence did not exist (#732).
	// The help text now describes what actually happens, and the precedence
	// itself lives in resolveLaunchRegion so there is one implementation of it.
	launchCmd.Flags().StringVar(&region, "region", "",
		"AWS region. Precedence: this flag > SPORE_REGION/AWS_REGION > your spore config > auto-detect "+
			"(auto-detect picks the lowest-latency region that actually offers the instance type)")
	launchCmd.Flags().StringVar(&az, "az", "", "Availability zone. Pins the launch there; without it (and without --subnet-id), a single launch that hits a capacity error (InsufficientInstanceCapacity) tries the other zones that offer the instance type")
	launchCmd.Flags().StringVar(&ami, "ami", "", "AMI ID (ami-...); omit or use 'auto' to auto-detect the latest AL2023")
	launchCmd.Flags().StringVar(&osFlag, "os", "", "Target OS: windows or linux. Omit to auto-detect from the AMI. Use to force the OS for a custom AMI whose platform metadata is unset.")
	launchCmd.Flags().BoolVar(&nestedVirt, "nested-virtualization", false, "Enable nested virtualization (run KVM/Hyper-V inside the instance). Requires a C8i/M8i/R8i instance type.")
	launchCmd.Flags().IntVar(&imdsHopLimit, "imds-hop-limit", 0, "IMDSv2 PUT response hop limit (1-64; default 1). Set 2 when a container on Docker's bridge network must use the instance role. IMDSv2 is always required")
	launchCmd.Flags().StringVar(&allowCIDR, "allow-cidr", "", "CIDR allowed to reach the managed Windows security group (RDP 3389 + SSH 22); default 0.0.0.0/0")
	launchCmd.Flags().Int32Var(&launchVolumeSize, "volume-size", 0, "Root EBS volume size in GiB (0 = use AMI default)")
	launchCmd.Flags().StringArrayVar(&attachVolumes, "attach-volume", nil, "Attach an EBS volume from a snapshot, mounted at a path: snap-xxx:/mount/point[:ro]. Repeatable. Read-only is the common case for shared reference data.")

	// Network
	launchCmd.Flags().StringVar(&vpcID, "vpc", "", "VPC ID")
	launchCmd.Flags().StringVar(&subnetID, "subnet-id", "", "Subnet ID")
	// Deprecated alias for --subnet-id (bound to the same var).
	launchCmd.Flags().StringVar(&subnetID, "subnet", "", "Subnet ID")
	_ = launchCmd.Flags().MarkDeprecated("subnet", "use --subnet-id instead")
	launchCmd.Flags().StringSliceVar(&sgIDs, "security-group-ids", nil, "Security group IDs (comma-separated or repeated)")
	// Deprecated alias for --security-group-ids (single value, appended to the slice).
	launchCmd.Flags().StringSliceVar(&sgIDs, "security-group", nil, "Security group ID")
	_ = launchCmd.Flags().MarkDeprecated("security-group", "use --security-group-ids instead")

	// SSH
	launchCmd.Flags().StringVar(&keyPair, "key-name", "", "SSH key pair name (EC2 KeyName)")
	// Deprecated alias for --key-name (bound to the same var).
	launchCmd.Flags().StringVar(&keyPair, "key-pair", "", "SSH key pair name")
	_ = launchCmd.Flags().MarkDeprecated("key-pair", "use --key-name instead")

	// Capacity
	launchCmd.Flags().BoolVar(&spot, "spot", false, "Launch as Spot instance. With a stop-based lifecycle (--idle-timeout, --on-complete stop|hibernate, --hibernate) the request is persistent so EC2 can stop it; otherwise one-time")
	launchCmd.Flags().StringVar(&spotMaxPrice, "spot-max-price", "", "Max Spot price")
	launchCmd.Flags().BoolVar(&useReservation, "use-reservation", false,
		"Deprecated and inert: use --reservation-id <cr-...> to target a Capacity Reservation")
	// #675: parsed and read by NOTHING. It predates #216's --reservation-id, which is
	// wired through to RunInstances' CapacityReservationSpecification. Passing it
	// yielded an on-demand instance at on-demand price while reading as "use my
	// reserved capacity" — so a user could believe they were drawing on capacity they
	// already pay for. Deprecated rather than deleted so existing scripts keep
	// working, but now with a warning instead of silence.
	_ = launchCmd.Flags().MarkDeprecated("use-reservation",
		"it never did anything; use --reservation-id <cr-...> instead")
	launchCmd.Flags().StringVar(&reservationID, "reservation-id", "", "Capacity Reservation / Capacity Block ID to launch into (fs-/cr-...) — instance must be in the reservation's AZ (#216)")
	launchCmd.Flags().BoolVar(&capacityBlock, "capacity-block", false, "The --reservation-id is a Capacity Block for ML (sets MarketType=capacity-block); mutually exclusive with --spot (#216)")

	// Behavior
	launchCmd.Flags().BoolVar(&hibernate, "hibernate", false, "Configure the instance for hibernation (encrypted root sized for RAM). Implied by --on-idle hibernate and --on-complete hibernate")
	launchCmd.Flags().StringVar(&ttl, "ttl", "", "Auto-terminate after duration (e.g., 8h, 90m, 1d, 2d12h; defaults to 1h idle if not set)")
	launchCmd.Flags().StringVar(&idleTimeout, "idle-timeout", "", "Stop the instance after this much idleness (see --on-idle), e.g. 30m, 2h, 1d (defaults to 1h if neither --ttl nor --idle-timeout set)")
	launchCmd.Flags().BoolVar(&noTimeout, "no-timeout", false, "Disable automatic timeout (NOT RECOMMENDED: creates zombie risk)")
	launchCmd.Flags().StringVar(&onIdle, "on-idle", "", "Action when the instance goes idle: stop (default) or hibernate. Mirrors --on-complete. NOTE: a stopped/hibernated instance keeps billing for its EBS volumes (and any attached Elastic IP) — for batch/headless work prefer --on-complete terminate so cost is fully bounded")
	launchCmd.Flags().BoolVar(&hibernateOnIdle, "hibernate-on-idle", false, "Hibernate instead of stop when idle")
	_ = launchCmd.Flags().MarkDeprecated("hibernate-on-idle", "use --on-idle hibernate")
	launchCmd.Flags().StringVar(&preStop, "pre-stop", "", "Shell command to run on the instance before any lifecycle-triggered stop/terminate (e.g., \"aws s3 sync /results s3://bucket/\")")
	launchCmd.Flags().StringVar(&preStopTimeout, "pre-stop-timeout", "", "Max time to wait for --pre-stop command (default: 5m, spot: 90s; on spot never past the interruption)")
	launchCmd.Flags().StringVar(&spotWebhookURL, "spot-webhook-url", "", "On spot interruption, spored POSTs a fire-once, best-effort notice to this URL within the ~2-min window (off-node consumers; empty = disabled)")
	launchCmd.Flags().StringVar(&completionWebhookURL, "completion-webhook-url", "", "On workload completion (--completion-file detected), spored POSTs a fire-once, best-effort notice to this URL (spawn#497) — lets a caller wait on its own webhook/queue instead of polling an artifact against a pre-guessed deadline; empty = disabled")
	launchCmd.Flags().StringVar(&webhookCorrelation, "webhook-correlation", "", "Opaque blob echoed verbatim in the spot-webhook/completion-webhook payload so a consumer can correlate the event to its own record (never parsed by spawn)")
	launchCmd.Flags().StringVar(&webhookTimeout, "webhook-timeout", "", "Hard cap on the spot-webhook/completion-webhook POST so it can't eat the reclamation window or delay the completion action (default: 2s)")
	launchCmd.Flags().StringVar(&onComplete, "on-complete", "", "Action when workload signals completion: terminate, stop, hibernate. Use 'terminate' for batch/headless workloads — 'stop' leaves EBS (and any attached EIP) billing indefinitely, which is easy to forget in accounts without a hosted reaper")
	launchCmd.Flags().StringVar(&completionFile, "completion-file", "/tmp/SPAWN_COMPLETE", "File to watch for completion signal")
	launchCmd.Flags().StringVar(&completionDelay, "completion-delay", "30s", "Grace period after completion signal")
	launchCmd.Flags().StringVar(&sessionTimeout, "session-timeout", "30m", "Auto-logout idle shells (0 to disable)")

	// Meta
	launchCmd.Flags().StringVar(&name, "name", "", "Name your spore (sets Name tag, DNS, and hostname). Either this or the positional form 'spawn launch <name>'; both are accepted (#499).")
	launchCmd.Flags().StringVar(&userData, "user-data", "", "User data (@file or inline)")
	launchCmd.Flags().StringVar(&userDataFile, "user-data-file", "", "User data file")
	launchCmd.Flags().StringVar(&dnsName, "dns", "", "Override DNS name if different from --name (advanced)")
	// Chat notifications are experimental and walled off (chat_gate.go,
	// spore-host/spore-host#611): hidden, and refused by chatLaunchFlagsGate,
	// without SPAWN_EXPERIMENTAL_CHAT=1.
	launchCmd.Flags().StringVar(&slackWorkspaceID, "slack-workspace", "", "Experimental, needs SPAWN_EXPERIMENTAL_CHAT=1: Slack workspace ID for lifecycle notifications via spore-bot (e.g. T03NE3GTY)")
	launchCmd.Flags().StringVar(&notifyPlatform, "notify-platform", "", "Experimental, needs SPAWN_EXPERIMENTAL_CHAT=1: chat platform for lifecycle notifications: slack (default), teams, or discord")
	for _, n := range chatLaunchFlags {
		_ = launchCmd.Flags().MarkHidden(n)
	}
	launchCmd.Flags().StringVar(&activePorts, "active-ports", "", "TCP ports whose established connections are counted and reported (the spawn:logged-in-count tag). They do NOT prevent the idle stop: an abandoned browser tab holds a connection open forever. To keep a busy app alive, use --active-processes (e.g. '8787' for RStudio, '8787,8888' for RStudio+Jupyter)")
	launchCmd.Flags().StringVar(&activeProcesses, "active-processes", "", "Process names to monitor, prevents the idle stop while any are running (e.g. 'rsession' for RStudio, 'rsession,jupyter' for multiple)")
	launchCmd.Flags().StringVar(&idleCPUThreshold, "idle-cpu-threshold", "", "CPU percentage below which spored counts the instance as idle (above 0, at most 100; default 5). Stored in the launch's config object, not a tag")
	// spored's metrics and tracing (#1308), written as the tags spored reads
	// when it starts, so they apply from the first boot. docs/self-hosted-monitoring.md.
	launchCmd.Flags().BoolVar(&metricsEnabled, "metrics", false, "Start spored's Prometheus metrics server and tag the instance spawn:metrics-enabled=true, which deployment/prometheus's EC2 discovery matches. It listens on localhost unless --metrics-bind is set, and the security group must admit the scraper (see docs/self-hosted-monitoring.md)")
	launchCmd.Flags().IntVar(&metricsPort, "metrics-port", 0, "With --metrics: the metrics server's port, 1024-65535 (default 9090)")
	launchCmd.Flags().StringVar(&metricsBind, "metrics-bind", "", "With --metrics: the address to listen on, an IP address or localhost (default localhost; 0.0.0.0 for a scraper on another host)")
	launchCmd.Flags().StringVar(&metricsPath, "metrics-path", "", "With --metrics: the HTTP path to serve metrics on (default /metrics)")
	launchCmd.Flags().BoolVar(&tracingEnabled, "tracing", false, "Turn on spored's OpenTelemetry tracing. Spans go to spored's journal (the stdout exporter)")
	launchCmd.Flags().StringVar(&tracingExporter, "tracing-exporter", "", "With --tracing: where spans go. Only stdout (the default) is available; xray is refused, because the instance role spawn creates does not grant xray:PutTraceSegments")
	launchCmd.Flags().StringVar(&tracingSampling, "tracing-sampling", "", "With --tracing: the fraction of traces kept, 0 to 1 (default 0.1)")
	// A custom DNS deployment (#891, scripts/deploy-custom-dns.sh). Both reach
	// spored as the spawn:dns-domain / spawn:dns-endpoint tags. #872 deprecated
	// them because, until then, nothing that registered DNS read either.
	launchCmd.Flags().StringVar(&dnsDomain, "dns-domain", "", "Register DNS under this zone instead of spore.host (needs an updater serving it; see docs/custom-dns.md). Also SPAWN_DNS_DOMAIN, dns.domain in ~/.spawn/config.yaml, or SSM /spawn/dns/domain")
	launchCmd.Flags().StringVar(&dnsAPIEndpoint, "dns-api-endpoint", "", "Lambda Function URL of a custom DNS updater (https://<id>.lambda-url.<region>.on.aws/). Also SPAWN_DNS_API_ENDPOINT, dns.api_endpoint in ~/.spawn/config.yaml, or SSM /spawn/dns/api_endpoint")
	launchCmd.Flags().StringVar(&dnsFunctionARN, "dns-function-arn", "", "ARN of the Lambda function behind --dns-api-endpoint; the instance role is granted lambda:InvokeFunctionUrl on it (required with a custom endpoint). Also SPAWN_DNS_FUNCTION_ARN, dns.function_arn in ~/.spawn/config.yaml, or SSM /spawn/dns/function_arn")
	launchCmd.Flags().BoolVar(&noDNS, "no-dns", false, "Do not register DNS for this instance (by default spored registers the --name/--dns name). Overrides dns.enabled in ~/.spawn/config.yaml for this launch (#549)")

	// Job array
	launchCmd.Flags().IntVar(&count, "count", 1, "Number of instances to launch (job array)")
	launchCmd.Flags().StringVar(&jobArrayName, "job-array-name", "", "Job array group name (required if --count > 1)")
	launchCmd.Flags().StringVar(&instanceNames, "instance-names", "", "Instance name template (e.g., 'worker-{index}', default: '{job-array-name}-{index}')")
	launchCmd.Flags().StringVar(&command, "command", "", "Command to run on all instances. Runs on the BARE instance as the login user, not root (use sudo) — Docker and fuse are NOT installed, unlike 'spawn task run'. Its exit code is recorded to /tmp/SPAWN_EXITCODE and signals completion, so --on-complete fires when the command exits, pass or fail. Background jobs it leaves running are not waited for: completion is the command's own exit, after at most a 10 s drain of the output they hold, and they are killed when the instance terminates; 'wait' for any you need (#1459). The instance can only reach spawn's own S3 buckets unless you pass --s3-read/--s3-write, --iam-policy or --iam-policy-file. RUNS UNDER 'set -e': the shell has errexit enabled before your script starts, and 'set -uo pipefail' does NOT clear it — so '... | head -n N' (SIGPIPE, rc 141) and 'wait $pid' on a failed job will end the run at that line instead of reporting. Start your script with 'set +e' to take over error handling. The effective options are printed to /var/log/spawn-command.log at start (#707).")
	// --min-viable: for a plain job array (--count>1 without --mpi), the minimum
	// number of members that must come up for the launch to succeed. Default 1 =
	// members are independent (one member's terminal failure doesn't tear down the
	// rest). Set equal to --count for all-or-nothing. Ignored for --mpi, which is
	// always all-or-nothing (a missing rank makes the cluster useless).
	launchCmd.Flags().IntVar(&minViable, "min-viable", 1, "Job array: minimum members that must launch for success (default 1; ignored for --mpi)")

	// MPI
	launchCmd.Flags().BoolVar(&mpiEnabled, "mpi", false, "Enable MPI cluster setup (requires --count > 1)")
	launchCmd.Flags().IntVar(&mpiProcessesPerNode, "mpi-processes-per-node", 0, "MPI processes per node (default: vCPU count)")
	launchCmd.Flags().StringVar(&mpiCommand, "mpi-command", "", "Command to run via mpirun across the MPI cohort (alternative to --command). Rank 0 runs mpirun as root. Its output goes to /var/log/spawn-command.log on rank 0 (read it with 'spawn array logs <name> --index 0'), and its exit code is recorded to /tmp/SPAWN_EXITCODE there. When it exits, pass or fail, every member is signalled, so --on-complete fires across the whole cohort. Background jobs a rank leaves running are not waited for: a rank ends at its command's own exit, after at most a 10 s drain of the output they hold, and they are killed when the instance terminates; 'wait' for any you need (#1479).")
	launchCmd.Flags().BoolVar(&mpiSkipInstall, "skip-mpi-install", false, "Skip MPI installation (use with custom AMIs that have MPI pre-installed)")
	launchCmd.Flags().StringVar(&mpiPlacementGroup, "placement-group", "", "AWS Placement Group for MPI instances (auto-created if not specified)")
	launchCmd.Flags().BoolVar(&mpiAutoPlacementGroup, "auto-placement-group", true, "Automatically create placement group for MPI job arrays (default: true)")
	launchCmd.Flags().BoolVar(&efaEnabled, "efa", false, "Enable Elastic Fabric Adapter for ultra-low latency MPI (requires supported instance types)")
	launchCmd.Flags().IntVar(&efaInterfaces, "efa-interfaces", 0, "With --efa: number of EFA interfaces, one per network card (0 = every EFA the instance type supports; 1 = a single interface). More than one gets its public IP from an Elastic IP, released on terminate")
	launchCmd.Flags().StringVar(&efaSecondaryType, "efa-secondary-type", aws.EFASecondaryTypeEFAOnly, "With --efa on a multi-card type (more than one EFA interface): the interface type on each network card after card 0. "+
		"efa-only (default) is the EFA device alone, with no IP, so all IP traffic uses card 0. "+
		"efa is EFA with ENA: each card also gets a private IP in the launch subnet, so IP traffic (S3, say) can use that card's bandwidth. "+
		"Only the primary interface gets the public or Elastic IP. The OS must route the extra interfaces: Ubuntu's cloud-init and "+
		"Amazon Linux's amazon-ec2-net-utils set up per-interface policy routing at boot; spawn adds none. Refused without multi-card EFA")
	launchCmd.Flags().BoolVar(&noPublicIP, "no-public-ip", false, "Launch with private IPs only: no public IP on any interface, and no Elastic IP for a multi-card --efa launch, "+
		"so the region's Elastic IP quota does not limit the fleet. Needs --subnet-id, or --az to let spawn pick a subnet. "+
		"Before anything is created spawn checks that the subnet can reach what spored and the SSM agent need: a 0.0.0.0/0 route to a NAT gateway "+
		"or to a working NAT instance (running, source/destination check off, a public IPv4 address, in a subnet routed to an internet gateway), "+
		"or VPC endpoints for s3 (gateway), ec2, ssm, ssmmessages and ec2messages (interface, private DNS enabled), and refuses the "+
		"launch if not. On an image other than Amazon's Amazon Linux or a spawn create-ami image built from it (stock Ubuntu, say), which may have no aws CLI, the bootstrap also "+
		"downloads it from awscli.amazonaws.com, so without a NAT route that launch needs --bootstrap-egress proxy. "+
		"A sweep checks each member's subnet, a detached one at --detach. spawn connect uses SSM. Refused with --dns and "+
		"--wait-for-ssh; the DNS record --name implies is skipped")
	launchCmd.Flags().BoolVar(&allowMissingEndpoints, "allow-missing-endpoints", false, "With --no-public-ip: launch even when the subnet lacks a VPC endpoint or NAT route it needs. "+
		"What is missing is still listed; without it the bootstrap may not install spored, spored may not enforce --ttl or --cost-limit, "+
		"and spawn connect may not reach the instance")
	launchCmd.Flags().BoolVar(&allowBlockPublicAccess, "allow-block-public-access", false, "Launch even when VPC Block Public Access "+
		"blocks the way the instance reaches S3 and EC2: a public IP's internet gateway, or with --no-public-ip a NAT route or the egress proxy. "+
		"Before anything is created spawn reads the region's BPA mode and exclusions and refuses such a launch, which would retire at boot; "+
		"new Isengard and Merlon accounts are created with block-ingress. What BPA blocks is still printed. "+
		"See "+aws.BlockPublicAccessDocURL)
	launchCmd.Flags().StringVar(&bootstrapEgress, "bootstrap-egress", aws.BootstrapEgressNone, "With --no-public-ip: how the bootstrap reaches the few hosts outside AWS it fetches from "+
		"(the EFA installer, and the AWS CLI on an image with none, such as stock Ubuntu) when the subnet has no NAT route. none (default): it does not, and such a launch is refused, naming what it needs. "+
		"proxy: through a spawn egress proxy in the VPC, a t4g.micro in a public subnet that spawn finds or creates, which forwards only to "+
		"spawn's own bootstrap hosts; members get its client security group, and their own groups must allow outbound tcp 3128 to it. "+
		"Only spawn's own fetches use it (the EFA installer and the packages it installs, spawn's apt-get, the AWS CLI download); "+
		"--command and --mpi-command never see it. The VPC needs a public subnet routed to an internet gateway. "+
		"Also set by SPAWN_BOOTSTRAP_EGRESS, or once with spawn defaults set bootstrap-egress proxy. On a parameter sweep: the sweep finds or creates the proxy of each member's VPC before any member launches; a detached sweep does so at --detach, and the sweep orchestrator replaces a proxy that has gone before it launches a member (#1515)")
	launchCmd.Flags().DurationVar(&egressProxyIdle, "egress-proxy-idle", egressproxy.DefaultIdle, "With --bootstrap-egress proxy: how long a proxy this launch creates may go "+
		"with nothing proxied before it is retired. At most the proxy's life of "+egressproxy.MaxLife.String()+" (the TTL reaper's ceiling less a day), which ends it regardless")
	launchCmd.Flags().StringVar(&efaGroup, "efa-group", "", "With --efa: create or join the security group spawn-efa-NAME, which admits all traffic between its members, so separate launches (different instance types, no --mpi) can share one EFA fabric. Launch them in one AZ. Unused groups are deleted by the reaper")

	// Shared storage
	launchCmd.Flags().StringVar(&efsID, "efs-id", "", "EFS filesystem ID to mount (fs-xxx)")
	launchCmd.Flags().StringVar(&efsMountPoint, "efs-mount-point", "/efs", "EFS mount point (default: /efs)")
	launchCmd.Flags().StringVar(&efsProfile, "efs-profile", "general", "EFS performance profile: general, max-io, max-throughput, burst")
	launchCmd.Flags().StringVar(&efsMountOptions, "efs-mount-options", "", "Custom EFS mount options (overrides profile)")

	// FSx Lustre
	launchCmd.Flags().BoolVar(&fsxCreate, "fsx-create", false, "Create new FSx Lustre filesystem with S3 backing (requires --fsx-lifecycle)")
	launchCmd.Flags().StringVar(&fsxLifecycle, "fsx-lifecycle", "", "FSx lifetime (REQUIRED with --fsx-create): 'ephemeral' (reclaimed asynchronously once the instance is gone — by the out-of-band reaper, not by 'spawn terminate') or 'durable' (persists; requires --fsx-ttl)")
	launchCmd.Flags().StringVar(&fsxTTL, "fsx-ttl", "", "FSx time-to-live, required for --fsx-lifecycle=durable (e.g. 7d, 720h) — the filesystem is reaped this long after creation once no instance is using it")
	launchCmd.Flags().StringVar(&fsxID, "fsx-id", "", "Existing FSx Lustre filesystem ID to mount (fs-xxx)")
	launchCmd.Flags().BoolVar(&fsxSkipValidate, "fsx-skip-validate", false, "Skip FSx filesystem validation (for testing)")
	launchCmd.Flags().StringVar(&fsxRecall, "fsx-recall", "", "Recall FSx filesystem by stack name (recreate from S3)")
	launchCmd.Flags().Int32Var(&fsxStorageCapacity, "fsx-storage-capacity", 1200, "FSx storage capacity in GB (1200, 2400, or increments of 2400)")
	launchCmd.Flags().Int32Var(&fsxThroughput, "fsx-throughput", 125, "FSx PERSISTENT_2 throughput in MB/s/TiB (125, 250, 500, or 1000; default: 125)")
	launchCmd.Flags().StringVar(&fsxS3Bucket, "fsx-s3-bucket", "", "S3 bucket for FSx import/export (required with --fsx-create)")
	launchCmd.Flags().StringVar(&fsxImportPath, "fsx-import-path", "", "S3 path to import from (e.g., s3://bucket/prefix)")
	launchCmd.Flags().StringVar(&fsxExportPath, "fsx-export-path", "", "S3 path to export to (e.g., s3://bucket/prefix)")
	launchCmd.Flags().StringVar(&fsxMountPoint, "fsx-mount-point", "/fsx", "FSx mount point (default: /fsx)")

	// Parameter sweep
	launchCmd.Flags().StringVar(&paramFile, "param-file", "", "Path to parameter sweep file (JSON/YAML/CSV). Not with --params")
	launchCmd.Flags().StringVar(&params, "params", "", "Inline JSON sweep parameters, in the schema of a JSON param file "+
		"(defaults, params and/or grid), e.g. '{\"defaults\":{\"instance_type\":\"t4g.small\"},\"params\":[{\"lr\":0.1},{\"lr\":0.01}]}'. "+
		"Not a path: for a file, use --param-file. Not with --param-file")
	launchCmd.Flags().BoolVar(&cartesian, "cartesian", false,
		"Deprecated and inert: use the param file's grid: key, which IS the cartesian product")
	// #674: parsed and read by NOTHING, and there is nothing for it to cross. The
	// cartesian product already exists as the param file's `grid:` key
	// (pkg/params.expandGrid), which takes named value lists and yields one param set
	// per combination. The input this flag implies — a repeatable `--param lr=0.1,0.2`
	// — does not exist; `--params` is a whole inline JSON document (#1540), and
	// `params:` in a file is already a list of complete sets with no lists to cross.
	// So it is deprecated toward grid: rather than implemented a second time.
	_ = launchCmd.Flags().MarkDeprecated("cartesian",
		"it never did anything; use the param file's grid: key for a cartesian product")
	launchCmd.Flags().IntVar(&maxConcurrent, "max-concurrent", 0, "Max instances running simultaneously. 0 (the default): a detached sweep runs min(rows, 10) at a time, a --no-detach sweep all at once")
	launchCmd.Flags().BoolVar(&maxConcurrentAuto, "max-concurrent-auto", false, "Derive --max-concurrent from the account's real AWS quota headroom for the sweep's instance type(s)/region, instead of a user-supplied number (spawn#492)")
	launchCmd.Flags().IntVar(&maxConcurrentPerRegion, "max-concurrent-per-region", 0, "Max instances running simultaneously per region (0 = unlimited)")
	launchCmd.Flags().StringVar(&launchDelay, "launch-delay", "0s", "Delay between instance launches (e.g., 5s)")
	launchCmd.Flags().BoolVar(&detach, "detach", false, "Run sweep orchestration in Lambda (the default for parameter sweeps; without --max-concurrent, min(rows, 10) at a time)")
	launchCmd.Flags().BoolVar(&noDetach, "no-detach", false, "Disable auto-detach for parameter sweeps (requires --ttl or --idle-timeout)")
	launchCmd.Flags().StringVar(&sweepName, "sweep-name", "", "Human-readable sweep identifier (auto-generated if empty)")
	launchCmd.Flags().Float64Var(&budget, "budget", 0, "Budget limit in dollars for parameter sweeps (0 = no limit)")
	launchCmd.Flags().Float64Var(&costLimit, "cost-limit", 0, "Total spend ceiling in USD, covering compute AND storage (0 = disabled). spored terminates the instance when compute + EBS + public IPv4 reaches it, counting a Spot instance's compute at the Spot price it samples (or, if it cannot read that price, at the on-demand rate, and says so); a launch whose storage alone exceeds it is refused up front, because storage outlives the instance and spored cannot reclaim it against the cap.")
	launchCmd.Flags().BoolVar(&allowCostLimitOverrun, "allow-cost-limit-overrun", false, "Proceed even when the storage this launch creates exceeds --cost-limit on its own. You are committing to a bill the cap cannot bound.")
	launchCmd.Flags().BoolVar(&estimateOnly, "estimate-only", false, "Show cost estimate and exit without launching")
	launchCmd.Flags().BoolVarP(&autoYes, "yes", "y", false, "Skip confirmation prompts: the launch summary and maximum-cost question on an interactive terminal, the cross-region data-locality warning, and launching without a TTL. Non-interactive runs never ask, but always print the maximum cost")
	launchCmd.Flags().StringVar(&distributionMode, "mode", "balanced", "Distribution mode: balanced (fair share) or opportunistic (prioritize available regions)")

	// Region constraints
	launchCmd.Flags().StringSliceVar(&regionsInclude, "regions-include", []string{}, "Only use these regions (supports wildcards: us-*, eu-*)")
	launchCmd.Flags().StringSliceVar(&regionsExclude, "regions-exclude", []string{}, "Exclude these regions (supports wildcards: us-*, eu-*)")
	launchCmd.Flags().StringSliceVar(&regionsGeographic, "regions-geographic", []string{}, "Geographic constraints: us, eu, ap, north-america, europe, asia-pacific")

	// Batch queue
	launchCmd.Flags().StringVar(&batchQueueFile, "batch-queue", "", "Batch job queue file (JSON) for sequential execution")
	launchCmd.Flags().StringVar(&queueTemplate, "queue-template", "", "Queue template name (use 'spawn queue template list' to see options)")
	launchCmd.Flags().StringToStringVar(&templateVars, "template-var", nil, "Template variables (key=value)")

	// IAM
	launchCmd.Flags().StringVar(&iamRole, "iam-role", "", "IAM role name (creates if doesn't exist)")
	launchCmd.Flags().StringSliceVar(&iamPolicy, "iam-policy", []string{}, "Service-level policies (e.g., s3:ReadOnly,dynamodb:WriteOnly). Wildcard *:FullAccess templates require --iam-allow-full-access")
	launchCmd.Flags().BoolVar(&iamAllowFullAccess, "iam-allow-full-access", false, "Permit wildcard *:FullAccess --iam-policy templates (s3:*/dynamodb:*/sqs:* on all resources) on the instance role; off by default — prefer scoped ReadOnly/WriteOnly")
	launchCmd.Flags().StringSliceVar(&iamManagedPolicies, "iam-managed-policies", []string{}, "AWS managed policy ARNs")
	launchCmd.Flags().StringVar(&iamPolicyFile, "iam-policy-file", "", "Custom IAM policy JSON file")
	launchCmd.Flags().StringArrayVar(&s3ReadBuckets, "s3-read", nil,
		"Grant the instance read access to this S3 bucket (repeatable). A launch instance can otherwise only reach spawn's own buckets, so a --command that reads your bucket gets a 403. Scoped to exactly the named buckets — unlike --iam-policy s3:ReadOnly, which grants read on every bucket in the account.")
	launchCmd.Flags().StringArrayVar(&s3WriteBuckets, "s3-write", nil,
		"Grant the instance write access to this S3 bucket (repeatable). Pair with --s3-read when the workload both reads inputs and writes results.")
	launchCmd.Flags().StringSliceVar(&iamTrustServices, "iam-trust-services", []string{"ec2"}, "Services that can assume role")
	launchCmd.Flags().StringSliceVar(&iamRoleTags, "iam-role-tags", []string{}, "Tags for IAM role (key=value format)")
	launchCmd.Flags().StringVar(&instanceProfile, "instance-profile", "", "Attach this EXISTING IAM instance profile by name, bypassing all --iam-role/--iam-policy/--iam-policy-file resolution and the spored-instance-profile default entirely. Use when you need a deterministic, auditable choice instead of spawn's create/reuse heuristic (#550) — e.g. a profile you've already scoped to a specific data bucket. A --nested-spawn role (spawn-instance-nested-*) named here requires --ttl, as --nested-spawn does.")
	launchCmd.Flags().BoolVar(&nestedSpawn, "nested-spawn", false, "Give the instance an IAM role that lets a spawn CLI running on it launch, list, connect to, extend and terminate its own child instances (e.g. a workflow head node). Opt-in: the default spored-instance-role never gets these grants. Children are tagged spawn:managed=true and get their own TTL and spored; a nested spore cannot create IAM roles, so children use the default profile, an existing --instance-profile, or --nested-spawn. Requires --ttl.")

	// Mode
	launchCmd.Flags().BoolVar(&interactive, "interactive", false, "Force interactive wizard")
	launchCmd.Flags().BoolVar(&quiet, "quiet", false, "Minimal output")
	launchCmd.Flags().BoolVar(&waitForRunning, "wait-for-running", true, "Wait until running")
	launchCmd.Flags().BoolVar(&waitForSSH, "wait-for-ssh", false, "Linux: also wait (up to 2 min) for SSH on port 22; refused at once if no attached security group allows tcp/22. Off by default: spawn connect uses SSM, and spored is verified either way. --wait-for-ssh=false, given explicitly, skips the spored check too (Windows: skips the password wait)")
	launchCmd.Flags().BoolVar(&skipRegionCheck, "skip-region-check", false, "Skip data locality region mismatch warnings")
	launchCmd.Flags().BoolVar(&keepOnErrorFlag, "keep-on-error", false, "If the launch fails after the instance was created (spored never came up, it never reached running, ...), keep the instance instead of terminating it. For a job array or sweep, keep every member when the launch fails part way, and keep a member whose spored never came up. A kept instance has no TTL/idle/cost-limit enforcement until spored is confirmed running")
	launchCmd.Flags().BoolVar(&terminateOnError, "terminate-on-error", false, "Terminate the instance if the launch fails after it was created (now the default)")
	_ = launchCmd.Flags().MarkDeprecated("terminate-on-error", "terminating on a failed launch is now the default; use --keep-on-error to keep the instance instead")
	// --dry-run (#569): resolves the same LaunchConfig a real launch would —
	// flags, --config plugin merge, AMI auto-detection, IAM/tag/user-data
	// assembly — and prints it (table or -o json), making ZERO AWS mutation
	// calls (no RunInstances, no IAM role/profile create, no tag write). Doubles
	// as a linter: an invalid flag combination fails exactly as a real launch
	// would, before anything is spent. --print-config is a plain alias.
	launchCmd.Flags().BoolVar(&launchDryRun, "dry-run", false, "Resolve and print the launch configuration without launching anything (no AWS mutation)")
	launchCmd.Flags().BoolVar(&launchDryRun, "print-config", false, "Alias for --dry-run")

	// Compliance
	launchCmd.Flags().Bool("nist-800-171", false, "Enable NIST 800-171 Rev 3 compliance mode")
	launchCmd.Flags().String("nist-800-53", "", "Enable NIST 800-53 compliance (low, moderate, high)")
	launchCmd.Flags().Bool("compliance-strict", false, "Strict mode: fail on warnings (default: show warnings only)")

	// Workflow integration
	launchCmd.Flags().StringVar(&outputIDFile, "output-id", "", "Write sweep/instance ID to file for scripting")
	launchCmd.Flags().BoolVar(&wait, "wait", false, "Wait for a detached parameter sweep to complete (not with --no-detach)")
	launchCmd.Flags().StringVar(&waitTimeout, "wait-timeout", "0", "Timeout for --wait (e.g., 2h, 30m, 0=no timeout)")

	// Team sharing
	launchCmd.Flags().StringVar(&launchTeamID, "team", "", "Team ID: tag instance with spawn:team-id for team-shared access")
	launchCmd.Flags().StringArrayVar(&launchTags, "tag", nil, "Custom tag key=value on the instance and its created volumes (repeatable). The spawn: prefix is reserved.")

	// Plugin declarations
	launchCmd.Flags().StringVar(&launchConfigFile, "config", "", "Launch config YAML file (supports plugins: list)")
	launchCmd.Flags().StringArrayVar(&launchPlugins, "plugin", nil, "Plugin to install at launch (ref[@version], repeatable)")

	// Strata software environment
	launchCmd.Flags().StringVar(&strataFormation, "strata-formation", "", "Strata formation to activate (e.g. r-research@2024.03)")
	launchCmd.Flags().StringVar(&strataProfile, "strata-profile", "", "Path to a Strata profile YAML file")
	launchCmd.Flags().StringVar(&strataRegistry, "strata-registry", "s3://strata-registry", "Strata registry S3 URL")

	// Register completions for flags
	_ = launchCmd.RegisterFlagCompletionFunc("region", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return completeRegion(cmd, args, toComplete)
	})
	_ = launchCmd.RegisterFlagCompletionFunc("instance-type", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return completeInstanceType(cmd, args, toComplete)
	})
}

// parseIAMRoleTags parses IAM role tags from key=value format
func parseIAMRoleTags(tags []string) map[string]string {
	result := make(map[string]string)
	for _, tagStr := range tags {
		parts := strings.SplitN(tagStr, "=", 2)
		if len(parts) == 2 {
			result[parts[0]] = parts[1]
		}
	}
	return result
}

// applyLaunchDefaults loads ~/.spawn/config.yaml defaults and applies them to
// package-level flag variables that were not explicitly set on the command line.
func applyLaunchDefaults(cmd *cobra.Command) {
	d, err := spawnconfig.LoadLaunchDefaults()
	if err != nil || d == nil {
		return
	}
	// A stored chat default is applied only with the opt-in; without it the
	// launch goes ahead without chat notifications and says why (chat_gate.go).
	if !cmd.Flags().Changed("slack-workspace") && d.SlackWorkspace != "" {
		if chatEnabled() {
			slackWorkspaceID = d.SlackWorkspace
		} else {
			warnIgnoredChatDefault("slack_workspace", d.SlackWorkspace)
		}
	}
	if !cmd.Flags().Changed("active-processes") && d.ActiveProcesses != "" {
		activeProcesses = d.ActiveProcesses
	}
	if !cmd.Flags().Changed("active-ports") && d.ActivePorts != "" {
		activePorts = d.ActivePorts
	}
	if !cmd.Flags().Changed("idle-timeout") && d.IdleTimeout != "" {
		idleTimeout = d.IdleTimeout
	}
	if !cmd.Flags().Changed("on-idle") && !cmd.Flags().Changed("hibernate-on-idle") && d.HibernateOnIdle != nil {
		hibernateOnIdle = *d.HibernateOnIdle
	}
}

// validateOnIdle checks the --on-idle enum. Empty (unset) is valid and means the
// default idle action (stop). Only "stop" and "hibernate" are accepted — the idle
// daemon never terminates (that's --on-complete's job), so "terminate" is rejected
// with a pointer to the right flag (#316).
func validateOnIdle(v string) error {
	switch v {
	case "", "stop", "hibernate":
		return nil
	case "terminate":
		return fmt.Errorf("--on-idle does not accept 'terminate' (the idle daemon only stops or hibernates); use --on-complete terminate to terminate on completion")
	default:
		return fmt.Errorf("invalid --on-idle %q: must be 'stop' or 'hibernate'", v)
	}
}
