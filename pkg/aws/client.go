// Package aws provides spawn-managed EC2 instance launch and lifecycle operations.
// It is the primary entry point for external consumers of the spawn Go library.
// Use [NewClient] to create a client from ambient AWS credentials, then call
// [Client.Launch], [Client.ListInstances], [Client.StopInstance], and related
// methods to manage the full instance lifecycle.
//
// All instances launched through this package are tagged with spawn: metadata
// (TTL, idle timeout, DNS name, etc.) so the spored daemon can manage their
// lifecycle independently of the user's machine.
//
// Credentials are loaded from the default AWS credential chain
// (environment variables, ~/.aws/credentials, EC2 IMDS, or ECS task role).
package aws

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/account"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithy "github.com/aws/smithy-go"
	spawnconfig "github.com/spore-host/spawn/pkg/config"
	"github.com/spore-host/spawn/pkg/elasticip"
	"github.com/spore-host/spawn/pkg/keypairsweep"
	"github.com/spore-host/spawn/pkg/launchconfig"
	"github.com/spore-host/spawn/pkg/lifecyclemark"
	"github.com/spore-host/spawn/pkg/observability/tracing"
	"github.com/spore-host/spawn/pkg/spotrequest"
)

// Client wraps an AWS SDK configuration and provides EC2 lifecycle operations
// for spawn-managed instances. Create one with [NewClient] or [NewClientFromConfig].
type Client struct {
	cfg aws.Config
	// privateNets caches DescribePrivateNetwork by region and subnet, so a
	// --no-public-ip check the CLI ran before creating anything is not
	// repeated by Launch, nor once per member of a job array (#1433).
	privateNets sync.Map
	// privateNetReported is every line PreflightNoPublicIP has written, so a
	// repeat check (Launch after the CLI's, each job array member) prints
	// nothing it already printed (#1443).
	privateNetReported sync.Map
	// bpa caches BlockPublicAccess by region, and bpaTargets where a launch
	// lands by region and placement, for bpaCacheTTL, so the check the CLI ran
	// before creating anything is not repeated by Launch, nor once per member
	// of a job array, while a long-lived client still sees a change (#1691).
	bpa        sync.Map
	bpaTargets sync.Map
	// imageCLI caches, by region and AMI, whether a --no-public-ip launch's
	// image needs the AWS CLI downloaded (imageAWSCLINeed, #1515), so the
	// check Launch repeats reads the image once.
	imageCLI sync.Map
	// callerUserID is the caller's sts:GetCallerIdentity UserId, recorded by
	// GetAccountID and GetCallerIdentityInfo when STS answers, for the
	// spore-host:owner tag on what spawn creates (#1652). Empty until then:
	// the owner is tagged only when it is known without an extra call.
	callerUserID sync.Map
	// callerAccount is the caller's account ID once accountIDCached has read
	// it from STS: the BPA check needs it for every refusal and every job
	// array member, and an uncached read that a throttle fails turns a
	// refusal into a warning (#1702). A failed read is not kept, nor IMDS's.
	callerAccount sync.Map
}

// CallerVersion is the resolved version of the launching spawn binary,
// written to every launched instance's spawn:version tag unless a caller
// sets LaunchConfig.SpawnVersion explicitly. The cmd package sets this once
// at startup (cmd.version(), which itself resolves via pkg/buildinfo) —
// pkg/aws can't import cmd to call that directly without a cycle, so this is
// the seam. Left empty by an SDK caller that never sets it, buildTags omits
// the tag rather than writing a hardcoded placeholder (spawn#515 — the
// literal "0.1.0" this replaces was worse than no tag at all, since it
// looked like an answer to "was this launched by a spawn that predates fix
// X?" and always gave the wrong one).
var CallerVersion = ""

// NewClient creates a Client using the default AWS credential chain.
// Use [NewClientFromConfig] in tests to inject a pre-configured aws.Config.
func NewClient(ctx context.Context) (*Client, error) {
	return NewClientWithRegion(ctx, "")
}

// NewClientWithRegion is like [NewClient] but pins the loaded config to an
// explicit region when one is given, so EVERY SDK call the client makes (STS
// caller-identity, Pricing, DescribeImages/AZ resolution, RunInstances, …) runs
// in that region — not whatever the ambient AWS_REGION / AWS_DEFAULT_REGION /
// profile default resolves to.
//
// This is the fix for #276: `spawn launch --region <r>` previously only pinned
// the RunInstances call (Launch copies the cfg and sets its region), while the
// client's other region-sensitive helpers still used the default-chain region —
// so a launch could resolve AMIs/AZs/identity in the wrong region and land the
// instance somewhere other than --region. Passing the resolved region here keeps
// the whole client consistent. An empty region preserves the default-chain
// behavior (used by commands that legitimately span regions).
func NewClientWithRegion(ctx context.Context, region string) (*Client, error) {
	// Apply the shared spore.host config base (libs/sporeconfig): a named profile
	// and, when the caller didn't pin a region, a shared default region. Both are
	// empty unless configured (flag/env/file), so an unconfigured suite keeps the
	// pure ambient-chain behavior. An explicit region argument still wins.
	shared := spawnconfig.SharedConfig()
	effectiveRegion := region
	if effectiveRegion == "" {
		effectiveRegion = shared.Region
	}

	opts := []func(*config.LoadOptions) error{}
	if effectiveRegion != "" {
		opts = append(opts, config.WithRegion(effectiveRegion))
	}
	if shared.Profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(shared.Profile))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}
	// --account / SPORE_ACCOUNT (#1118): refuse before handing out a client
	// whose credentials belong to another account, so no call can be made with
	// it. No account pinned = no STS call.
	// The spawn CLI's own middleware (none in any other program): it notes
	// the account a GetCallerIdentity made with this config reports, the
	// account guard's below included.
	cfg.APIOptions = append(cfg.APIOptions, spawnconfig.CLIAPIOptions()...)
	if err := spawnconfig.CheckAccount(ctx, cfg); err != nil {
		return nil, err
	}

	return &Client{cfg: cfg}, nil
}

// NewClientFromConfig creates a Client from an existing AWS config.
// Used in tests to point all SDK calls at an emulator such as Substrate.
func NewClientFromConfig(cfg aws.Config) *Client {
	return &Client{cfg: cfg}
}

// EnableTracing instruments AWS SDK calls with OpenTelemetry tracing
func (c *Client) EnableTracing() {
	tracing.InstrumentAWSConfig(&c.cfg)
}

// Config returns the AWS config (for use with service clients)
func (c *Client) Config() aws.Config {
	return c.cfg
}

// GetEnabledRegions returns a list of AWS regions enabled for this account
// This respects Service Control Policies (SCPs) that may restrict regions
func (c *Client) GetEnabledRegions(ctx context.Context) ([]string, error) {
	// Use default region for the DescribeRegions call
	ec2Client := ec2.NewFromConfig(c.cfg)

	// DescribeRegions returns only regions that are enabled for the account
	// If SCPs block certain regions, they won't appear in this list
	result, err := ec2Client.DescribeRegions(ctx, &ec2.DescribeRegionsInput{
		AllRegions: aws.Bool(false), // Only enabled regions
	})
	if err != nil {
		return nil, fmt.Errorf("failed to describe regions: %w", err)
	}

	regions := make([]string, 0, len(result.Regions))
	for _, region := range result.Regions {
		if region.RegionName != nil {
			regions = append(regions, *region.RegionName)
		}
	}

	return regions, nil
}

// AttachVolumeSpec describes one additional EBS data volume to create from a
// snapshot and mount inside the instance (#144). The volume is created at launch
// via a block-device mapping (DeleteOnTermination=true) and mounted by the
// storage user-data.
type AttachVolumeSpec struct {
	SnapshotID string // EBS snapshot to create the volume from (snap-xxxx)
	MountPoint string // Absolute path to mount the volume at, e.g. /opt/databases/kraken2
	ReadOnly   bool   // Mount read-only (the common case for shared reference data)
	SizeGiB    int32  // Optional volume size override; 0 = the snapshot's size
}

// LaunchConfig contains all settings for launching a spawn-managed EC2 instance.
// Most fields are optional — at minimum, provide InstanceType, Region, and AMI.
// The TTL field should always be set to prevent runaway instances.
type LaunchConfig struct {
	// Core AWS launch parameters
	InstanceType       string   // EC2 instance type, e.g. "m7i.large" or "p4d.24xlarge"
	Region             string   // AWS region, e.g. "us-east-1"
	AvailabilityZone   string   // Optional AZ; leave empty to let EC2 choose
	AMI                string   // AMI ID, e.g. "ami-0abc1234ef567890"
	KeyName            string   // EC2 key pair name for SSH access
	IamInstanceProfile string   // IAM instance profile name (not ARN); spored needs EC2/DynamoDB permissions
	SecurityGroupIDs   []string // Security group IDs; a default spawn SG is created if empty
	SubnetID           string   // VPC subnet ID; leave empty to use default subnet
	// VPCID is the VPC to place managed resources in (security groups, and the
	// subnet chosen for FSx when SubnetID is empty). Empty = the region's
	// default VPC, which is what every call site assumed unconditionally
	// before #673 — so `--vpc` was accepted and the instance launched in the
	// default VPC anyway.
	VPCID    string
	UserData string // User-data, already base64-encoded (passed verbatim to RunInstances, which rejects non-base64 — #127). CLI uses encodeUserDataForOS; SDK callers use launcher.EncodeLinuxUserData.
	// CustomUserData is the caller's own script, run after spawn's bootstrap,
	// that the CLI's user-data builder appends after --user-data's (a sweep
	// row's user_data:, #1327). Never sent to EC2 as is: UserData carries the
	// built result.
	CustomUserData string
	ClientToken    string // Optional RunInstances idempotency token; deterministic in (cluster,entity,generation) for callers like cohort (#108). Empty = today's behavior.
	Spot           bool   // If true, launch as a Spot instance
	SpotMaxPrice   string // Optional Spot max price in $/hr, e.g. "0.50"; empty = on-demand cap
	ReservationID  string // Capacity Reservation / Capacity Block ID to target (RunInstances CapacityReservationSpecification); #216
	CapacityBlock  bool   // If true, consume a Capacity Block for ML (InstanceMarketOptions MarketType=capacity-block); requires ReservationID; #216
	Hibernate      bool   // If true, configure the instance for hibernation support
	PlacementGroup string // Cluster placement group name (MPI / EFA workloads)
	// PlacementGroupPrefix is a transient hint (NOT sent to RunInstances): when an
	// MPI cohort auto-manages placement groups per AZ, runLaunch sets this instead
	// of PlacementGroup so the cohort Actuator can lazily create a per-AZ group
	// (<prefix>-<az>) under AZ fallback. Empty for non-cohort / fixed-PG launches.
	PlacementGroupPrefix string
	EFAEnabled           bool // If true, attach an Elastic Fabric Adapter network interface
	// EFAInterfaces is how many EFA interfaces to attach under EFAEnabled, one
	// per network card (#661). 0 or 1 is the single primary EFA interface with an
	// auto-assigned public IP, as before. More than 1 lays out one interface per
	// card (see EFANetworkInterfaces) and, because EC2 auto-assigns no public IP
	// to a multi-interface instance, Launch waits for running and associates a
	// spawn-tagged Elastic IP to the primary interface; Terminate releases it.
	// The CLI resolves `--efa` to the type's MaximumEfaInterfaces.
	EFAInterfaces int
	// EFASecondaryType is the interface type on each network card after card 0
	// of a multi-card EFA launch (EFAInterfaces > 1, #1404): "" or "efa-only"
	// (the default, EFA device only, no IP) or "efa" (EFA with ENA, a private
	// IP per card, so IP traffic can use every card's bandwidth). Only the
	// primary interface gets the Elastic IP either way. "efa" without a
	// multi-card EFA launch is refused (ValidateEFASecondaryType).
	EFASecondaryType string
	// NoPublicIP launches the instance with private IPs only (#1433): no
	// AllocateAddress, AssociateAddress or Elastic IP release, and no public
	// IP requested on any interface (a single interface asks for none
	// explicitly, since a default subnet would otherwise assign one). Launch
	// needs SubnetID or AvailabilityZone (an AZ is resolved to a subnet and
	// pinned) and first checks the subnet can reach what spored and the SSM
	// agent need, through VPC endpoints or a NAT route
	// ([CheckPrivateNetwork]); it refuses a subnet that cannot, unless
	// AllowMissingEndpoints is set. DNS registration needs a public IP and is
	// refused with it.
	NoPublicIP bool
	// AllowMissingEndpoints launches a NoPublicIP instance even when the
	// subnet's VPC lacks an endpoint or NAT route it needs (#1433). The
	// missing services are still listed. Without NoPublicIP it is refused.
	AllowMissingEndpoints bool
	// AllowBlockPublicAccess launches even when VPC Block Public Access
	// blocks the instance's public IP in the default VPC as AWS creates it,
	// the one case a launch is refused for BPA (#1691,
	// [Client.PreflightBlockPublicAccess]); what BPA blocks is still printed.
	// Anywhere else, and for a NoPublicIP launch, BPA is only warned about,
	// and this changes nothing.
	AllowBlockPublicAccess bool
	// BlockPublicAccessRemedies is which ways out a VPC Block Public Access
	// refusal or warning names (#1702): the zero value, every one, is what a
	// Go caller and `spawn launch` can do. A command that cannot choose the
	// subnet, or launch without a public IP, says so here, so it is not told
	// to use a flag it does not have.
	BlockPublicAccessRemedies BPARemedies
	// SubnetChosen: spawn chose SubnetID (SubnetInAZ's pick, for `--vpc
	// --az` or a multi-EFA launch with no --subnet-id), not the caller. The
	// VPC Block Public Access check then counts an exclusion on another
	// subnet, one the caller could launch into instead, so it warns rather
	// than refuses (#1702 review).
	SubnetChosen bool
	// BootstrapEgress is how a NoPublicIP launch reaches the few hosts outside
	// AWS its bootstrap fetches from when the subnet has no NAT route (#1515):
	// "" or [BootstrapEgressNone], not at all, so such a launch is refused; or
	// [BootstrapEgressProxy], through a spawn egress proxy in the VPC, for the
	// hosts on egressproxy.Allowlist only. The proxy is never implied: it is
	// the owner's opt-in (2026-11-02). Without NoPublicIP it is refused.
	BootstrapEgress string
	// EgressProxyAddr is the private host:port of the egress proxy a
	// BootstrapEgressProxy launch found or created. Launch refuses a launch
	// whose subnet check counts on the proxy when it is empty: the CLI's
	// find-or-create sets it (pkg/egressproxy/deploy), and a caller that has
	// no proxy must not be told its needs are met.
	EgressProxyAddr string

	// spawn-specific tags
	TTL             string
	IdleTimeout     string
	HibernateOnIdle bool
	// TerminateOnIdle makes spored's idle action a terminate instead of a stop
	// (spawn:terminate-on-idle). Set by launch paths whose instances have
	// nothing to come back to — `spawn service` and pool workers (#1146,
	// #1151) — where a stopped instance only keeps billing its EBS volume.
	// It takes precedence over HibernateOnIdle.
	TerminateOnIdle bool
	CostLimit       float64
	DNSName         string

	// IdleCPUPercent is spored's idle CPU threshold, written as idle-cpu in the
	// launch config object (#1359):
	// the instance counts as idle while CPU use is below it. 0 keeps spored's
	// 5% (#1308).
	IdleCPUPercent float64
	// Observability is spored's metrics and tracing configuration, written into
	// the launch config object, but for the spawn:metrics-enabled tag (#1308,
	// #1359).
	Observability SporedObservability

	// DNSDomain and DNSEndpoint point spored at a custom DNS deployment (#891):
	// the zone to register under and the updater's Function URL. Empty means
	// spore.host's, and writes no tag. Validated by the caller (dns.ValidateDomain,
	// dns.ValidateEndpoint) and again by spored, which receives them as the
	// spawn:dns-domain and spawn:dns-endpoint tags.
	DNSDomain   string
	DNSEndpoint string
	// DNSFunctionARN is the Lambda function behind a custom DNSEndpoint (#1158).
	// Not a tag: the launch grants the instance role lambda:InvokeFunctionUrl on
	// it (Client.EnsureDNSInvokeGrant). Empty for spore.host's updater, which the
	// role's baseline policy already grants.
	DNSFunctionARN string

	// Pre-stop hook: runs before any lifecycle-triggered terminate/stop/hibernate
	PreStop        string // Shell command to run before stopping (e.g., "aws s3 sync /results s3://bucket/")
	PreStopTimeout string // Max time to wait for pre-stop command (default: 5m)

	// Spot-interruption webhook (#228): an optional, fire-once best-effort POST
	// spored emits when an AWS spot interruption notice arrives, so an off-node
	// consumer learns about the reclamation inside the ~2-minute window. Opt-in;
	// empty URL = today's behavior. spored never awaits or retries it.
	SpotInterruptionWebhookURL string // POST target; empty disables the webhook
	WebhookCorrelation         string // opaque caller blob, echoed verbatim in the payload, never parsed
	WebhookTimeout             string // hard cap on the POST (default 2s) so it can't eat the window

	// Completion webhook (#497): an optional, fire-once best-effort POST spored
	// emits when the on-instance completion sentinel (CompletionFile) is
	// detected, so a caller can wait on ITS OWN webhook/queue instead of
	// polling an artifact against a pre-guessed wall-clock deadline. Shares
	// WebhookCorrelation/WebhookTimeout above with the spot webhook.
	CompletionWebhookURL string // POST target; empty disables the webhook

	// Completion signal settings
	OnComplete      string // Action: terminate, stop, hibernate
	CompletionFile  string // File path to watch (default: /tmp/SPAWN_COMPLETE)
	CompletionDelay string // Grace period before action (default: 30s)

	// Session management
	SessionTimeout string // Auto-logout idle shells (default: 30m, 0 to disable)

	// Username is the instance's primary Linux user (e.g. "ec2-user"). Tagged as
	// spawn:local-username so spored can run the pre-stop hook as this user
	// instead of root — otherwise ~/$HOME resolve to /root and a hook like
	// `aws s3 sync ~/out s3://…` silently syncs the wrong dir (#63). Empty = older
	// behavior (run as root).
	Username string

	// Job array settings
	JobArrayID      string // Unique job array ID (e.g., "compute-20260113-abc123")
	JobArrayName    string // User-friendly job array name (e.g., "compute")
	JobArraySize    int    // Total number of instances in the array
	JobArrayIndex   int    // This instance's index (0..N-1)
	JobArrayCommand string // Command to run on all instances (optional)

	// Parameter sweep settings
	SweepID    string            // Unique sweep ID (e.g., "hyperparam-20260115-abc123")
	SweepName  string            // User-friendly sweep name (e.g., "hyperparam")
	SweepIndex int               // This instance's index in the sweep (0..N-1)
	SweepSize  int               // Total number of parameter sets in the sweep
	Parameters map[string]string // Parameter key-value pairs for PARAM_* env vars and tags

	// Shared storage settings
	EFSID         string // EFS filesystem ID to mount (fs-xxx)
	EFSMountPoint string // EFS mount point (default: /efs)

	// FSx Lustre settings
	FSxLustreCreate    bool   // Create new FSx Lustre filesystem
	FSxLifecycle       string // "ephemeral" | "durable" — REQUIRED when FSxLustreCreate (#193). Lifetime is explicit, never inferred.
	FSxTTL             string // Time-to-live for a durable FSx (e.g. "7d"); required when FSxLifecycle=="durable". Stamped as spawn:ttl-deadline for the reaper (#192).
	FSxLustreID        string // Existing FSx filesystem ID to mount (fs-xxx)
	FSxPending         string // Async-created FSx id, still CREATING — tagged spawn:fsx-pending for spored to wait/mount (#194 ephemeral)
	FSxMountName       string // Per-filesystem Lustre mount name (e.g. "q5pdvb4v") — from FSx API
	FSxLustreRecall    string // Recall FSx by stack name
	FSxStorageCapacity int32  // Storage capacity in GB (1200, 2400, +2400)
	FSxS3Bucket        string // S3 bucket for import/export
	FSxImportPath      string // S3 import path (s3://bucket/prefix)
	FSxExportPath      string // S3 export path (s3://bucket/prefix)
	FSxMountPoint      string // FSx mount point (default: /fsx)

	// Compliance settings
	EBSEncrypted   bool   // Force EBS encryption (compliance requirement)
	EBSKMSKeyID    string // Customer-managed KMS key for EBS encryption
	IMDSv2Enforced bool   // Compliance mode asked for IMDSv2; every launch requires it regardless (#1588, imds.go)
	IMDSv2HopLimit int    // IMDS PUT response hop limit (0: IMDSHopLimit; see imds.go)

	// Slack lifecycle notifications
	// The settings below to WebAuth are spored settings fixed at launch: they go
	// into the launch config object (pkg/launchconfig, #1359), not tags.
	SlackWorkspaceID   string // Slack workspace ID (slack-workspace-id)
	NotifyURL          string // spore-bot Lambda Function URL (notify-url)
	NotifyCommand      string // Slash command for workspace routing (notify-command)
	NotifyPlatform     string // Chat platform: "slack"(default)/"teams"/"discord" (notify-platform, #2)
	ActivePortsRaw     string // comma-separated ports to monitor (active-ports)
	ActiveProcessesRaw string // comma-separated process names (active-processes)

	// DCV application streaming
	DCVSessionID string // NICE DCV session ID — activates DCV idle detection in spored (e.g. "console")
	AppName      string // Catalog application name — informational tag (e.g. "paraview")

	// Web-UI application streaming (#590). When AppMode=="web", spored probes the
	// app's own HTTP port instead of a DCV session and fronts it with a TLS
	// reverse proxy on :443 (no DCV). Mutually exclusive with DCVSessionID.
	AppMode         string // "web" for a port-served app; empty otherwise (app-mode)
	ReadyPort       int    // container HTTP port to probe + proxy, e.g. 8888 (ready-port)
	ReadyHealthPath string // HTTP path probed for readiness, default "/" (ready-path)
	WebAuth         string // web proxy auth: "token" (default, spored gates :443 with a token) or "none" (web-auth)

	RootVolumeSizeGiB int32 // Override root EBS volume size in GiB (0 = use default 20 GiB)

	// AttachVolumes attaches additional EBS data volumes created from snapshots,
	// each mounted at a path inside the instance (optionally read-only) — so large
	// reference data (e.g. a Kraken2 DB) lives in a re-snapshottable volume instead
	// of being baked into a custom AMI (#144). Each volume is created from the
	// snapshot at launch with DeleteOnTermination=true, so it dies with the
	// ephemeral instance; the snapshot persists and is reused.
	AttachVolumes []AttachVolumeSpec

	// Pricing (populated at launch from AWS Pricing API)
	PricePerHour float64 // actual on-demand rate; 0 means look it up
	// PriceSource says where PricePerHour came from: "live" (the AWS Price
	// List), "static" (truffle's fallback table), or "" (caller-supplied or
	// unknown). Written as spawn:price-source, so a cost computed later from
	// spawn:price-per-hour can say whether it rests on a live or a static rate
	// (#1076; static prices must be labelled as static).
	PriceSource string

	// Metadata
	Name string
	Tags map[string]string

	// SpawnVersion is the resolved version of the launching spawn binary
	// (cmd.version(), i.e. buildinfo.Version(cmd.Version)) — written to
	// spawn:version so a launched instance's tags reflect the ACTUAL spawn
	// that created it, not a restated literal (spawn#515: buildTags used to
	// hard-code "0.1.0" here regardless of the real version, on every
	// instance spawn has ever launched). Empty is tolerated (older/SDK
	// callers that don't set it): buildTags simply omits the tag rather than
	// writing a false value, since pkg/aws cannot import cmd to resolve it
	// itself.
	SpawnVersion string

	// TargetOS is the operating system of the instance ("windows" or "linux";
	// "" = treated as linux). Set at launch from --os or AMI auto-detection
	// (IsWindowsAMI) and written as the spawn:os tag so connect and the
	// server-side reaper can branch on it without re-describing the AMI.
	TargetOS string

	// NestedVirtualization enables running a hypervisor (KVM/Hyper-V) inside the
	// instance — i.e. hardware-accelerated nested VMs on a *virtual* instance,
	// no bare-metal required. Only C8i/M8i/R8i support it (RunInstances rejects
	// it otherwise). Used e.g. to build a Windows AMI with accelerated qemu/KVM.
	NestedVirtualization bool
}

// LaunchResult contains information about the launched instance returned by [Client.Launch].
type LaunchResult struct {
	InstanceID       string    // EC2 instance ID, e.g. "i-0abc123def456"
	Name             string    // Value of the Name EC2 tag set at launch
	Region           string    // AWS region the instance was launched into, e.g. "us-east-1"
	PublicIP         string    // Public IPv4 address; empty if no public IP was assigned
	PrivateIP        string    // Private IPv4 address within the VPC
	AvailabilityZone string    // AZ where the instance was placed, e.g. "us-east-1a"
	State            string    // Initial instance state — typically "pending"
	KeyName          string    // EC2 key pair name used for SSH access
	LaunchTime       time.Time // Server-authoritative launch time from RunInstances; zero if the API omitted it
	// ZoneAttempts are the RunInstances attempts that failed on capacity
	// before this one launched, in other zones (LaunchWithZoneFallback,
	// #1458). Empty when the first attempt launched.
	ZoneAttempts []ZoneAttempt
}

// LaunchError wraps a RunInstances failure with the verbatim AWS error code
// extracted as a Go value, so callers can classify failures (capacity vs quota
// vs config) on an explicit code rather than string-matching a wrapped message
// (#108). Code is the AWS API error code (e.g. "InsufficientInstanceCapacity",
// "RequestLimitExceeded", "Unsupported", "MaxSpotInstanceCountExceeded"), or ""
// if the underlying error wasn't an AWS API error. The original error is
// preserved via Unwrap, so errors.As(err, &smithyAPIErr) still works too.
type LaunchError struct {
	Code string
	err  error
}

func (e *LaunchError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("failed to launch instance: %s: %v", e.Code, e.err)
	}
	return fmt.Sprintf("failed to launch instance: %v", e.err)
}

func (e *LaunchError) Unwrap() error { return e.err }

// LaunchErrorDetail returns a launch error's AWS error code and a message for
// a person: AWS's own message when there is one, not the SDK's operation,
// status and RequestID wrapping around it nor the LaunchError's "failed to
// launch instance: CODE:" prefix, plus a note when the launch's deadline cut a
// retry short, since that is why a transient error ended the launch. The code
// is the LaunchError's, or the AWS error's when Launch failed before
// RunInstances. An error with no AWS error in it is returned whole.
//
// Both cohort classifiers (taskcohort for pools, mpicohort for job arrays and
// MPI) put it in the Fault a member's failure line prints (#1448, #1462), so
// the two paths read alike.
func LaunchErrorDetail(err error) (code, msg string) {
	var le *LaunchError
	if errors.As(err, &le) {
		code = le.Code
	}
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return code, err.Error()
	}
	if code == "" {
		code = apiErr.ErrorCode()
	}
	msg = apiErr.ErrorMessage()
	if msg == "" {
		msg = err.Error()
	}
	for _, ctxErr := range []error{context.DeadlineExceeded, context.Canceled} {
		if errors.Is(err, ctxErr) {
			msg += " (still failing when the launch was stopped: " + ctxErr.Error() + ")"
		}
	}
	return code, msg
}

// newLaunchError builds a LaunchError, extracting the verbatim AWS error code
// from the smithy.APIError in the chain if present.
func newLaunchError(err error) error {
	le := &LaunchError{err: err}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		le.Code = apiErr.ErrorCode()
	}
	return le
}

// isTransientIAMInstanceProfilePropagation reports whether err is RunInstances
// rejecting a just-created scoped instance profile with "Invalid IAM Instance
// Profile name" (spawn#572). This is deliberately narrow: it matches only the
// InvalidParameterValue whose message says the IAM instance profile name is
// invalid, not every InvalidParameterValue — most InvalidParameterValue errors
// (a bad instance type, a bad AMI, etc.) are genuine config problems, and
// retrying those would just waste time before failing the same way.
//
// Why this happens: pkg/aws/iam.go's CreateOrGetInstanceProfile already waits
// (fixed 10s sleep) and confirms the profile via GetInstanceProfile before
// returning it — but that only proves the profile is visible on the IAM
// control plane. RunInstances consumes the profile through EC2's own, separate
// IAM→EC2 propagation path, which AWS documents as independently eventually
// consistent and explicitly recommends retrying RunInstances against. Under
// concurrent launches, one profile can lose that second race even though the
// IAM-side confirmation already passed.
func isTransientIAMInstanceProfilePropagation(err error) bool {
	if err == nil {
		return false
	}
	const wantMsg = "Invalid IAM Instance Profile name"
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		if apiErr.ErrorCode() != "InvalidParameterValue" {
			return false
		}
		return strings.Contains(apiErr.ErrorMessage(), wantMsg) || strings.Contains(err.Error(), wantMsg)
	}
	// Fallback for non-modeled errors that only carry code+message in the string
	// (mirrors isAlreadyExists/isThrottle in iam.go).
	msg := err.Error()
	return strings.Contains(msg, "InvalidParameterValue") && strings.Contains(msg, wantMsg)
}

// runInstancesAPI is the slice of EC2 that runInstancesWithRetry needs —
// narrow enough to fake in tests (mirrors describeInstancesAPI/
// describeVolumesAPI in cleanup.go). *ec2.Client satisfies it.
type runInstancesAPI interface {
	RunInstances(ctx context.Context, in *ec2.RunInstancesInput, optFns ...func(*ec2.Options)) (*ec2.RunInstancesOutput, error)
}

// iamInstanceProfilePropagationBackoff is the retry schedule for the specific
// transient in [isTransientIAMInstanceProfilePropagation] (spawn#572). The
// attempts land 0, 2, 6, 14, 30 and 60 seconds after the first rejection.
// CloudTrail for a 4-worker pool (spawn#1448) had the profile usable about 7s
// after the first rejection, and IAM propagation has a longer tail than that,
// so the schedule reaches a minute; a genuinely bad profile name still fails,
// a minute later.
var iamInstanceProfilePropagationBackoff = []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second}

// InstanceProfilePropagationRetryWindow is how long Launch keeps retrying a
// RunInstances that EC2 rejects for a just-created instance profile (#572):
// the sum of the backoff schedule. A caller that bounds Launch with a context
// deadline (the pool's cohort launch budget, #1448) must allow at least this
// much on top of Launch's other calls, or the deadline, not the retry schedule,
// decides when the launch gives up.
func InstanceProfilePropagationRetryWindow() time.Duration {
	var total time.Duration
	for _, d := range iamInstanceProfilePropagationBackoff {
		total += d
	}
	return total
}

// runInstancesSleep waits d or until ctx ends, returning ctx's error in that
// case. A package var so the retry tests count and steer the backoff without
// paying its wall-clock cost.
var runInstancesSleep = func(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// runInstancesWithRetry calls RunInstances, retrying ONLY the specific
// transient IAM→EC2 instance-profile-propagation error (spawn#572), with the
// backoff schedule in iamInstanceProfilePropagationBackoff. Any other error —
// including a genuinely invalid InvalidParameterValue (bad instance type, bad
// AMI, etc.) or any other AWS error — is returned immediately with no retry:
// this must not become a blanket retry-on-any-launch-error mechanism.
//
// Every attempt sends the same input, ClientToken included, so a retry is the
// same request to EC2.
//
// If ctx ends while the transient is still being retried, the error returned
// wraps both ctx's error and the last AWS rejection. Returning ctx's error
// alone dropped the AWS code, which is how a pool worker came to be reported
// as "terminal/" with no reason (#1448).
//
// Retrying RunInstances here is safe from an orphan-resource perspective:
// Provision (pkg/launcher/provision.go) creates the instance record, tags, and
// any ephemeral FSx strictly AFTER RunInstances succeeds (#213) — a rejected
// RunInstances call has created nothing, so a retry attempt accumulates no
// partial state to clean up.
func runInstancesWithRetry(ctx context.Context, api runInstancesAPI, input *ec2.RunInstancesInput) (*ec2.RunInstancesOutput, error) {
	var rejected error // the last transient rejection, kept for a ctx that ends
	for attempt := 0; ; attempt++ {
		result, err := api.RunInstances(ctx, input)
		if err == nil {
			return result, nil
		}
		if rejected != nil && ctx.Err() != nil {
			if isTransientIAMInstanceProfilePropagation(err) {
				rejected = err
			}
			return nil, retryStopped(ctx.Err(), attempt, rejected)
		}
		if !isTransientIAMInstanceProfilePropagation(err) || attempt >= len(iamInstanceProfilePropagationBackoff) {
			return nil, err
		}
		rejected = err
		if serr := runInstancesSleep(ctx, iamInstanceProfilePropagationBackoff[attempt]); serr != nil {
			return nil, retryStopped(serr, attempt+1, rejected)
		}
	}
}

// retryStopped is the error for a #572 retry cut short by its context: it
// wraps both, so errors.Is finds the context error and errors.As the AWS one.
func retryStopped(ctxErr error, attempts int, rejected error) error {
	return fmt.Errorf("RunInstances retry stopped (%w) after %d attempt(s) rejected with: %w", ctxErr, attempts, rejected)
}

// Launch starts a new EC2 instance as described by launchConfig and returns its
// ID, IP addresses, and initial state. All spawn: lifecycle tags (TTL, idle
// timeout, DNS name, cost limit, etc.) are applied at launch time so spored
// can manage the instance autonomously after the caller disconnects.
//
// If LaunchConfig.PricePerHour is 0, Launch resolves the on-demand rate through
// truffle, the suite's pricing authority (#533). See [resolvePricePerHour].
func (c *Client) Launch(ctx context.Context, launchConfig LaunchConfig) (*LaunchResult, error) {
	// Leave no trace (spawn#1654): mark spawn active in the launch region's
	// lifecycle lease before anything is created, and in the global scope
	// when the instance runs on spawn's IAM, whether this launch created the
	// profile or reuses it (spawn#1743): a nested child, --instance-profile
	// naming a spawn profile, or a profile set up earlier in the process. It
	// fails the launch only while a teardown runs there (spawn#1726).
	if err := lifecyclemark.Mark(ctx, c.cfg, lifecyclemark.LaunchScopes(c.regionalConfig(launchConfig.Region).Region, launchConfig.IamInstanceProfile)...); err != nil {
		return nil, err
	}
	// A global teardown this process waited for may have deleted the profile
	// (spawn#1754): set it up again, or fail now rather than at RunInstances.
	if err := c.recheckReusedProfile(ctx, launchConfig.IamInstanceProfile); err != nil {
		return nil, err
	}
	p, err := c.prepareLaunch(ctx, launchConfig)
	if err != nil {
		return nil, err
	}
	// Launch instance. runInstancesWithRetry retries only the narrow #572
	// transient (a freshly-created scoped instance profile that's visible on
	// the IAM control plane but hasn't yet propagated to EC2's consumption
	// path) — any other error, including other InvalidParameterValue causes,
	// fails immediately.
	result, err := runInstancesWithRetry(ctx, p.ec2, p.input)
	if err != nil {
		return nil, newLaunchError(err)
	}
	return c.completeLaunch(ctx, p, result)
}

// preparedLaunch is everything Launch builds and creates before RunInstances:
// the regional client, the resolved config, the RunInstancesInput (tags, user
// data, profile, groups, key, block devices), and the AMI facts the spot price
// record needs. One preparedLaunch can be sent to RunInstances more than once
// (the zone fallback, #1458) without anything before it being redone.
type preparedLaunch struct {
	ec2   *ec2.Client
	cfg   LaunchConfig
	input *ec2.RunInstancesInput
	tags  []types.Tag
	ami   amiLaunchInfo
}

// prepareLaunch is Launch up to RunInstances: validation, the private-network
// pre-flight, tags, the launch config object, and the RunInstancesInput.
func (c *Client) prepareLaunch(ctx context.Context, launchConfig LaunchConfig) (*preparedLaunch, error) {
	// Reject an unparseable TTL or lifecycle duration before any AWS call, so a
	// value nothing could enforce never reaches a running instance (#990).
	if err := launchConfig.ValidateDurations(); err != nil {
		return nil, err
	}
	// And a nested-spawn role with no TTL, whoever named it (#1375): the CLI
	// refuses it earlier on every path, this is the backstop for SDK callers.
	if err := launchConfig.ValidateNestedSpawnTTL(); err != nil {
		return nil, err
	}
	// Likewise user data over EC2's size limit: RunInstances would refuse it
	// with a 400 after the identity, pricing and AMI calls below (#1063).
	if err := launchConfig.ValidateUserDataSize(); err != nil {
		return nil, err
	}
	// And --efa-secondary-type efa with no secondary card to apply it to
	// (#1404), which would otherwise be dropped without a word.
	if err := launchConfig.ValidateEFASecondaryType(); err != nil {
		return nil, err
	}
	// And more than one EFA interface with no subnet or AZ to put them in
	// (#1410). The CLI and Provision refuse it before anything is created.
	if err := launchConfig.ValidateEFASubnet(); err != nil {
		return nil, err
	}
	// And a private-only launch (#1433) with no subnet to check, or with DNS
	// registration, which needs the public IP it will not have.
	if err := launchConfig.ValidateNoPublicIP(); err != nil {
		return nil, err
	}

	// Update config for region
	ec2Client := c.regionalEC2(launchConfig.Region)

	// A private-only launch checks, before anything is created, that its subnet
	// can reach what spored and the SSM agent need (#1433). The CLI has run it
	// already, so this is a cache hit there; an SDK caller gets it here. With
	// only an AZ the subnet is chosen and pinned, so the check is of the subnet
	// the instance lands in.
	check, err := c.PreflightNoPublicIP(ctx, &launchConfig, nil, os.Stderr)
	if err != nil {
		return nil, err
	}
	// A check that counts on the egress proxy (#1515) is only true once there
	// is one: the CLI finds or creates it and sets EgressProxyAddr. A caller
	// that opted in without one would be told its needs are met when nothing
	// in the VPC meets them.
	if err := check.requireEgressProxy(launchConfig); err != nil {
		return nil, err
	}
	// VPC Block Public Access (#1691): an instance with a public IP reaches
	// S3 and EC2 through the internet gateway, which BPA can block, and would
	// retire at boot. The CLI has checked already (a cache hit there); an SDK
	// caller gets it here. A --no-public-ip launch was checked above, with its
	// subnet's network.
	if _, err := c.PreflightBlockPublicAccess(ctx, &launchConfig, os.Stderr); err != nil {
		return nil, err
	}

	if launchConfig.SpawnVersion == "" {
		launchConfig.SpawnVersion = CallerVersion
	}

	// --on-idle hibernate / --on-complete hibernate imply hibernation
	// configuration (#949). Before tags, block devices and the Spot options are
	// built, so the encrypted RAM-sized root, HibernationOptions and a persistent
	// request's hibernate interruption behaviour all follow from it.
	c.prepareHibernation(ctx, &launchConfig)

	// Tags, through the code that also renders a detached sweep member's (#1330):
	// caller identity, account name, the on-demand price via truffle (#533,
	// stored in spawn:price-per-hour so spored can compute effective cost; see
	// [resolvePricePerHour]), then buildTags.
	tagger, err := c.NewLaunchTagger(ctx)
	if err != nil {
		return nil, err
	}
	tags, err := tagger.tags(ctx, &launchConfig)
	if err != nil {
		return nil, err
	}

	// The launch config object spawn:config names (#1359), stored before
	// RunInstances so spored finds it at first boot. Same config, same bytes,
	// same sha as the tag buildTags wrote; checked rather than assumed.
	cfgBody, cfgSHA, err := LaunchConfigObject(launchConfig)
	if err != nil {
		return nil, err
	}
	if launchTagValue(tags, launchconfig.Tag) != cfgSHA {
		return nil, fmt.Errorf("internal error: the launch config object hashes to %q but the instance would be tagged %s=%q",
			cfgSHA, launchconfig.Tag, launchTagValue(tags, launchconfig.Tag))
	}
	if cfgBody != nil {
		if err := c.storeLaunchConfigObject(ctx, launchConfig.Region, tagger.accountID, cfgBody, cfgSHA); err != nil {
			return nil, err
		}
		warnUnmanagedProfileForObject(launchConfig.IamInstanceProfile, cfgBody)
	}

	// Build block device mappings from the AMI's registered root device. The
	// root mapping's DeviceName must equal the AMI's RootDeviceName or the size/
	// encryption override lands on a non-root device and EC2 keeps the AMI's
	// default root — silently on /dev/sda1 AMIs like Ubuntu/Rocky (#284). The
	// AMI's root snapshot also sets a hard minimum size: EC2 rejects a root
	// volume smaller than its snapshot (InvalidBlockDeviceMapping), so a custom
	// AMI with a large baked root launches without --volume-size (#25). Both come
	// from one DescribeImages call, which also gives the billing platform the
	// spot price record needs (#1442).
	ami := launchInfoFromAMI(ctx, ec2Client, launchConfig.AMI)
	rootDeviceName, amiMinGiB := ami.rootDeviceName, ami.minRootGiB

	// Build run instances input
	input := &ec2.RunInstancesInput{
		InstanceType: types.InstanceType(launchConfig.InstanceType),
		ImageId:      aws.String(launchConfig.AMI),
		MinCount:     aws.Int32(1),
		MaxCount:     aws.Int32(1),
		UserData:     aws.String(launchConfig.UserData),
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeInstance,
				Tags:         tags,
			},
			{
				ResourceType: types.ResourceTypeVolume,
				Tags:         tags,
			},
		},
	}

	// Only set KeyName when one was provided. RunInstances rejects an empty-string
	// KeyName ("Invalid value '' for keyPairNames"); omitting the field is the
	// supported way to launch with no key pair — the headless / SSM-only case
	// (lagotto launches without an SSH key and connects via SSM, #130).
	input.KeyName = keyNameOrNil(launchConfig.KeyName)

	// Idempotency token (optional). With it, a retry after a network timeout
	// won't double-launch, and the caller can resolve the Ambiguous fault class
	// ("did RunInstances succeed before the response was lost?"). Empty = today's
	// behavior (no token). (#108)
	if launchConfig.ClientToken != "" {
		input.ClientToken = aws.String(launchConfig.ClientToken)
	}

	// Add IAM instance profile if specified
	if launchConfig.IamInstanceProfile != "" {
		input.IamInstanceProfile = &types.IamInstanceProfileSpecification{
			Name: aws.String(launchConfig.IamInstanceProfile),
		}
	}

	// Multi-interface EFA (#661) needs the type's network-card layout and, with
	// no subnet, the AZ's subnet: AWS calls, so it is laid out here rather than
	// in applyLaunchSettings, which then leaves these interfaces alone. A
	// detached sweep refuses it (cmd/launch_sweep_detached_settings.go).
	if launchConfig.EFAEnabled && launchConfig.EFAInterfaces > 1 {
		capacity, err := c.EFACapacityInRegion(ctx, launchConfig.InstanceType, launchConfig.Region)
		if err != nil {
			return nil, fmt.Errorf("EFA validation: %w", err)
		}
		// RunInstances wants an explicit subnet on every interface once there is
		// more than one ("Each network interface requires either a subnet or a
		// network interface ID"); a single interface may leave it to EC2.
		// ValidateEFASubnet, above, made sure there is a subnet or an AZ.
		cfg := launchConfig
		if cfg.SubnetID == "" {
			subnet, err := c.GetSubnetForAZ(ctx, cfg.Region, cfg.AvailabilityZone, cfg.VPCID)
			if err != nil {
				return nil, fmt.Errorf("subnet for %d EFA interfaces in %s: %w", cfg.EFAInterfaces, cfg.AvailabilityZone, err)
			}
			cfg.SubnetID = subnet
		}
		nis, err := EFALaunchInterfaces(cfg, capacity)
		if err != nil {
			return nil, err
		}
		input.NetworkInterfaces = nis
	}

	// Everything else RunInstances takes from the config: block devices,
	// network, placement, hibernation, Spot, capacity reservation, IMDS and CPU
	// options. Shared with a detached sweep member's launch (LaunchSettings), so
	// the Lambda that launches one composes these exactly as this does (#1353).
	// With NoPublicIP, no public IP on any interface (#1433), the multi-card
	// layout above included.
	applyLaunchSettings(input, launchConfig, rootDeviceName, amiMinGiB, tags)
	return &preparedLaunch{ec2: ec2Client, cfg: launchConfig, input: input, tags: tags, ami: ami}, nil
}

// completeLaunch is Launch after RunInstances succeeded: the per-instance
// tags, the spot price record, and any Elastic IP.
func (c *Client) completeLaunch(ctx context.Context, p *preparedLaunch, result *ec2.RunInstancesOutput) (*LaunchResult, error) {
	ec2Client, launchConfig, input, tags, ami := p.ec2, p.cfg, p.input, p.tags, p.ami
	if len(result.Instances) == 0 {
		return nil, fmt.Errorf("no instances returned")
	}

	// Name the original instance on its persistent Spot request, so the reaper
	// can tell a replacement launched by a leaked request apart (#950).
	tagOriginalInstance(ctx, ec2Client, launchConfig, result.Instances[0])

	// Best-effort: propagate each attached snapshot's custom tags onto the volume
	// created from it, so a data volume is traceable back to its source DB (#161).
	// RunInstances tags all volumes uniformly, so per-volume snapshot tags must be
	// applied here. Never fatal — a tagging failure must not fail the launch.
	if len(launchConfig.AttachVolumes) > 0 {
		if err := c.propagateSnapshotTagsToVolumes(ctx, ec2Client, result.Instances[0], launchConfig.AttachVolumes, tags); err != nil {
			fmt.Fprintf(os.Stderr, "⚠️  could not propagate snapshot tags to attached volumes: %v\n", err)
		}
	}

	// Best-effort: record what this spot instance actually pays, so spored and
	// `spawn status` don't cost it at the on-demand rate (#896). The platform
	// comes from the AMI and the zone from the response (or the request), so
	// the just-launched instance is not re-described into EC2's
	// eventual-consistency window (#1442).
	if launchConfig.Spot {
		recordLaunchSpotPrice(ctx, ec2Client, launchedForSpotPrice(result.Instances[0], ami, launchConfig.AvailabilityZone))
	}

	launched := newLaunchResult(result.Instances[0], launchConfig.Name, launchConfig.Region, launchConfig.KeyName)

	// Multi-interface EFA (#661): no public IP was requested, because EC2 refuses
	// one on a multi-interface instance. Associate an Elastic IP to the primary
	// interface once the instance is running, so SSH, `spawn connect`, DNS and
	// spored all see a public address as on any other launch. If that fails the
	// instance is terminated rather than left running unreachable.
	// With NoPublicIP (#1433) there is no public address to give it: no
	// Elastic IP is allocated, associated or later released.
	if !launchConfig.NoPublicIP && NeedsLaunchElasticIP(input.NetworkInterfaces) {
		// The ARN tag is what lets spored release the address itself (#661);
		// RunInstances reports the owning account, so no extra call is needed.
		instanceARN := ""
		if owner := aws.ToString(result.OwnerId); owner != "" {
			instanceARN = elasticip.InstanceARN(launchConfig.Region, owner, launched.InstanceID)
		}
		ip, alloc, eerr := attachLaunchElasticIP(ctx, ec2Client, launchConfig.Name, launched.InstanceID, instanceARN, tags)
		if eerr != nil {
			if terr := c.Terminate(ctx, launchConfig.Region, launched.InstanceID); terr != nil {
				return nil, fmt.Errorf("instance %s launched with %d network interfaces but its Elastic IP could not be attached (%w); "+
					"terminating it ALSO failed — terminate it by hand (spawn terminate %s): %v",
					launched.InstanceID, len(input.NetworkInterfaces), eerr, launched.InstanceID, terr)
			}
			return nil, fmt.Errorf("instance %s launched with %d network interfaces but its Elastic IP could not be attached, so it was terminated: %w",
				launched.InstanceID, len(input.NetworkInterfaces), eerr)
		}
		launched.PublicIP = ip
		launched.State = string(types.InstanceStateNameRunning)
		fmt.Fprintf(os.Stderr, "Elastic IP %s (%s) associated to the primary interface; released on spawn terminate\n", ip, alloc)
	}
	return launched, nil
}

// propagateSnapshotTagsToVolumes copies each attached snapshot's CUSTOM tags onto
// the EBS volume created from it at launch, plus a spawn:from-snapshot=<snap>
// provenance tag (#161). It deliberately skips the snapshot's own Name and any
// spawn:* baseline tags, so a spore's data volume isn't stamped with the
// snapshot's name (which would confuse Cost Explorer / cleanup tooling). The
// attach specs map to device names via AttachDeviceName in the same order as
// buildBlockDevices, so volume i is found at AttachDeviceName(i).
//
// volumeTags is the set RunInstances already put on every volume. The volume's
// 50-tag limit is shared with it, and CreateTags fails the whole call when it
// is exceeded, so only what fits is added, provenance first (#1336).
func (c *Client) propagateSnapshotTagsToVolumes(ctx context.Context, ec2Client *ec2.Client, instance types.Instance, specs []AttachVolumeSpec, volumeTags []types.Tag) error {
	// Map device name → created volume ID from the launch response.
	volByDevice := map[string]string{}
	for _, bdm := range instance.BlockDeviceMappings {
		if bdm.Ebs != nil && bdm.Ebs.VolumeId != nil {
			volByDevice[aws.ToString(bdm.DeviceName)] = aws.ToString(bdm.Ebs.VolumeId)
		}
	}
	for i, spec := range specs {
		volID := volByDevice[AttachDeviceName(i)]
		if volID == "" {
			continue // volume id not yet visible; skip rather than guess
		}
		tags := []types.Tag{{Key: aws.String("spawn:from-snapshot"), Value: aws.String(spec.SnapshotID)}}
		// Read the source snapshot's custom tags.
		desc, err := ec2Client.DescribeSnapshots(ctx, &ec2.DescribeSnapshotsInput{
			SnapshotIds: []string{spec.SnapshotID},
		})
		if err == nil {
			for _, s := range desc.Snapshots {
				tags = append(tags, propagatableSnapshotTags(s.Tags)...)
			}
		}
		tags, dropped := fitVolumeTags(volumeTags, tags)
		if len(dropped) > 0 {
			fmt.Fprintf(os.Stderr, "⚠️  volume %s: %d snapshot tag(s) not copied, over AWS's %d tags per volume: %s\n",
				volID, len(dropped), awsMaxTagsPerResource, strings.Join(dropped, ", "))
		}
		if len(tags) == 0 {
			continue
		}
		if _, err := ec2Client.CreateTags(ctx, &ec2.CreateTagsInput{
			Resources: []string{volID},
			Tags:      tags,
		}); err != nil {
			return fmt.Errorf("tag volume %s: %w", volID, err)
		}
	}
	return nil
}

// newLaunchResult maps a RunInstances instance into a LaunchResult. Placement,
// State, and LaunchTime are optional nested/pointer fields in the API response;
// guard against nil so a response that omits them (some AWS-compatible endpoints
// do) doesn't panic. region is the caller's resolved launch region — RunInstances
// doesn't echo it back, so it's threaded in from the LaunchConfig.
func newLaunchResult(instance types.Instance, name, region, keyName string) *LaunchResult {
	var az string
	if instance.Placement != nil {
		az = valueOrEmpty(instance.Placement.AvailabilityZone)
	}
	var state string
	if instance.State != nil {
		state = string(instance.State.Name)
	}
	var launchTime time.Time
	if instance.LaunchTime != nil {
		launchTime = *instance.LaunchTime
	}
	return &LaunchResult{
		InstanceID:       valueOrEmpty(instance.InstanceId),
		Name:             name,
		Region:           region,
		PrivateIP:        valueOrEmpty(instance.PrivateIpAddress),
		PublicIP:         valueOrEmpty(instance.PublicIpAddress),
		AvailabilityZone: az,
		State:            state,
		KeyName:          keyName,
		LaunchTime:       launchTime,
	}
}

// keyNameOrNil returns a *string for RunInstances.KeyName: the name when set,
// or nil to omit the field entirely. An empty-string KeyName is rejected by EC2
// ("Invalid value ” for keyPairNames"); nil means "launch with no key pair",
// which is the SSM-only headless path (#130).
func keyNameOrNil(keyName string) *string {
	if keyName == "" {
		return nil
	}
	return aws.String(keyName)
}

// IsWindowsAMI reports whether the given AMI is a Windows image. Best-effort:
// any error (AMI not found, no permission) returns false, so callers default to
// the Linux/SSH path. Used at launch to choose an RSA keypair (Windows password
// decryption needs RSA) vs the default ED25519.
func (c *Client) IsWindowsAMI(ctx context.Context, region, amiID string) bool {
	if amiID == "" {
		return false
	}
	ec2Client := c.regionalEC2(region)
	out, err := ec2Client.DescribeImages(ctx, &ec2.DescribeImagesInput{
		ImageIds: []string{amiID},
	})
	if err != nil || len(out.Images) == 0 {
		return false
	}
	// EC2 sets Platform to "windows" for Windows AMIs; it's empty for Linux.
	return strings.EqualFold(string(out.Images[0].Platform), "windows")
}

func valueOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// CheckKeyPairExists checks if a key pair exists in AWS EC2
func (c *Client) CheckKeyPairExists(ctx context.Context, region, keyName string) (bool, error) {
	ec2Client := c.regionalEC2(region)

	input := &ec2.DescribeKeyPairsInput{
		KeyNames: []string{keyName},
	}

	_, err := ec2Client.DescribeKeyPairs(ctx, input)
	if err != nil {
		// Check if it's a "not found" error
		if contains(err.Error(), "InvalidKeyPair.NotFound") || contains(err.Error(), "does not exist") {
			return false, nil
		}
		return false, fmt.Errorf("failed to check key pair: %w", err)
	}

	return true, nil
}

// ImportKeyPair imports a public key to AWS EC2, tagging it spawn:managed so
// `spawn cleanup`/`resources` can find it (#258). ImportKeyPair supports
// tag-on-create, so no separate CreateTags call is needed.
//
// spawn:purpose says which kind of key it is (#1621). A key imported by a
// --nested-spawn head is that head's, for one session: its private half lives
// on the head and dies with it, so it is tagged keypairsweep.PurposeSession,
// and the TTL reaper and `spawn cleanup --session-keys` delete it once
// nothing uses it. Any other caller is importing a workstation's long-lived
// key, reused by every launch from that machine: keypairsweep.PurposeWorkstation,
// which neither ever touches.
func (c *Client) ImportKeyPair(ctx context.Context, region, keyName string, publicKey []byte) error {
	if err := lifecyclemark.Mark(ctx, c.cfg, c.regionalConfig(region).Region); err != nil { // before the key pair (spawn#1654)
		return err
	}
	ec2Client := c.regionalEC2(region)

	purpose := keypairsweep.PurposeWorkstation
	if _, userARN, err := c.GetCallerIdentityInfo(ctx); err == nil {
		purpose = keyPairPurposeFor(userARN)
	}
	input := &ec2.ImportKeyPairInput{
		KeyName:           aws.String(keyName),
		PublicKeyMaterial: publicKey,
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeKeyPair,
				Tags:         c.managedResourceTags(ctx, region, map[string]string{"spawn:purpose": purpose}),
			},
		},
	}

	_, err := ec2Client.ImportKeyPair(ctx, input)
	if err != nil {
		if strings.Contains(err.Error(), "InvalidKeyPair.Duplicate") || strings.Contains(err.Error(), "already exists") {
			return nil // key pair already exists — treat as success
		}
		return fmt.Errorf("failed to import key pair: %w", err)
	}

	return nil
}

// keyPairPurposeFor is the spawn:purpose of a key pair the caller userARN
// imports: a session key for a --nested-spawn role session, else a
// workstation key. An unknown caller gets the workstation purpose, the one no
// sweep deletes.
func keyPairPurposeFor(userARN string) string {
	if _, nested := NestedSpawnRoleFromCallerARN(userARN); nested {
		return keypairsweep.PurposeSession
	}
	return keypairsweep.PurposeWorkstation
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > len(substr) &&
		(s[:len(substr)] == substr || s[len(s)-len(substr):] == substr ||
			findSubstring(s, substr)))
}

func findSubstring(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// isInstanceNotFound reports whether err is EC2's InvalidInstanceID.NotFound —
// which, right after a successful RunInstances, means EC2 hasn't yet propagated
// the new instance ID across its internal systems (eventual consistency), NOT
// that the instance is missing. See AWS query-api eventual-consistency docs.
func isInstanceNotFound(err error) bool {
	if err == nil {
		return false
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode() == "InvalidInstanceID.NotFound"
	}
	return strings.Contains(err.Error(), "InvalidInstanceID.NotFound")
}

// isVolumeNotFound reports whether err is EC2's InvalidVolume.NotFound. Unlike
// the instance case (which is usually a post-launch propagation race), a
// NotFound here almost always means the volume was genuinely deleted — but a
// batched DescribeVolumes fails the WHOLE call if any single id is gone, so
// callers use this to fall back to a per-id sweep rather than losing state for
// every volume in the batch.
func isVolumeNotFound(err error) bool {
	if err == nil {
		return false
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode() == "InvalidVolume.NotFound"
	}
	return strings.Contains(err.Error(), "InvalidVolume.NotFound")
}

// DescribeInstanceWithRetry fetches a single instance, retrying on the
// post-launch InvalidInstanceID.NotFound eventual-consistency window with capped
// backoff (1s, 2s, 4s, 8s, 8s… up to ~30s total). A genuinely missing instance
// keeps returning NotFound and surfaces after the retries; any other error is
// returned immediately. This is the fix for #78: a successful RunInstances
// followed by an immediate DescribeInstances can race EC2 propagation and return
// a 400 NotFound, which must not be treated as a fatal failure.
//
// Exported so callers holding their own *ec2.Client (e.g. the nested-launch /
// queue path that loads a separate AWS config) can reuse the same retry.
func DescribeInstanceWithRetry(ctx context.Context, ec2Client *ec2.Client, instanceID string) (*types.Instance, error) {
	input := &ec2.DescribeInstancesInput{InstanceIds: []string{instanceID}}

	backoff := time.Second
	const maxTotal = 30 * time.Second
	var waited time.Duration
	for {
		result, err := ec2Client.DescribeInstances(ctx, input)
		switch {
		case err != nil && isInstanceNotFound(err):
			// transient propagation race — fall through to retry
		case err != nil:
			return nil, fmt.Errorf("failed to describe instance: %w", err)
		case len(result.Reservations) == 0 || len(result.Reservations[0].Instances) == 0:
			// empty result is the same race as NotFound — retry it too
		default:
			inst := result.Reservations[0].Instances[0]
			return &inst, nil
		}

		if waited >= maxTotal {
			return nil, fmt.Errorf("instance %s not found after %s (eventual consistency window exceeded)", instanceID, maxTotal)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		waited += backoff
		if backoff < 8*time.Second {
			backoff *= 2
		}
	}
}

// describeInstance is the method-bound convenience wrapper.
func (c *Client) describeInstance(ctx context.Context, ec2Client *ec2.Client, instanceID string) (*types.Instance, error) {
	return DescribeInstanceWithRetry(ctx, ec2Client, instanceID)
}

// GetInstancePublicIP queries an instance and returns its public IP
func (c *Client) GetInstancePublicIP(ctx context.Context, region, instanceID string) (string, error) {
	ec2Client := c.regionalEC2(region)

	instance, err := c.describeInstance(ctx, ec2Client, instanceID)
	if err != nil {
		return "", err
	}
	return valueOrEmpty(instance.PublicIpAddress), nil
}

// GetInstanceTags returns an instance's current EC2 tags as a map (#551). It's
// the launch-time counterpart to ListInstances' per-instance tag extraction,
// for a caller that already knows the instance ID and region and just needs a
// fresh read of tags spored may have written after RunInstances returned (e.g.
// spawn:dns-status/spawn:dns-error, populated only once spored's own,
// independent DNS-registration attempt inside NewAgent has resolved).
func (c *Client) GetInstanceTags(ctx context.Context, region, instanceID string) (map[string]string, error) {
	ec2Client := c.regionalEC2(region)

	instance, err := c.describeInstance(ctx, ec2Client, instanceID)
	if err != nil {
		return nil, err
	}
	tags := make(map[string]string, len(instance.Tags))
	for _, tag := range instance.Tags {
		if tag.Key != nil && tag.Value != nil {
			tags[*tag.Key] = *tag.Value
		}
	}
	return tags, nil
}

// GetInstanceState returns the current state of an instance (e.g., "pending", "running", "stopping", "stopped", "terminated")
func (c *Client) GetInstanceState(ctx context.Context, region, instanceID string) (string, error) {
	ec2Client := c.regionalEC2(region)

	instance, err := c.describeInstance(ctx, ec2Client, instanceID)
	if err != nil {
		return "", err
	}
	if instance.State == nil || instance.State.Name == "" {
		return "", fmt.Errorf("instance state unavailable")
	}
	return string(instance.State.Name), nil
}

// WaitForRunning blocks until the instance reaches the "running" state or the
// timeout elapses, using the SDK's instance-running waiter (poll with backoff,
// returns as soon as it's running). Replaces fixed-duration sleeps.
func (c *Client) WaitForRunning(ctx context.Context, region, instanceID string, timeout time.Duration) error {
	ec2Client := c.regionalEC2(region)

	// Absorb the post-RunInstances eventual-consistency window first (#78): the
	// SDK's running-waiter does NOT retry an InvalidInstanceID.NotFound 400, so
	// a freshly-launched instance the API hasn't propagated yet would fail the
	// waiter immediately. describeInstance retries NotFound until the ID is
	// visible; then the waiter handles the pending→running transition.
	if _, err := c.describeInstance(ctx, ec2Client, instanceID); err != nil {
		return fmt.Errorf("waiting for instance %s to run: %w", instanceID, err)
	}

	waiter := ec2.NewInstanceRunningWaiter(ec2Client)
	if err := waiter.Wait(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{instanceID},
	}, timeout); err != nil {
		return fmt.Errorf("waiting for instance %s to run: %w", instanceID, err)
	}
	return nil
}

// WaitForStopped blocks until the instance reaches the "stopped" state or the
// timeout elapses, using the SDK's instance-stopped waiter. EC2 refuses
// StartInstances on a "stopping" instance (IncorrectInstanceState), so a
// caller that wants to start one has to wait for the stop to land first
// (spawn#57).
func (c *Client) WaitForStopped(ctx context.Context, region, instanceID string, timeout time.Duration) error {
	waiter := ec2.NewInstanceStoppedWaiter(c.regionalEC2(region))
	if err := waiter.Wait(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: []string{instanceID},
	}, timeout); err != nil {
		return fmt.Errorf("waiting for instance %s to stop: %w", instanceID, err)
	}
	return nil
}

// WaitForPublicIP blocks until the instance has a public IP or the timeout
// elapses, returning the address.
//
// Needed because the IP is often unpopulated the instant the state flips to
// "running", and a stop/start reassigns it — so "running" is not the signal a
// caller wanting to connect actually needs. GetInstancePublicIP below is a single
// describe and cannot wait.
//
// Mirrors WaitForPasswordData's shape (pkg/aws/windows_password.go), which is the
// canonical poll in this package: a deadline, the check, then a select on
// ctx.Done() and the interval — so a cancelled context ends the wait at once
// instead of being ignored for the full budget, which is what the hand-rolled
// loops this replaces did (#752).
func (c *Client) WaitForPublicIP(ctx context.Context, region, instanceID string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		ip, err := c.GetInstancePublicIP(ctx, region, instanceID)
		if err != nil {
			return "", err
		}
		if ip != "" {
			return ip, nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("instance %s had no public IP within %s "+
				"(launched into a subnet without auto-assign, or still attaching?)",
				instanceID, timeout)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// Terminate terminates an EC2 instance. A Spot instance's request is cancelled
// first: a persistent request (#922) left open launches a replacement the moment
// its instance is terminated. If a persistent request cannot be cancelled the
// instance is NOT terminated and the error says how to cancel it by hand — every
// CLI terminate path (terminate, cleanup, cohorts, launch rollback) comes through
// here, and a person is there to act on it.
func (c *Client) Terminate(ctx context.Context, region, instanceID string) error {
	ec2Client := c.regionalEC2(region)

	err := spotrequest.Terminate(ctx, ec2Client, region, instanceID, spotrequest.Strict, func(msg string) {
		fmt.Fprintf(os.Stderr, "⚠️  %s\n", msg)
	})
	if err != nil {
		return fmt.Errorf("failed to terminate instance: %w", err)
	}

	// A multi-interface EFA launch holds a spawn-allocated Elastic IP (#661),
	// which keeps billing once the instance is gone. Release it now; never fail
	// the terminate over it — the TTL reaper's orphan-EIP sweep is the backstop.
	released, rerr := releaseInstanceElasticIPs(ctx, ec2Client, instanceID)
	for _, alloc := range released {
		fmt.Fprintf(os.Stderr, "Released Elastic IP %s allocated for %s\n", alloc, instanceID)
	}
	if rerr != nil {
		fmt.Fprintf(os.Stderr, "⚠️  could not release the Elastic IP spawn allocated for %s: %v\n"+
			"   The TTL reaper releases it later; or: aws ec2 release-address --allocation-id <id> --region %s\n", instanceID, rerr, region)
	}

	return nil
}

// UpdateInstanceTags adds or updates tags on an EC2 instance
func (c *Client) UpdateInstanceTags(ctx context.Context, region, instanceID string, tags map[string]string) error {
	ec2Client := c.regionalEC2(region)

	// Convert map to EC2 tag format
	ec2Tags := make([]types.Tag, 0, len(tags))
	for key, value := range tags {
		ec2Tags = append(ec2Tags, types.Tag{
			Key:   aws.String(key),
			Value: aws.String(value),
		})
	}

	input := &ec2.CreateTagsInput{
		Resources: []string{instanceID},
		Tags:      ec2Tags,
	}

	_, err := ec2Client.CreateTags(ctx, input)
	if err != nil {
		return fmt.Errorf("failed to update tags: %w", err)
	}

	return nil
}

// DeleteInstanceTags removes the tags named by keys from an EC2 instance,
// whatever their values. Unlike UpdateInstanceTags with an empty value, the tags
// are gone afterwards, not present and blank.
func (c *Client) DeleteInstanceTags(ctx context.Context, region, instanceID string, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	tags := make([]types.Tag, 0, len(keys))
	for _, k := range keys {
		tags = append(tags, types.Tag{Key: aws.String(k)})
	}
	if _, err := c.regionalEC2(region).DeleteTags(ctx, &ec2.DeleteTagsInput{
		Resources: []string{instanceID},
		Tags:      tags,
	}); err != nil {
		return fmt.Errorf("failed to delete tags: %w", err)
	}
	return nil
}

// FindKeyPairByFingerprint searches for a key pair matching the given fingerprint
// Returns the key name if found, empty string if not found
func (c *Client) FindKeyPairByFingerprint(ctx context.Context, region, fingerprint string) (string, error) {
	ec2Client := c.regionalEC2(region)

	// List all key pairs
	input := &ec2.DescribeKeyPairsInput{}
	result, err := ec2Client.DescribeKeyPairs(ctx, input)
	if err != nil {
		return "", fmt.Errorf("failed to list key pairs: %w", err)
	}

	// Search for matching fingerprint
	for _, kp := range result.KeyPairs {
		if kp.KeyFingerprint != nil && *kp.KeyFingerprint == fingerprint {
			if kp.KeyName != nil {
				return *kp.KeyName, nil
			}
		}
	}

	return "", nil // Not found
}

// InstanceInfo contains metadata about a spawn-managed instance
type InstanceInfo struct {
	InstanceID       string
	Name             string
	InstanceType     string
	State            string
	Region           string
	AvailabilityZone string
	PublicIP         string
	PrivateIP        string
	LaunchTime       time.Time
	TTL              string
	IdleTimeout      string
	KeyName          string
	SpotInstance     bool
	// HibernationConfigured is EC2's HibernationOptions.Configured: whether the
	// instance can hibernate at all. A stop with Hibernate=true on one that is not
	// configured is a plain stop (#949).
	HibernationConfigured bool
	Tags                  map[string]string
	IAMRole               string // IAM instance profile/role name

	// StateTransitionReason is EC2's own explanation of how the instance reached
	// its current state — "User initiated", "Client.InstanceInitiatedShutdown",
	// a spot reclaim. Populated only for terminated/stopped instances, and it is
	// the answer to "why did it vanish?" that `spawn status` on a just-gone
	// instance used to be unable to give (#736).
	StateTransitionReason string

	// StateReason is EC2's StateReason message for a stopped/stopping/terminated
	// instance — "Client.UserInitiatedShutdown: User initiated shutdown",
	// "Client.InstanceInitiatedShutdown: ..." — the cause in words, where
	// StateTransitionReason carries the moment. `spawn status` on a stopped
	// instance shows both, from EC2 alone, without reaching the instance (#928).
	StateReason string

	// Job array fields
	JobArrayID    string
	JobArrayName  string
	JobArrayIndex string
	JobArraySize  string

	// Sweep fields
	SweepID    string
	SweepName  string
	SweepIndex string
	SweepSize  string
	Parameters map[string]string // Extracted from spawn:param:* tags
}

// validEC2InstanceStates are the instance-state-name values EC2 itself
// recognizes for DescribeInstances filtering. Kept as a literal list (rather
// than types.InstanceStateName("").Values()) so the validation error message
// can name them directly.
var validEC2InstanceStates = []string{"pending", "running", "shutting-down", "terminated", "stopping", "stopped"}

// validateStateFilter rejects any --state value that isn't a real EC2 state
// or the "all"/"any" alias. Without this, an unrecognized value (a typo, or
// literally "all") fell through to ListInstances as a literal
// instance-state-name filter value that no instance is ever in, producing a
// silent, well-formed empty result instead of an error (spawn#527).
func validateStateFilter(stateFilter string) error {
	switch stateFilter {
	case "", "all", "any":
		return nil
	}
	for _, s := range validEC2InstanceStates {
		if stateFilter == s {
			return nil
		}
	}
	return fmt.Errorf("invalid --state %q: valid values are %s, or all/any (no filter)",
		stateFilter, strings.Join(validEC2InstanceStates, ", "))
}

// ListInstances returns all spawn-managed instances, optionally filtered by region and state
func (c *Client) ListInstances(ctx context.Context, region string, stateFilter string) ([]InstanceInfo, error) {
	instances, _, err := c.ListInstancesInRegions(ctx, region, stateFilter)
	return instances, err
}

// ListInstancesInRegions is ListInstances that also returns the regions it
// searched, so a caller can make its own per-region calls over exactly the same
// set (`spawn list`'s orphaned Elastic IP warning, #1232) without a second
// DescribeRegions.
func (c *Client) ListInstancesInRegions(ctx context.Context, region string, stateFilter string) ([]InstanceInfo, []string, error) {
	if err := validateStateFilter(stateFilter); err != nil {
		return nil, nil, err
	}

	var allInstances []InstanceInfo

	// Determine which regions to search
	regions := []string{}
	if region != "" {
		regions = append(regions, region)
	} else {
		// Query all regions
		var err error
		regions, err = c.getAllRegions(ctx)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get regions: %w", err)
		}
	}

	// Search each region for spawn-managed instances
	for _, r := range regions {
		instances, err := c.listInstancesInRegion(ctx, r, stateFilter)
		if err != nil {
			// Log error but continue with other regions
			continue
		}
		allInstances = append(allInstances, instances...)
	}

	return allInstances, regions, nil
}

// instanceStateFilterValues is the instance-state-name filter ListInstances
// sends for stateFilter, or nil for no filter ("all"/"any": every state,
// including terminated). The default ("") is pending, running, stopping and
// stopped: it leaves out shutting-down and terminated, and about fifteen
// callers that act on an instance (terminate, extend, resume, the cohort
// adapters...) rely on that. `spawn list` widens its own default instead of
// this one (#1167).
func instanceStateFilterValues(stateFilter string) []string {
	switch stateFilter {
	case "all", "any":
		return nil
	case "":
		return []string{"pending", "running", "stopping", "stopped"}
	default:
		return []string{stateFilter}
	}
}

func (c *Client) listInstancesInRegion(ctx context.Context, region string, stateFilter string) ([]InstanceInfo, error) {
	ec2Client := c.regionalEC2(region)

	// Build filters
	filters := []types.Filter{
		{
			Name:   aws.String("tag:spawn:managed"),
			Values: []string{"true"},
		},
	}

	// Add state filter if specified. "all"/"any" means every state,
	// including terminated/shutting-down — a true superset of the default —
	// so it's expressed by omitting the instance-state-name filter entirely
	// rather than passing "all" through as a literal (and unmatchable) EC2
	// filter value (spawn#527).
	if values := instanceStateFilterValues(stateFilter); values != nil {
		filters = append(filters, types.Filter{
			Name:   aws.String("instance-state-name"),
			Values: values,
		})
	}

	input := &ec2.DescribeInstancesInput{
		Filters: filters,
	}

	var instances []InstanceInfo

	// Paginate through results
	paginator := ec2.NewDescribeInstancesPaginator(ec2Client, input)
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to describe instances in %s: %w", region, err)
		}

		for _, reservation := range page.Reservations {
			for _, instance := range reservation.Instances {
				// State and Placement are pointers AWS may leave nil; guard both.
				var state string
				if instance.State != nil {
					state = string(instance.State.Name)
				}
				var az string
				if instance.Placement != nil {
					az = valueOrEmpty(instance.Placement.AvailabilityZone)
				}
				info := InstanceInfo{
					InstanceID:       valueOrEmpty(instance.InstanceId),
					InstanceType:     string(instance.InstanceType),
					State:            state,
					Region:           region,
					AvailabilityZone: az,
					PublicIP:         valueOrEmpty(instance.PublicIpAddress),
					PrivateIP:        valueOrEmpty(instance.PrivateIpAddress),
					KeyName:          valueOrEmpty(instance.KeyName),
					SpotInstance:     instance.InstanceLifecycle == types.InstanceLifecycleTypeSpot,
					HibernationConfigured: instance.HibernationOptions != nil &&
						aws.ToBool(instance.HibernationOptions.Configured),
					Tags:       make(map[string]string),
					Parameters: make(map[string]string),
					// EC2 populates this for terminated/stopped instances only;
					// it is empty for a running one (#736).
					StateTransitionReason: valueOrEmpty(instance.StateTransitionReason),
				}
				if instance.StateReason != nil {
					info.StateReason = valueOrEmpty(instance.StateReason.Message)
				}

				if instance.LaunchTime != nil {
					info.LaunchTime = *instance.LaunchTime
				}

				// Extract IAM instance profile
				if instance.IamInstanceProfile != nil && instance.IamInstanceProfile.Arn != nil {
					// Extract role name from ARN (format: arn:aws:iam::account:instance-profile/RoleName)
					arn := *instance.IamInstanceProfile.Arn
					parts := strings.Split(arn, "/")
					if len(parts) > 0 {
						info.IAMRole = parts[len(parts)-1]
					}
				}

				// Extract tags
				for _, tag := range instance.Tags {
					if tag.Key != nil && tag.Value != nil {
						key := *tag.Key
						value := *tag.Value

						switch key {
						case "Name":
							info.Name = value
						case "spawn:ttl":
							info.TTL = value
						case "spawn:idle-timeout":
							info.IdleTimeout = value
						case "spawn:job-array-id":
							info.JobArrayID = value
						case "spawn:job-array-name":
							info.JobArrayName = value
						case "spawn:job-array-index":
							info.JobArrayIndex = value
						case "spawn:job-array-size":
							info.JobArraySize = value
						case "spawn:sweep-id":
							info.SweepID = value
						case "spawn:sweep-name":
							info.SweepName = value
						case "spawn:sweep-index":
							info.SweepIndex = value
						case "spawn:sweep-size":
							info.SweepSize = value
						default:
							// Check for parameter tags
							if strings.HasPrefix(key, "spawn:param:") {
								paramName := strings.TrimPrefix(key, "spawn:param:")
								info.Parameters[paramName] = value
							} else {
								info.Tags[key] = value
							}
						}
					}
				}

				instances = append(instances, info)
			}
		}
	}

	return instances, nil
}

func (c *Client) getAllRegions(ctx context.Context) ([]string, error) {
	// Use us-east-1 as the base region for the DescribeRegions call
	ec2Client := c.regionalEC2("us-east-1")

	result, err := ec2Client.DescribeRegions(ctx, &ec2.DescribeRegionsInput{
		AllRegions: aws.Bool(false), // Only enabled regions
	})
	if err != nil {
		return nil, fmt.Errorf("failed to describe regions: %w", err)
	}

	var regions []string
	for _, region := range result.Regions {
		if region.RegionName != nil {
			regions = append(regions, *region.RegionName)
		}
	}

	return regions, nil
}

// StopInstance stops an EC2 instance
func (c *Client) StopInstance(ctx context.Context, region, instanceID string, hibernate bool) error {
	ec2Client := c.regionalEC2(region)

	input := &ec2.StopInstancesInput{
		InstanceIds: []string{instanceID},
		Hibernate:   aws.Bool(hibernate),
	}

	_, err := ec2Client.StopInstances(ctx, input)
	if err != nil {
		return fmt.Errorf("failed to stop instance: %w", err)
	}

	return nil
}

// StartInstance starts a stopped EC2 instance
func (c *Client) StartInstance(ctx context.Context, region, instanceID string) error {
	ec2Client := c.regionalEC2(region)

	input := &ec2.StartInstancesInput{
		InstanceIds: []string{instanceID},
	}

	_, err := ec2Client.StartInstances(ctx, input)
	if err != nil {
		return fmt.Errorf("failed to start instance: %w", err)
	}

	return nil
}

// GetAccountID returns the AWS account ID of the current credentials, falling
// back to EC2 instance metadata (IMDS) if STS is unreachable.
func (c *Client) GetAccountID(ctx context.Context) (string, error) {
	id, _, err := c.accountID(ctx)
	return id, err
}

// accountID is GetAccountID, and whether STS gave it: the IMDS fallback is
// the host's account, which need not be the credentials' (#1702 review).
func (c *Client) accountID(ctx context.Context) (id string, fromSTS bool, err error) {
	stsClient := sts.NewFromConfig(c.cfg)
	identity, err := stsClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err == nil && identity.Account != nil {
		c.recordCallerUserID(identity.UserId)
		return *identity.Account, true, nil
	}
	// STS failed or returned no account — try IMDS (e.g. STS VPC endpoint with
	// private DNS that this subnet can't route to, see #33).
	if doc, derr := imdsIdentity(ctx); derr == nil && doc.AccountID != "" {
		return doc.AccountID, false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("failed to get caller identity: %w", err)
	}
	return "", false, fmt.Errorf("account ID not returned by STS")
}

// GetCallerIdentityInfo returns account ID and user ARN for per-user isolation.
// If STS is unreachable (e.g. an STS VPC endpoint with private DNS that this
// subnet can't route to, #33), it falls back to EC2 instance metadata: IMDS
// yields the account ID and a synthesized assumed-role ARN derived from the
// instance profile — enough for the isolation tagging that consumes this.
func (c *Client) GetCallerIdentityInfo(ctx context.Context) (accountID string, userARN string, err error) {
	stsClient := sts.NewFromConfig(c.cfg)
	identity, err := stsClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err == nil && identity.Account != nil && identity.Arn != nil {
		c.recordCallerUserID(identity.UserId)
		return *identity.Account, *identity.Arn, nil
	}
	stsErr := err

	// Fall back to IMDS.
	doc, derr := imdsIdentity(ctx)
	if derr != nil || doc.AccountID == "" {
		if stsErr != nil {
			return "", "", fmt.Errorf("failed to get caller identity (STS and IMDS both unavailable): %w", stsErr)
		}
		return "", "", fmt.Errorf("caller identity incomplete from STS and IMDS")
	}
	// IMDS gives the account ID but not a user ARN; synthesize a best-effort
	// identity ARN so downstream tagging has a stable value.
	arn := fmt.Sprintf("arn:aws:sts::%s:assumed-role/ec2-instance/%s", doc.AccountID, doc.InstanceID)
	return doc.AccountID, arn, nil
}

// imdsIdentity fetches the EC2 instance identity document via IMDS (IMDSv2),
// which provides the account ID and region without needing STS reachability.
// A short client timeout keeps the fallback fast when not on EC2.
var imdsIdentity = func(ctx context.Context) (imds.InstanceIdentityDocument, error) {
	client := imds.New(imds.Options{})
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := client.GetInstanceIdentityDocument(ctx, &imds.GetInstanceIdentityDocumentInput{})
	if err != nil {
		return imds.InstanceIdentityDocument{}, err
	}
	return out.InstanceIdentityDocument, nil
}

// GetAccountName returns the AWS account's friendly name (set via
// `aws account put-account-name`), or "" if it isn't set or can't be read.
// Reading a member account's name needs org-management / delegated-admin creds;
// the calling account can read its own. This is best-effort — any error (no
// permission, API unavailable) returns "" so the caller falls back to base36.
func (c *Client) GetAccountName(ctx context.Context) string {
	out, err := account.NewFromConfig(c.cfg).GetAccountInformation(ctx, &account.GetAccountInformationInput{})
	if err != nil || out == nil {
		return ""
	}
	return aws.ToString(out.AccountName)
}

// GetConfig returns the AWS config
func (c *Client) GetConfig(ctx context.Context) (aws.Config, error) {
	return c.cfg, nil
}
