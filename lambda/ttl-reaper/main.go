// Command ttl-reaper is a scheduled, out-of-band backstop that terminates
// spawn-managed EC2 instances whose lifetime has expired.
//
// Why this exists (#70): instance lifetime is normally enforced from *inside*
// the instance by the spored daemon's monitor loop. #65 showed that when that
// loop silently dies, TTL/idle/on-complete/pre-stop all stop — and instances
// run forever. This reaper enforces the same deadline from the outside, so a
// spore can never outlive its deadline regardless of spored's health. It is a
// BACKSTOP, not a replacement: spored remains the primary, graceful enforcer.
//
// It terminates an instance when EITHER:
//   - now > spawn:ttl-deadline (the authoritative launch-anchored deadline) —
//     or, with no usable deadline tag, now > spawn:launch-time + spawn:ttl,
//     the deadline spored enforces in that case (#990), OR
//   - now - spawn:launch-time > REAPER_MAX_AGE (a hard ceiling that fires even
//     for --no-timeout / missing / far-future deadlines — defense against
//     escape hatches and tag tampering).
//
// A RUNNING instance whose spawn:last-heartbeat is fresh gets REAPER_TTL_GRACE
// (default 10m) past its TTL deadline, so spored can end it itself and flush
// the task record first (#1186); see leaveToSpored. A task instance the reaper
// does terminate has its flush hook run over SSM first (tryTaskFlush).
//
// It scans running AND stopped instances: an idle-stopped instance runs no
// daemon, so its TTL can never fire locally (#71) — the reaper is the only
// thing that will ever reap it.
//
// Safety: REAPER_DRY_RUN=true logs "WOULD reap" without terminating. Every reap
// (real or dry-run) is posted to REAPER_NOTIFY_URL so reaps are never silent.
//
// Graceful tier (#187, opt-in via REAPER_GRACEFUL=true): before the hard
// terminate, the reaper can try to flush a running instance's --pre-stop hook
// via SSM RunCommand (run as spawn:local-username, per #63), bounded by
// REAPER_GRACEFUL_MAX_WAIT. This matters only when spored itself failed to run
// pre-stop (dead/wedged) — when spored is healthy it already flushed. The
// attempt is strictly best-effort and never blocks or prevents the terminate, so
// the hard-deadline guarantee (#72) is preserved.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/fsx"
	fsxtypes "github.com/aws/aws-sdk-go-v2/service/fsx/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	r53types "github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/spore-host/calque/pkg/calquefootprint"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/lifecycle"
	spawnaws "github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/dns"
	"github.com/spore-host/spawn/pkg/elasticip"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/reaperconfig"
	"github.com/spore-host/spawn/pkg/scheduler"
	"github.com/spore-host/spawn/pkg/schedulesweep"
	"github.com/spore-host/spawn/pkg/security"
	"github.com/spore-host/spawn/pkg/spotrequest"
	"github.com/spore-host/spawn/pkg/tagprefix"
	"github.com/spore-host/spawn/pkg/taskproto"
	"github.com/spore-host/spawn/pkg/teardown"
	ttlpkg "github.com/spore-host/spawn/pkg/ttl"
	"github.com/spore-host/spore-host/lambda/accountlifecycle"
)

// defaultRegions is the set scanned when REAPER_REGIONS is unset. Defined in
// pkg/reaperconfig so the CLI's coverage check reads the same set (#1157).
// Override via REAPER_REGIONS for more/fewer.
var defaultRegions = reaperconfig.DefaultRegions()

const defaultMaxAge = 7 * 24 * time.Hour

// account is one spore-launching AWS account the reaper scans. label is for
// logging; ec2For/ssmFor return a regional EC2/SSM client using that account's
// creds (the Lambda's own creds for the local account, or assumed cross-account
// creds). ssmFor is used by the graceful pre-stop tier (#187).
type account struct {
	label     string
	accountID string // 12-digit AWS account ID (for the {base36}.domain subdomain)
	ec2For    func(region string) ec2API
	ssmFor    func(region string) ssmAPI
	fsxFor    func(region string) fsxAPI
	// netFor is the wider EC2 slice the security-group/placement-group sweep
	// needs (spawn#685). Separate from ec2For so the instance scan's narrow
	// two-method interface — and every test fake implementing it — is untouched.
	netFor func(region string) netResourceAPI
	// spotFor is the EC2 slice the orphaned-Spot-request sweep needs (#950),
	// separate for the same reason as netFor.
	spotFor func(region string) spotRequestAPI
	// iamFor is the account's IAM client for the per-task role sweep (#1300).
	// IAM is global, so it takes no region. nil skips the sweep.
	iamFor func() iamAPI
	// regionsFor lists the account's enabled regions for that sweep's in-use
	// check. nil skips the sweep (fail closed).
	regionsFor func() regionsAPI
	// s3For is the S3 slice the empty-bucket sweep needs (#1301).
	s3For func(region string) s3API
	// sqsFor and specsFor are the abandoned-pool sweep's SQS and S3 slices
	// (#1351). nil sqsFor skips the sweep; nil specsFor skips its spec half.
	sqsFor   func(region string) sqsAPI
	specsFor func(region string) poolSpecsAPI
	// configsFor is the launch config object sweep's S3 slice (#1359). nil
	// skips the sweep.
	configsFor func(region string) launchConfigS3API
	// The account-idle sweep (spawn#1654, accountidle.go): lease is the
	// account's lifecycle tables, through this account's credentials (nil
	// skips the sweep: lease unavailable); footprintFor plans spawn's
	// teardown here with `spawn footprint`'s own scan, the listings it could
	// not complete (spawn#1684), and a deleter that cannot delete; calqueFor
	// inventories calque's footprint.
	//
	// reaperFor and calqueReaperFor are the deleters that do delete
	// (spawn#1657, accountidle_reap.go): spawn's (pkg/teardown.NewAccountIdle) and
	// calque's (calquefootprint.NewAccountDeleter). The sweep builds them
	// only in reap mode; nil leaves that tool unreaped.
	lease           *lifecycle.Client
	footprintFor    func(ctx context.Context, regions []string, refs instancerole.References, now time.Time) idleFootprint
	calqueFor       func(ctx context.Context, now time.Time) (*calquefootprint.Footprint, error)
	reaperFor       func(refs instancerole.References, now time.Time) footprint.Deleter
	calqueReaperFor func(ctx context.Context, now time.Time) (footprint.Deleter, error)
}

// ec2API / fsxAPI are the slices of the EC2 and FSx clients the reaper uses.
//
// Interfaces rather than *ec2.Client/*fsx.Client so the FAILURE paths can be driven
// in tests (#469). That is the whole point of this seam: the reaper's per-account
// error classification, and the sentinel log lines the CloudWatch alarms match, only
// ever run when an AWS call fails. Mutation testing showed why it is not optional —
// with concrete clients here, deleting the reportOutcomes call entirely, or dropping
// the per-region outcome.record, left every test passing. A change whose entire
// purpose is "notice when the reaper is broken" must not itself be undetectable when
// broken.
//
// The SDK's own paginators take narrower interfaces (DescribeInstancesAPIClient
// etc.), so *ec2.Client and *fsx.Client satisfy these unchanged.
type ec2API interface {
	DescribeInstances(ctx context.Context, in *ec2.DescribeInstancesInput, optFns ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error)
	TerminateInstances(ctx context.Context, in *ec2.TerminateInstancesInput, optFns ...func(*ec2.Options)) (*ec2.TerminateInstancesOutput, error)
	// CancelSpotInstanceRequests: a persistent Spot request (#922) launches a
	// replacement when its instance is terminated, so terminate cancels it first.
	CancelSpotInstanceRequests(ctx context.Context, in *ec2.CancelSpotInstanceRequestsInput, optFns ...func(*ec2.Options)) (*ec2.CancelSpotInstanceRequestsOutput, error)
}

// ssmAPI is the slice of the SSM client the graceful pre-stop and task flush
// paths use. An interface so the task flush (#1186) can be driven in tests.
type ssmAPI interface {
	SendCommand(ctx context.Context, in *ssm.SendCommandInput, optFns ...func(*ssm.Options)) (*ssm.SendCommandOutput, error)
	GetCommandInvocation(ctx context.Context, in *ssm.GetCommandInvocationInput, optFns ...func(*ssm.Options)) (*ssm.GetCommandInvocationOutput, error)
}

type fsxAPI interface {
	DescribeFileSystems(ctx context.Context, in *fsx.DescribeFileSystemsInput, optFns ...func(*fsx.Options)) (*fsx.DescribeFileSystemsOutput, error)
	DeleteFileSystem(ctx context.Context, in *fsx.DeleteFileSystemInput, optFns ...func(*fsx.Options)) (*fsx.DeleteFileSystemOutput, error)
}

// reaper holds resolved configuration. Spores can be launched into ANY account a
// user points spawn at (the account is decided by the caller's credentials), so
// the reaper scans a configured set of accounts × regions — not just one.
type reaper struct {
	accounts     []account
	regions      []string
	maxAge       time.Duration
	dryRun       bool
	notifyURL    string
	graceful     bool          // REAPER_GRACEFUL=true: attempt a pre-stop flush via SSM before terminate (#187)
	gracefulWait time.Duration // hard cap on the per-instance graceful flush (REAPER_GRACEFUL_MAX_WAIT)

	// ttlGrace (REAPER_TTL_GRACE, #1186): how long past its TTL deadline a
	// RUNNING instance with a fresh spawn:last-heartbeat is left for spored,
	// which enforces the deadline itself and flushes the task record on the way
	// out. Zero reaps at the deadline. A stale or missing heartbeat always reaps
	// at the deadline: then the reaper is the only enforcer.
	ttlGrace time.Duration

	// eventInUseWait is the pause between release attempts on the instance
	// event path when EC2 still reports the address in use (#1287). Zero means
	// defaultEventInUseWait; tests set it negative to retry without sleeping.
	eventInUseWait time.Duration

	// taskFlushPoll is the GetCommandInvocation poll interval for the task
	// flush. Zero means 5 s; tests set it small.
	taskFlushPoll time.Duration

	// Network-resource reclamation (#685), staged independently of dryRun.
	//
	// It has to be: production runs with DryRun=false, so letting this inherit the
	// global switch would arm a brand-new destructive sweep the moment the Lambda
	// was updated, and the only way to preview it would be to turn OFF the live
	// instance reaper — trading an untested delete for a disarmed TTL backstop.
	// Same reasoning as DnsExpire, for the same reason: an existing flag must not
	// become destructive on upgrade for a class of resource it has never touched.
	//
	// One of netResourcesOff / netResourcesReport / netResourcesReap. dryRun still
	// wins: a dry run never deletes, whatever this says.
	netResources string

	// Orphaned persistent Spot requests (#950): one of spotRequestsOff /
	// spotRequestsReport / spotRequestsReap, staged like netResources and for
	// the same reason. dryRun still wins.
	spotRequests string

	// Orphaned launch Elastic IPs (#661, #1232): one of elasticIPsOff /
	// elasticIPsReport / elasticIPsReap, from REAPER_ELASTIC_IPS. Independent of
	// netResources, so the release can be armed without arming the group
	// deletes. dryRun still wins.
	elasticIPs string

	// Empty spawn-staging-* / spawn-results-* buckets (#1301): one of
	// emptyBucketsOff / emptyBucketsReport / emptyBucketsReap, from
	// REAPER_EMPTY_BUCKETS. dryRun still wins.
	emptyBuckets string

	// Per-task spawn-instance-* IAM roles (#1300): one of instanceRolesOff /
	// instanceRolesReport / instanceRolesReap, from REAPER_INSTANCE_ROLES.
	// Unset is report: new deletion behaviour starts report-only. dryRun wins.
	instanceRoles string

	// roleRefs are the deferred launchers whose profiles the role sweep must
	// keep (#1378): the schedules, read with the base credentials. Empty makes
	// instancerole.CollectReferences fail, so the sweep deletes nothing.
	roleRefs []instancerole.ReferenceSource

	// Abandoned pool queues and their staged specs (#1351): one of
	// poolQueuesOff / poolQueuesReport / poolQueuesReap, from
	// REAPER_POOL_QUEUES. Unset is report. dryRun wins.
	poolQueues string

	// Unreferenced launch config objects (#1359): one of launchConfigsOff /
	// launchConfigsReport / launchConfigsReap, from REAPER_LAUNCH_CONFIGS.
	// Unset is report. dryRun wins.
	launchConfigs string

	// Orphaned schedule params (#1398): one of scheduleParamsOff /
	// scheduleParamsReport / scheduleParamsReap, from REAPER_SCHEDULE_PARAMS.
	// Unset is report. dryRun wins. schedParams and schedParamsAccount are
	// the reaper's own (infra account) credentials, where the schedules are.
	scheduleParams     string
	schedParams        *schedulesweep.Clients
	schedParamsAccount func(context.Context) (string, error)

	// The account-idle sweep (spawn#1654): one of accountIdleOff /
	// accountIdleReport / accountIdleReap, from REAPER_ACCOUNT_IDLE, default
	// report; reap deletes spawn's footprint (spawn#1657). calqueIdle is
	// accountIdleReport or accountIdleReap, from REAPER_CALQUE_IDLE, default
	// report; reap deletes calque's (calque#229). dryRun wins over both.
	// accountIdleGrace is REAPER_ACCOUNT_IDLE_GRACE (24h). infraTables reads
	// the sweeps, pipelines and schedules tables on the reaper's own
	// credentials.
	accountIdle      string
	calqueIdle       string
	accountIdleGrace time.Duration
	// reapUnconfirmed are the warnings for a reap run as report because
	// nothing confirms it (reapSwitch.confirmed), logged at start and with
	// every account's account-idle lines.
	reapUnconfirmed []string
	infraTables     infraTablesAPI

	// The self-hosted reaper's removal of itself (spawn#1655,
	// selfremoval.go): one of selfRemovalOff / selfRemovalReport /
	// selfRemovalReap, from REAPER_SELF_REMOVAL, default report; a reap
	// only when REAPER_SELF_REMOVAL_REAP_CONFIRMED confirms it (spawn#1761),
	// and it acts only while spawn's account-idle sweep reaps too
	// (selfRemovalMode): the account-idle reap (spawn#1657) does not arm the
	// self-removal, which has a switch of its own. self is set only for
	// the reaper `spawn reaper deploy` made; nil means this reaper never
	// removes itself.
	selfRemoval string
	self        *selfHosted

	// DNS teardown (#247): the Route53 zone the reaper cleans up after a reap.
	// The zone lives in the reaper's OWN (infra) account — not the per-instance
	// cross-account role — so route53Client uses the base credentials. dnsDomain
	// is the zone's domain (e.g. "spore.host"); both empty disables DNS teardown.
	//
	// route53API rather than *route53.Client so the DELETION path can be driven end
	// to end in tests (#466). A pure decision function proves what the reaper decides;
	// only a fake at this seam proves what it actually sends to Route53, and for a
	// record whose loss never self-heals that distinction is worth the interface.
	route53Client route53API
	dnsZoneID     string
	dnsDomain     string

	// dnsZones is every zone the reaper's DNS work covers, the primary
	// (dnsZoneID/dnsDomain) first, then REAPER_DNS_EXTRA_ZONE_IDS (#1065). Teardown
	// deletes a record in the zone its instance registered in (candidate.dnsDomain);
	// the sweep, the unmanaged-subdomain report and lease expiry walk each zone.
	// Before #1065 there was only the primary, so a spore registered in a custom
	// zone (#891) had no backstop: a record its spored never deleted stayed.
	dnsZones []dnsZone

	// DNS reconciliation sweep (#438, opt-in via REAPER_DNS_SWEEP=true). The
	// #247 teardown only deletes a record when the reaper still SEES the instance
	// via DescribeInstances. A record whose instance died abruptly (hard crash,
	// out-of-band terminate, fast spot reclaim) and has since aged out of the EC2
	// API is orphaned — nothing keys off it, so it resolves forever to a dead (or
	// later reassigned) IP. The sweep reconciles the zone against live instance IPs
	// and deletes A-records with no live owner. Requires a configured zone.
	sweepDNS bool

	// DNS expiry for unmanaged subdomains (#466, opt-in via REAPER_DNS_EXPIRE).
	// The sweep above only ever looks at accounts in REAPER_ROLE_ARNS; records
	// under an account NOT in that list are invisible to it, and the #458 report
	// deliberately refuses to delete them because it cannot prove emptiness without
	// credentials. The portal's account-prober can, and writes the verdict to the
	// registry — so `registry` reads it and expireDNS decides whether to act on it.
	//
	// Both must be set for a deletion to happen, and expireDNS is separate from
	// sweepDNS on purpose: sweepDNS is already enabled in production, so folding
	// this into it would make an existing flag silently destructive on upgrade for
	// a class of records it has never touched. See expiry.go.
	registry  registryAPI
	expireDNS bool

	// DNS lease expiry (opt-in via REAPER_DNS_LEASE_EXPIRE; see lease_expiry.go).
	// Separate from expireDNS for the same reason expireDNS is separate from
	// sweepDNS: an existing flag must never become destructive for a new class of
	// record on upgrade. Needs the sweep on, like expireDNS.
	expireLeases bool
}

// dnsZone is one hosted zone the reaper's DNS work covers.
type dnsZone struct {
	domain string // e.g. "spore.host", no trailing dot
	zoneID string // e.g. "Z0341053304H0DQXF6U4X"
}

// inZone returns a copy of the reaper scoped to z: the zone-walking paths all
// read r.dnsZoneID / r.dnsDomain, so running one per zone needs only this.
func (r *reaper) inZone(z dnsZone) *reaper {
	c := *r
	c.dnsZoneID, c.dnsDomain = z.zoneID, z.domain
	return &c
}

// configureDNSZones sets dnsZones: the primary, then each zone named in
// extraIDs (REAPER_DNS_EXTRA_ZONE_IDS) that resolves (#1065). A zone that does
// not is logged as not covered, and the rest still apply.
func (r *reaper) configureDNSZones(ctx context.Context, g route53ZoneAPI, extraIDs string) {
	primary := dnsZone{domain: r.dnsDomain, zoneID: r.dnsZoneID}
	r.dnsZones = []dnsZone{primary}
	extra, errs := resolveExtraZones(ctx, g, extraIDs, primary)
	for _, e := range errs {
		log.Printf("DNS: extra zone NOT covered: %v", e)
	}
	r.dnsZones = append(r.dnsZones, extra...)
	names := make([]string, len(r.dnsZones))
	for i, z := range r.dnsZones {
		names[i] = z.domain
	}
	log.Printf("DNS zones covered: %s", strings.Join(names, ", "))
}

// sweepAccountDNSEveryZone runs the per-account record sweep in every covered
// zone (#1065): an account's spores may have registered in any of them.
func (r *reaper) sweepAccountDNSEveryZone(ctx context.Context, acct account, sum *Summary) {
	for _, z := range r.zones() {
		r.inZone(z).sweepAccountDNS(ctx, acct, sum)
	}
}

// reportEveryZone runs the zone-wide walks — the unmanaged-subdomain report and
// lease expiry — once per covered zone (#1065).
func (r *reaper) reportEveryZone(ctx context.Context, sum *Summary, now time.Time) {
	for _, z := range r.zones() {
		zr := r.inZone(z)
		zr.reportUnmanagedSubdomains(ctx, sum, now)
		zr.reportLeases(ctx, sum, now)
	}
}

// zones is every covered zone: dnsZones, or just the primary when dnsZones was
// never populated (a reaper built from dnsZoneID/dnsDomain alone).
func (r *reaper) zones() []dnsZone {
	if len(r.dnsZones) > 0 {
		return r.dnsZones
	}
	if r.dnsZoneID != "" && r.dnsDomain != "" {
		return []dnsZone{{domain: r.dnsDomain, zoneID: r.dnsZoneID}}
	}
	return nil
}

// zoneFor returns the covered zone a record under domain lives in; "" means the
// primary. ok is false when the domain is not one this reaper covers.
func (r *reaper) zoneFor(domain string) (dnsZone, bool) {
	if domain == "" {
		domain = r.dnsDomain
	}
	for _, z := range r.zones() {
		if strings.EqualFold(z.domain, domain) {
			return z, true
		}
	}
	return dnsZone{}, false
}

// route53ZoneAPI is the one call used to learn an extra zone's domain from its
// ID at startup. Separate from route53API so the many fakes of that need not grow.
type route53ZoneAPI interface {
	GetHostedZone(ctx context.Context, in *route53.GetHostedZoneInput, optFns ...func(*route53.Options)) (*route53.GetHostedZoneOutput, error)
}

// resolveExtraZones turns REAPER_DNS_EXTRA_ZONE_IDS into zones, asking Route53
// for each zone's name. Only IDs are configured — the template needs them for the
// IAM grant, and a separately configured domain list could disagree with it — so
// the domain is read from the zone itself. A zone that cannot be read, is private,
// or duplicates the primary is skipped and named in the returned errors; the
// others still apply.
func resolveExtraZones(ctx context.Context, g route53ZoneAPI, raw string, primary dnsZone) ([]dnsZone, []error) {
	var zones []dnsZone
	var errs []error
	seen := map[string]bool{strings.ToLower(primary.domain): true, primary.zoneID: true}
	for _, id := range strings.Split(raw, ",") {
		id = strings.TrimPrefix(strings.TrimSpace(id), "/hostedzone/")
		if id == "" {
			continue
		}
		out, err := g.GetHostedZone(ctx, &route53.GetHostedZoneInput{Id: aws.String(id)})
		if err != nil {
			errs = append(errs, fmt.Errorf("zone %s: %w", id, err))
			continue
		}
		if out.HostedZone == nil || out.HostedZone.Name == nil {
			errs = append(errs, fmt.Errorf("zone %s: no name returned", id))
			continue
		}
		if out.HostedZone.Config != nil && out.HostedZone.Config.PrivateZone {
			errs = append(errs, fmt.Errorf("zone %s is private; spores register in public zones", id))
			continue
		}
		domain := strings.ToLower(strings.TrimSuffix(aws.ToString(out.HostedZone.Name), "."))
		if seen[domain] || seen[id] {
			errs = append(errs, fmt.Errorf("zone %s (%s) is already covered", id, domain))
			continue
		}
		seen[domain], seen[id] = true, true
		zones = append(zones, dnsZone{domain: domain, zoneID: id})
	}
	return zones, errs
}

// route53API is the slice of *route53.Client the reaper uses: it lists record sets
// and changes them, and nothing else.
type route53API interface {
	ListResourceRecordSets(ctx context.Context, in *route53.ListResourceRecordSetsInput, optFns ...func(*route53.Options)) (*route53.ListResourceRecordSetsOutput, error)
	ChangeResourceRecordSets(ctx context.Context, in *route53.ChangeResourceRecordSetsInput, optFns ...func(*route53.Options)) (*route53.ChangeResourceRecordSetsOutput, error)
}

// registryAPI is the slice of accountlifecycle.Registry the reaper uses — read-only,
// and an interface so the expiry decision can be driven through a fake in tests. The
// reaper never writes lifecycle state; the prober owns that.
type registryAPI interface {
	ListAccounts(ctx context.Context) ([]accountlifecycle.Account, error)
}

// defaultGracefulWait caps how long the reaper waits for a single instance's
// pre-stop flush. The reaper is a backstop, not a babysitter — keep it short.
const defaultGracefulWait = 2 * time.Minute

// ephemeralOrphanGrace is how long an ephemeral FSx may exist with NO instance
// referencing it (neither spawn:fsx-id nor spawn:fsx-pending) before the reaper
// treats it as orphaned and reclaims it (#210). An ephemeral FSx is created
// BEFORE its instance launches; if the launch fails (e.g. InsufficientInstance
// Capacity, the case lagotto retries on) no instance ever owns it, so the
// refcount→0 reclamation keyed on instance termination never fires and the
// filesystem orphans as a billable 1.2 TiB resource. This grace covers that hole
// while comfortably clearing the normal create→launch→tag window (RunInstances is
// seconds; spored stamps spawn:fsx-pending immediately). Kept well under the FSx
// AVAILABLE time (~10 min) so a healthy filesystem is always referenced before
// the grace elapses.
const ephemeralOrphanGrace = 30 * time.Minute

var r *reaper

func init() {
	tagprefix.Init() // respect SPORED_TAG_PREFIX, matching how spawn writes tags
}

// configure builds the reaper from the Lambda's environment and credentials.
//
// It runs from main, not init. As an init it ran in every TEST binary too, and
// resolveAccounts called STS GetCallerIdentity with whatever credentials were
// ambient — so each `go test` of this module made a real AWS call from a
// developer's laptop before a single test ran (#968). Tests build their own
// reaper and never needed this one.
func configure() {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		log.Fatalf("load AWS config: %v", err)
	}

	schedParamsClients := schedulesweep.NewClients(cfg)
	accountIdle, spawnUnconfirmed := accountIdleModeFromEnv()
	calqueIdle, calqueUnconfirmed := calqueIdleModeFromEnv()
	selfRemoval, selfUnconfirmed := selfRemovalModeFromEnv()
	r = &reaper{
		accounts:     resolveAccounts(ctx, cfg),
		regions:      parseRegions(os.Getenv("REAPER_REGIONS")),
		maxAge:       parseMaxAge(os.Getenv("REAPER_MAX_AGE")),
		dryRun:       strings.EqualFold(os.Getenv("REAPER_DRY_RUN"), "true"),
		notifyURL:    strings.TrimRight(os.Getenv("REAPER_NOTIFY_URL"), "/"),
		graceful:     strings.EqualFold(os.Getenv("REAPER_GRACEFUL"), "true"),
		gracefulWait: parseGracefulWait(os.Getenv("REAPER_GRACEFUL_MAX_WAIT")),
		ttlGrace:     parseTTLGrace(os.Getenv("REAPER_TTL_GRACE")),
		dnsZoneID:    strings.TrimSpace(os.Getenv("REAPER_DNS_ZONE_ID")),
		dnsDomain:    strings.TrimSpace(os.Getenv("REAPER_DNS_DOMAIN")),
		sweepDNS:     strings.EqualFold(os.Getenv("REAPER_DNS_SWEEP"), "true"),
		expireDNS:    strings.EqualFold(os.Getenv("REAPER_DNS_EXPIRE"), "true"),
		expireLeases: strings.EqualFold(os.Getenv("REAPER_DNS_LEASE_EXPIRE"), "true"),
		spotRequests: parseSpotRequests(os.Getenv("REAPER_SPOT_REQUESTS")),
		// #1300: the per-task IAM role sweep.
		instanceRoles: parseInstanceRoles(os.Getenv("REAPER_INSTANCE_ROLES")),
		// #1378: schedules live in this (the infra) account; base creds.
		roleRefs: []instancerole.ReferenceSource{instancerole.NewScheduleSource(cfg)},
		// #1351: abandoned pool queues and their staged specs.
		poolQueues: parsePoolQueues(os.Getenv("REAPER_POOL_QUEUES")),
		// #1359: launch config objects no instance references.
		launchConfigs: parseLaunchConfigs(os.Getenv("REAPER_LAUNCH_CONFIGS")),
		emptyBuckets:  parseEmptyBuckets(os.Getenv("REAPER_EMPTY_BUCKETS")),
		// #1398: orphaned schedule params, in this (the infra) account.
		scheduleParams:     parseScheduleParams(os.Getenv("REAPER_SCHEDULE_PARAMS")),
		schedParams:        &schedParamsClients,
		schedParamsAccount: selfAccount(cfg),
		// #1654: the account-idle sweep. The infra tables are in this (the
		// infra) account, in pkg/scheduler.TableRegion; base creds.
		accountIdle:      accountIdle,
		calqueIdle:       calqueIdle,
		reapUnconfirmed:  slices.DeleteFunc([]string{spawnUnconfirmed, calqueUnconfirmed, selfUnconfirmed}, func(w string) bool { return w == "" }),
		accountIdleGrace: parseAccountIdleGrace(os.Getenv("REAPER_ACCOUNT_IDLE_GRACE")),
		infraTables:      dynamodb.NewFromConfig(regionalCopy(cfg, scheduler.TableRegion)),
		// #1655: the self-hosted reaper's removal of itself; its reap
		// confirmed (#1761).
		selfRemoval: selfRemoval,
	}
	r.self = selfHostedFrom(cfg, r.accounts)
	r.netResources, r.elasticIPs = netSweepModesFromEnv()
	// Route53 lives in the reaper's own account; use base creds. Only wire the
	// client when a zone is configured, so a deployment without DNS teardown
	// stays a no-op (and needs no route53 IAM).
	if r.dnsZoneID != "" && r.dnsDomain != "" {
		r53 := route53.NewFromConfig(cfg)
		r.route53Client = r53
		r.configureDNSZones(ctx, r53, os.Getenv("REAPER_DNS_EXTRA_ZONE_IDS"))
		// The registry is wired whenever a zone is configured, NOT gated on
		// expireDNS: the eligibility verdict is reported either way, and reporting
		// it is how an operator decides whether turning expiry on is safe. The
		// table is in the reaper's own account, so base creds again.
		r.registry = accountlifecycle.NewRegistry(cfg)
	} else {
		log.Printf("DNS teardown disabled (REAPER_DNS_ZONE_ID/REAPER_DNS_DOMAIN unset)")
	}
	labels := make([]string, len(r.accounts))
	for i, a := range r.accounts {
		labels[i] = a.label
	}
	if r.sweepDNS && r.route53Client == nil {
		log.Printf("REAPER_DNS_SWEEP=true but no zone configured (REAPER_DNS_ZONE_ID/REAPER_DNS_DOMAIN) — sweep disabled")
		r.sweepDNS = false
	}
	// The unmanaged-subdomain walk runs inside the sweep, so expiry without the
	// sweep would never reach a candidate. Fail loudly rather than look enabled.
	if r.expireDNS && !r.sweepDNS {
		log.Printf("REAPER_DNS_EXPIRE=true but the DNS sweep is off — expiry disabled (it runs inside the sweep)")
		r.expireDNS = false
	}
	if r.expireLeases && !r.sweepDNS {
		log.Printf("REAPER_DNS_LEASE_EXPIRE=true but the DNS sweep is off — lease expiry disabled (it runs inside the sweep)")
		r.expireLeases = false
	}
	log.Printf("ttl-reaper initialized (accounts=%v, regions=%v, max-age=%s, dry-run=%t, graceful=%t, graceful-wait=%s, dns-sweep=%t, dns-expire=%t, dns-lease-expire=%t, net-resources=%s, spot-requests=%s, elastic-ips=%s, empty-buckets=%s, instance-roles=%s, pool-queues=%s, schedule-params=%s, launch-configs=%s, account-idle=%s, calque-idle=%s, account-idle-grace=%s, self-removal=%s, self-hosted=%t)",
		labels, r.regions, r.maxAge, r.dryRun, r.graceful, r.gracefulWait, r.sweepDNS, r.expireDNS, r.expireLeases, r.netResources, r.spotRequests, r.elasticIPs, r.emptyBuckets, r.instanceRoles, r.poolQueues, r.scheduleParams, r.launchConfigs, r.accountIdle, r.calqueIdle, r.accountIdleGrace, r.selfRemoval, r.self != nil)
	r.logReapModes()
}

// resolveAccounts builds the list of accounts to scan from configuration:
//   - REAPER_ROLE_ARNS: comma-separated cross-account role ARNs, one per
//     spore-launching account. Each is assumed (with EC2_EXTERNAL_ID).
//   - REAPER_SCAN_SELF=true: also scan the Lambda's OWN account directly (no
//     assume-role) — for deployments where spores run in the infra account too.
//
// Back-compat: the singular EC2_ROLE_ARN is accepted and folded into the list.
func resolveAccounts(ctx context.Context, base aws.Config) []account {
	externalID := os.Getenv("EC2_EXTERNAL_ID")
	stsClient := sts.NewFromConfig(base)

	// selfAccountID resolves the reaper's own account ID (for the "self" account's
	// DNS subdomain). Best-effort: an error just leaves it empty, which disables
	// the sweep for the self account (never a hard failure).
	selfAccountID := func() string {
		out, err := stsClient.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
		if err != nil {
			log.Printf("resolve self account id: %v (DNS sweep disabled for self account)", err)
			return ""
		}
		return aws.ToString(out.Account)
	}

	var accounts []account
	if strings.EqualFold(os.Getenv("REAPER_SCAN_SELF"), "true") {
		accounts = append(accounts, newAccount("self", selfAccountID(), base))
	}

	roleARNs := parseList(os.Getenv("REAPER_ROLE_ARNS"))
	if legacy := strings.TrimSpace(os.Getenv("EC2_ROLE_ARN")); legacy != "" {
		roleARNs = append(roleARNs, legacy)
	}
	for _, roleARN := range dedup(roleARNs) {
		log.Printf("will assume cross-account EC2 role: %s", roleARN)
		creds := stscreds.NewAssumeRoleProvider(stsClient, roleARN, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = "spawn-ttl-reaper"
			if externalID != "" {
				o.ExternalID = aws.String(externalID)
			}
		})
		acctCfg, err := config.LoadDefaultConfig(ctx, config.WithCredentialsProvider(creds))
		if err != nil {
			log.Fatalf("create cross-account config for %s: %v", roleARN, err)
		}
		id := accountIDFromRoleARN(roleARN)
		accounts = append(accounts, newAccount(id, id, acctCfg))
	}

	if len(accounts) == 0 {
		// No roles and no scan-self: fall back to scanning the local account so
		// the reaper is never a no-op by misconfiguration.
		log.Printf("no REAPER_ROLE_ARNS/EC2_ROLE_ARN and REAPER_SCAN_SELF!=true; defaulting to local account")
		accounts = append(accounts, newAccount("self", selfAccountID(), base))
	}
	return accounts
}

// regionalCopy is cfg in region.
func regionalCopy(cfg aws.Config, region string) aws.Config {
	c := cfg.Copy()
	c.Region = region
	return c
}

// newAccount is one scanned account over cfg: the Lambda's own credentials
// for the local account, or the assumed member role's.
func newAccount(label, accountID string, cfg aws.Config) account {
	a := account{
		label:      label,
		accountID:  accountID,
		ec2For:     func(region string) ec2API { return ec2.NewFromConfig(regionalCopy(cfg, region)) },
		netFor:     func(region string) netResourceAPI { return ec2.NewFromConfig(regionalCopy(cfg, region)) },
		spotFor:    func(region string) spotRequestAPI { return ec2.NewFromConfig(regionalCopy(cfg, region)) },
		s3For:      func(region string) s3API { return s3.NewFromConfig(regionalCopy(cfg, region)) },
		ssmFor:     func(region string) ssmAPI { return ssm.NewFromConfig(regionalCopy(cfg, region)) },
		fsxFor:     func(region string) fsxAPI { return fsx.NewFromConfig(regionalCopy(cfg, region)) },
		iamFor:     func() iamAPI { return iam.NewFromConfig(cfg) },
		regionsFor: func() regionsAPI { return ec2.NewFromConfig(cfg) },
		sqsFor:     func(region string) sqsAPI { return sqs.NewFromConfig(regionalCopy(cfg, region)) },
		specsFor:   func(region string) poolSpecsAPI { return s3.NewFromConfig(regionalCopy(cfg, region)) },
		configsFor: func(region string) launchConfigS3API { return s3.NewFromConfig(regionalCopy(cfg, region)) },
		// #1654: the account-idle sweep's plan, re-checked by a deleter that
		// cannot delete.
		footprintFor: func(ctx context.Context, regions []string, refs instancerole.References, now time.Time) idleFootprint {
			rep, gaps := spawnaws.NewClientFromConfig(cfg).AccountFootprintWithGaps(ctx, accountID, regions, now)
			return idleFootprint{report: rep, gaps: gaps,
				deleter: teardown.NewReportOnly(cfg, teardown.Options{Account: accountID, Now: func() time.Time { return now }, RoleReferences: refs})}
		},
		calqueFor: calqueFootprintFor(calqueClients(cfg), ec2.NewFromConfig(cfg), accountID),
		// #1657: the deleters that delete, built only in reap mode.
		reaperFor: func(refs instancerole.References, now time.Time) footprint.Deleter {
			return teardown.NewAccountIdle(cfg, teardown.Options{Account: accountID, Now: func() time.Time { return now }, RoleReferences: refs})
		},
		calqueReaperFor: calqueReaperFor(calqueClients(cfg), ec2.NewFromConfig(cfg)),
	}
	if lc, err := newLeaseClient(cfg); err != nil {
		log.Printf("account %s: lifecycle client: %v (the account-idle sweep skips it)", label, err)
	} else {
		a.lease = lc
	}
	return a
}

func parseList(env string) []string {
	var out []string
	for _, p := range strings.Split(env, ",") {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func dedup(in []string) []string {
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// accountIDFromRoleARN extracts the 12-digit account id from an IAM role ARN
// (arn:aws:iam::ACCOUNT:role/NAME) for logging; returns the ARN if it can't.
func accountIDFromRoleARN(arn string) string {
	parts := strings.Split(arn, ":")
	if len(parts) >= 5 && len(parts[4]) == 12 {
		return parts[4]
	}
	return arn
}

func parseRegions(env string) []string {
	return reaperconfig.ParseRegions(env)
}

func parseMaxAge(env string) time.Duration {
	if env == "" {
		return defaultMaxAge
	}
	d, err := reaperconfig.ParseMaxAge(env)
	if err != nil {
		log.Printf("invalid REAPER_MAX_AGE %q, using default %s", env, defaultMaxAge)
		return defaultMaxAge
	}
	return d
}

func parseGracefulWait(env string) time.Duration {
	if env == "" {
		return defaultGracefulWait
	}
	d, err := ttlpkg.ParseDuration(env)
	if err != nil || d <= 0 {
		log.Printf("invalid REAPER_GRACEFUL_MAX_WAIT %q, using default %s", env, defaultGracefulWait)
		return defaultGracefulWait
	}
	return d
}

// parseTTLGrace reads REAPER_TTL_GRACE with pkg/reaperconfig's parser, so the
// value `spawn reaper deploy --ttl-grace` accepts is the value used here. Unset
// or invalid means reaperconfig.DefaultTTLGrace.
func parseTTLGrace(env string) time.Duration {
	if strings.TrimSpace(env) == "" {
		return reaperconfig.DefaultTTLGrace
	}
	d, err := reaperconfig.ParseTTLGrace(env)
	if err != nil {
		log.Printf("invalid REAPER_TTL_GRACE %q (%v), using default %s", env, err, reaperconfig.DefaultTTLGrace)
		return reaperconfig.DefaultTTLGrace
	}
	return d
}

// Summary is returned to CloudWatch and is handy for assertions in tests.
type Summary struct {
	// Event is set on an invocation by an EC2 state-change event (#1287),
	// which releases one instance's launch Elastic IPs and scans nothing else.
	// Empty on a scheduled run. EventInstance is the instance it named.
	Event         string `json:"event,omitempty"`
	EventInstance string `json:"event_instance,omitempty"`

	Accounts int `json:"accounts"`
	Scanned  int `json:"scanned"`
	Expired  int `json:"expired"`
	Reaped   int `json:"reaped"`
	Skipped  int `json:"skipped"` // expired-but-not-terminated (dry-run)

	// Errors counts OPERATIONAL failures only — throttles, timeouts, outages: the
	// things that mean "investigate this" and that usually clear on their own. It
	// deliberately excludes authorization refusals, which are counted in
	// AccountsDenied below (#469). Before that split, one uninstalled account
	// contributed 11 errors per run forever (per region × 6 runs/hour), which
	// pinned this field permanently nonzero and destroyed its only real job:
	// distinguishing "nothing needed reaping" from "the reaper could not look".
	Errors int `json:"errors"`

	// AccountsDenied counts accounts whose cross-account role refused us in EVERY
	// region — one per account, not one per region, because credentials are
	// per-account. A standing configuration fact: it recurs every run until a human
	// changes something, so it is reported apart from Errors rather than buried in
	// it. Nonzero here means a role was deleted, a trust policy no longer names
	// this reaper, or EC2_EXTERNAL_ID changed. It does NOT mean the customer left,
	// and the account is still attempted every run regardless (#457 trap 1).
	AccountsDenied int `json:"accounts_denied"`

	// FSx (#192): orphaned spawn-managed FSx Lustre filesystems reclaimed.
	FSxScanned int `json:"fsx_scanned"`
	FSxExpired int `json:"fsx_expired"` // refcount 0 AND past deadline/max-age
	FSxReaped  int `json:"fsx_reaped"`
	FSxSkipped int `json:"fsx_skipped"` // would-reap (dry-run) or held back (still in use / unflushed)

	// FSxAccountsDenied counts accounts whose role refused EVERY FSx call. Separate
	// from AccountsDenied because fsx:* is a separate grant: an account can scan
	// instances fine and still never have a filesystem reclaimed. That exact
	// combination was #212, and it hid because the FSx path was best-effort and
	// under-logged. Nonzero here means filesystems are accruing cost unreclaimed.
	FSxAccountsDenied int `json:"fsx_accounts_denied"`

	// Heartbeat observability (#682): what spawn:last-heartbeat says about spored
	// on each RUNNING spawn-managed instance. Counted, never reaped on — a stale
	// heartbeat is a diagnosis and the deadline paths remain the authority.
	HeartbeatFresh   int `json:"heartbeat_fresh"`
	HeartbeatStale   int `json:"heartbeat_stale"`   // spored started then stopped
	HeartbeatUnknown int `json:"heartbeat_unknown"` // no tag: pre-first-tick, or no spored at all (#725)

	// Network resources (#685): spawn-managed security groups and cluster
	// placement groups reclaimed once no instance references them and they are
	// older than netResourceGrace. Neither costs money; the pressure is the
	// per-VPC quota, which bites at launch time.
	NetReaped  int `json:"net_reaped"`
	NetSkipped int `json:"net_skipped"` // would-reap (dry-run), still referenced, or age unknown

	// Orphaned launch Elastic IPs (#661, #1232), counted apart from NetReaped /
	// NetSkipped because they have their own switch (REAPER_ELASTIC_IPS) and,
	// unlike the groups, bill by the hour.
	ElasticIPsScanned      int `json:"elastic_ips_scanned"`       // launch Elastic IPs examined
	ElasticIPsReleased     int `json:"elastic_ips_released"`      // released by the sweep
	ElasticIPsWouldRelease int `json:"elastic_ips_would_release"` // qualified, but report mode or a dry run held it back
	ElasticIPsSkipped      int `json:"elastic_ips_skipped"`       // no creation stamp, or the release failed

	// Empty spawn-staging-* / spawn-results-* buckets (#1301), from
	// REAPER_EMPTY_BUCKETS. Scanned counts the buckets that exist.
	EmptyBucketsScanned     int `json:"empty_buckets_scanned"`
	EmptyBucketsStamped     int `json:"empty_buckets_stamped"`      // first seen empty: spawn:empty-since written
	EmptyBucketsDeleted     int `json:"empty_buckets_deleted"`      // empty for the grace, and deleted
	EmptyBucketsWouldDelete int `json:"empty_buckets_would_delete"` // qualified, but report mode or a dry run held it back
	EmptyBucketsFailed      int `json:"empty_buckets_failed"`       // an S3 call failed (AccessDenied: the role predates #1301)

	// Per-task spawn-instance-* IAM roles and instance profiles (#1300), under
	// REAPER_INSTANCE_ROLES. Skipped is a role kept for any reason (in use,
	// within the 24h grace, untagged, unreadable, or a failed delete).
	InstanceRolesScanned     int `json:"instance_roles_scanned"`
	InstanceRolesDeleted     int `json:"instance_roles_deleted"`
	InstanceRolesWouldDelete int `json:"instance_roles_would_delete"` // qualified, but report mode or a dry run held it back
	InstanceRolesSkipped     int `json:"instance_roles_skipped"`
	// InstanceRolesAccountsDenied counts accounts whose role refused the IAM
	// listing: a member role not yet redeployed with the #1300 grant.
	InstanceRolesAccountsDenied int `json:"instance_roles_accounts_denied"`
	// InstanceRolesReferenced counts roles kept because an enabled schedule
	// still names them (#1378); they are in Skipped too.
	InstanceRolesReferenced int `json:"instance_roles_referenced"`
	// InstanceRolesReferencesUnreadable counts accounts not swept because the
	// schedules could not be read completely (#1378): nothing was deleted.
	// Also in Errors, unless the cause was AccessDenied.
	InstanceRolesReferencesUnreadable int `json:"instance_roles_references_unreadable"`

	// Abandoned pool queues and their staged specs (#1351), under
	// REAPER_POOL_QUEUES. Skipped is a queue kept for any reason (workers,
	// messages, within the 24h grace, untagged, unreadable, a failed delete).
	PoolQueuesScanned     int `json:"pool_queues_scanned"`
	PoolQueuesDeleted     int `json:"pool_queues_deleted"`
	PoolQueuesWouldDelete int `json:"pool_queues_would_delete"` // qualified, but report mode or a dry run held it back
	PoolQueuesSkipped     int `json:"pool_queues_skipped"`
	// PoolSpecs* count runs' staged-spec sets, not objects.
	// LaunchConfigs* count launch config objects (#1359).
	LaunchConfigsScanned     int `json:"launch_configs_scanned"`
	LaunchConfigsDeleted     int `json:"launch_configs_deleted"`
	LaunchConfigsWouldDelete int `json:"launch_configs_would_delete"` // qualified, but report mode or a dry run held it back
	LaunchConfigsFailed      int `json:"launch_configs_failed"`
	// LaunchConfigsAccountsDenied counts account-regions whose role refused
	// the sweep's S3 calls (it predates the #1359 grant).
	LaunchConfigsAccountsDenied int `json:"launch_configs_accounts_denied"`
	PoolSpecsDeleted            int `json:"pool_specs_deleted"`
	PoolSpecsWouldDelete        int `json:"pool_specs_would_delete"`
	PoolSpecsFailed             int `json:"pool_specs_failed"` // an S3 call failed (AccessDenied: the role predates #1351)
	// PoolQueuesAccountsDenied counts accounts whose role refused the SQS
	// listing: a member role not yet redeployed with the #1351 grant.
	PoolQueuesAccountsDenied int `json:"pool_queues_accounts_denied"`

	// Orphaned schedule params (#1398), under REAPER_SCHEDULE_PARAMS, in the
	// reaper's own account. Skipped is a params object kept for any reason (a
	// record names it, within the 30-day margin, a queue config, not tagged
	// as a schedule's); Failed is one whose tags could not be read or whose
	// delete failed, or a bucket that could not be listed.
	ScheduleParamsScanned     int `json:"schedule_params_scanned"`
	ScheduleParamsDeleted     int `json:"schedule_params_deleted"`
	ScheduleParamsWouldDelete int `json:"schedule_params_would_delete"` // qualified, but report mode or a dry run held it back
	ScheduleParamsSkipped     int `json:"schedule_params_skipped"`
	ScheduleParamsFailed      int `json:"schedule_params_failed"`
	// ScheduleParamsUnreadable counts runs whose sweep deleted nothing
	// because the schedules table (or the bucket list, or the account) could
	// not be read completely. Also in Errors, unless the cause was AccessDenied.
	ScheduleParamsUnreadable int `json:"schedule_params_unreadable"`

	// Orphaned persistent Spot requests (#950).
	SpotRequestsScanned        int `json:"spot_requests_scanned"`
	SpotRequestsCancelled      int `json:"spot_requests_cancelled"`
	SpotRequestsSkipped        int `json:"spot_requests_skipped"` // would-act (report mode / dry-run)
	SpotReplacementsTerminated int `json:"spot_replacements_terminated"`
	// SpotReplacementsStranded counts replacements the reaper could not
	// terminate, normally because an untagged instance is outside its
	// tag-scoped grant. Each is still billing; see sentinelSpotReplacementStranded.
	SpotReplacementsStranded int `json:"spot_replacements_stranded"`
	// SpotAccountsDenied counts accounts whose role refused every
	// DescribeSpotInstanceRequests: a spawn-ttl-reaper-ec2 stack not yet
	// redeployed with the #950 grant.
	SpotAccountsDenied int `json:"spot_accounts_denied"`

	// The account-idle sweep (#1654), per scope (a scanned region or
	// "global") of each account, under REAPER_ACCOUNT_IDLE. Scopes counts
	// those judged; LeaseUnavailable those skipped because no creator has
	// marked them or the lease could not be read.
	//
	// WouldDelete and Kept count the rows of the plans reported (report
	// mode). Kept is every row that is not would-delete: kept (left for
	// good), refused (in use: left for now), skipped and failed alike.
	// Report mode deletes nothing, so the sum is enough there; reap counts
	// them apart (AccountIdleLeftForNow, AccountIdleFailed, below).
	//
	// Refused counts accounts, not rows: those GuardTeardown refused (the
	// infra account, or one the reaper could not identify), once each per
	// run, before any read. A row the plan or the re-check refuses is in
	// Kept. The name predates libs v0.59.0's refused outcome and is kept so
	// that queries of the run summary still read it.
	AccountIdleScopes           int `json:"account_idle_scopes"`
	AccountIdleActive           int `json:"account_idle_active"`
	AccountIdleWaiting          int `json:"account_idle_waiting"` // idle, within the grace
	AccountIdleClaimed          int `json:"account_idle_claimed"`
	AccountIdleReleased         int `json:"account_idle_released"` // active again at the post-claim re-check, or after calque's turn (spawn#1785)
	AccountIdleReported         int `json:"account_idle_reported"`
	AccountIdleWouldDelete      int `json:"account_idle_would_delete"`
	AccountIdleKept             int `json:"account_idle_kept"`
	AccountIdleLeaseUnavailable int `json:"account_idle_lease_unavailable"`
	AccountIdleRefused          int `json:"account_idle_refused"`
	// AccountIdleHeld counts due scopes the self-hosted reaper held back
	// until every scope is due (#1655).
	AccountIdleHeld int `json:"account_idle_held"`
	// The plans held, never run (#1684): HeldUnmarked counts global scopes
	// held while a covered region's lease cannot be read (reap: not
	// claimed), HeldIncomplete scopes held because a footprint listing that
	// can keep a resource failed (reap: released unplanned). Report mode
	// logs a held plan labelled held=true and counts it here, not in
	// Reported, WouldDelete or Kept. Each held plan is counted once, in
	// HeldUnmarked if it is that, and the same in both modes (#1689). Under
	// reap a held global scope is never claimed, so it is counted on every
	// run until the hold lifts, not once per grace (accountidle.go, Held
	// plans). HeldUnmarked's name predates #1743: until then a covered
	// region no creator had marked held the global scope too, and was
	// counted here. It no longer holds it (every launch on spawn's IAM marks
	// the global scope), and the name is kept so that queries and alarms on
	// account_idle_held_unmarked still read it.
	AccountIdleHeldUnmarked   int `json:"account_idle_held_unmarked"`
	AccountIdleHeldIncomplete int `json:"account_idle_held_incomplete"`

	// The account-idle sweep's reap (#1657, REAPER_ACCOUNT_IDLE=reap; zero
	// in report mode). Reaped counts the scopes whose plan ran in reap mode,
	// Deleted the rows deleted, LeftForNow the rows a later teardown may
	// remove (refused, failed, stopped, not run, or skipped behind one), and
	// Failed the rows whose re-check or delete failed (and a stopped one,
	// unless the lease was lost to a creator, which is the fence working):
	// each scope with a failure also counts once in Errors. Finished counts
	// the scopes whose lease was finished (every row deleted, gone, or kept
	// for good). In reap mode Kept counts the rows kept for good: kept, and
	// skipped behind a kept row only.
	AccountIdleReaped     int `json:"account_idle_reaped"`
	AccountIdleDeleted    int `json:"account_idle_deleted"`
	AccountIdleLeftForNow int `json:"account_idle_left_for_now"`
	AccountIdleFailed     int `json:"account_idle_failed"`
	AccountIdleFinished   int `json:"account_idle_finished"`
	// AccountIdleStaleTakeovers counts the stale leases on spawn's scopes
	// this run ended (spawn#1762, accountidle.go, A stale lease): each left
	// by a run that ended while it held the lease, most likely one that
	// timed out mid-teardown. In either mode: report mode claims too.
	AccountIdleStaleTakeovers int `json:"account_idle_stale_takeovers"`
	// calque's scope, judged on its own lease item each run (calque#254):
	// Active counts calque active (its item in use or changed since its
	// read, or its footprint or workers active or not read whole), Waiting
	// an item idle within the grace, LeaseUnavailable one that could not be
	// read, observed or recorded active (calque counted active, for every
	// scope), and Reported the turns run in report mode, which take no
	// lease, with WouldDelete their deletable rows.
	CalqueIdleActive           int `json:"calque_idle_active"`
	CalqueIdleWaiting          int `json:"calque_idle_waiting"`
	CalqueIdleLeaseUnavailable int `json:"calque_idle_lease_unavailable"`
	CalqueIdleReported         int `json:"calque_idle_reported"`
	CalqueIdleWouldDelete      int `json:"calque_idle_would_delete"`
	// The same as spawn's for calque's teardown (calque#229,
	// REAPER_CALQUE_IDLE=reap), on calque's own turn or on spawn's global
	// scope's: Claimed counts its leases claimed (reap mode only), Reaped
	// its plans run.
	CalqueIdleClaimed    int `json:"calque_idle_claimed"`
	CalqueIdleReaped     int `json:"calque_idle_reaped"`
	CalqueIdleDeleted    int `json:"calque_idle_deleted"`
	CalqueIdleLeftForNow int `json:"calque_idle_left_for_now"`
	CalqueIdleFailed     int `json:"calque_idle_failed"`
	CalqueIdleFinished   int `json:"calque_idle_finished"`
	// The two ends of calque's turn that leave its resources for a later
	// run without running its plan (spawn#1786). NotClaimed counts the
	// turns whose claim (ClaimIfUnchanged) failed: refused, because the
	// item changed since its judgment (a creator's mark, a hold, another
	// claim), or failed for any other reason (a DynamoDB error), which also
	// counts once in Errors, as a grace that cannot be restarted does.
	// Released counts the claims released before the plan ran because the
	// re-read under the claim found calque active, or could not read its
	// footprint or list its workers: calque's AccountIdleReleased.
	CalqueIdleNotClaimed int `json:"calque_idle_not_claimed"`
	CalqueIdleReleased   int `json:"calque_idle_released"`
	// CalqueIdleStaleTakeovers is AccountIdleStaleTakeovers for calque's
	// item.
	CalqueIdleStaleTakeovers int `json:"calque_idle_stale_takeovers"`

	// The self-hosted reaper's removal of itself (#1655): Planned counts
	// plans logged, OneShots their jobs, Blocked the runs whose global scope
	// was reported but whose plan was not made (another scope not reported;
	// under reap, a global lease that was not finished; calque leaving or
	// deleting anything in the run (spawn#1761); or the artifact bucket
	// unreadable or repurposed). Under REAPER_SELF_REMOVAL=reap (spawn#1761)
	// Removed counts removals carried past the point of no return (the
	// one-shot jobs exist: the reaper is going), and Failed those with a
	// step that failed, before that point (nothing pending: the reaper
	// stays) or after it (something is left), or not carried out for want of
	// time.
	SelfRemovalPlanned  int `json:"self_removal_planned"`
	SelfRemovalOneShots int `json:"self_removal_one_shots"`
	SelfRemovalBlocked  int `json:"self_removal_blocked"`
	SelfRemovalRemoved  int `json:"self_removal_removed"`
	SelfRemovalFailed   int `json:"self_removal_failed"`

	// DNS sweep (#438): orphaned Route53 A-records reconciled against live IPs.
	DNSScanned int `json:"dns_scanned"` // A-records examined under the account subdomains
	DNSReaped  int `json:"dns_reaped"`  // orphaned records deleted (or would-delete in dry-run)

	// Unmanaged subdomains (#457): account subdomains present in the zone that
	// this reaper holds no credentials for.
	DNSUnmanagedSubdomains int `json:"dns_unmanaged_subdomains"`
	DNSUnmanagedRecords    int `json:"dns_unmanaged_records"`

	// DNS expiry (#466): the portal registry's verdict on each unmanaged subdomain
	// above, and what was acted on. Eligible-but-not-Expired is the normal, healthy
	// reading — it means the verdict exists and REAPER_DNS_EXPIRE is off. Expired is
	// deliberately named apart from the instance-level Expired above, which counts
	// something else entirely.
	DNSExpiryEligible   int `json:"dns_expiry_eligible"`
	DNSExpiryIneligible int `json:"dns_expiry_ineligible"`

	// DNS leases (lease_expiry.go). Stale-but-not-Expired is the healthy reading
	// while REAPER_DNS_LEASE_EXPIRE is off: it is how an operator sees what arming
	// it would do. Covered counts leases left to the instance sweep.
	DNSLeasesFresh       int `json:"dns_leases_fresh"`
	DNSLeasesStale       int `json:"dns_leases_stale"`
	DNSLeasesExpired     int `json:"dns_leases_expired"`
	DNSLeasesOrphaned    int `json:"dns_leases_orphaned"`
	DNSLeasesUnparseable int `json:"dns_leases_unparseable"`
	DNSLeasesCovered     int `json:"dns_leases_covered"`
	DNSExpiredRecords    int `json:"dns_expired_records"`
}

// candidate is an instance the reaper decided should die, with the reason.
type candidate struct {
	id       string
	name     string
	account  string
	region   string
	reason   string // human-readable: "ttl-deadline", "ttl" (launch + spawn:ttl, no deadline tag) or "max-age"
	deadline string // the deadline/launch-time that triggered it
	age      time.Duration

	// spotRequestID is the Spot request the instance was launched from (empty for
	// on-demand). terminate cancels it first: a persistent request — what a
	// --spot launch with a stop/hibernate lifecycle gets (#922) — reopens when its
	// instance is terminated, and EC2 launches a replacement every time.
	spotRequestID string

	// Graceful-tier inputs (#187): if the instance is running and has a pre-stop
	// hook, the reaper tries to flush it via SSM before the hard terminate.
	running        bool
	taskID         string        // spawn:task-id: a `spawn task run` instance, whose flush hook the reaper runs first (#1186)
	preStop        string        // spawn:pre-stop hook command (empty = nothing to flush)
	preStopTimeout time.Duration // spawn:pre-stop-timeout (0 = use default)
	localUsername  string        // spawn:local-username (run the hook as this user, #63)

	// DNS-teardown inputs (#247): the reaper deletes the instance's Route53
	// records itself, because spored's graceful DeleteDNS never ran (the reaper
	// only fires when spored failed). dnsName + accountBase36 give the canonical
	// A-record FQDN; accountName (if set) gives the #121 alias CNAME to also remove.
	dnsName       string // spawn:dns-name (empty = the instance registered no DNS)
	accountBase36 string // spawn:account-base36 (the A-record's account subdomain)
	accountName   string // spawn:account-name (the alias CNAME subdomain, #121; optional)
	// dnsDomain is the zone spored registered in: spawn:dns-domain, written for a
	// custom DNS target (#891). Empty means the reaper's primary zone, which is
	// where every spore registered before #891.
	dnsDomain string
}

// handler is the Lambda entrypoint. It delegates to run so the whole scan — in
// particular its FAILURE paths and the sentinel lines the CloudWatch alarms match —
// can be driven against fakes in tests (#469). Reaching those paths through the
// package-level reaper is not possible, and a failure-observability change that
// cannot itself be observed failing is the one thing this must not be.
//
// An EC2 state-change event (#1287) takes its own path, which touches only the
// one instance it names; every other payload runs the full scan.
func handler(ctx context.Context, raw json.RawMessage) (Summary, error) {
	if ev, ok := parseInstanceEvent(raw); ok {
		return r.handleInstanceEvent(ctx, ev), nil
	}
	return r.run(ctx)
}

// run does the work. The receiver shadows the package-level r deliberately: every
// r.* below resolves to this reaper, so the body is unchanged from when it read the
// global directly.
func (r *reaper) run(ctx context.Context) (Summary, error) {
	start := time.Now().UTC()
	sum := Summary{Accounts: len(r.accounts)}

	// Per-account failure aggregation (#469). Credentials are per ACCOUNT, so the
	// same role either works in every region or is refused in every region — eleven
	// identical AccessDenieds are ONE observation, not eleven problems. Collected
	// here and folded into the Summary by reportOutcomes after the loop, which also
	// emits the alarmable sentinels. See failures.go.
	outcomes := make([]accountOutcome, 0, len(r.accounts))

	// The infra tables the account-idle sweep reads, once per run (#1654).
	infra := &infraReader{api: r.infraTables}

	// Scan every spore-launching account × region. A spore lands in whatever
	// account the caller's credentials pointed at, so coverage must be per-account.
	for _, acct := range r.accounts {
		outcome := accountOutcome{label: acct.label, accountID: acct.accountID}
		for _, region := range r.regions {
			cands, scanned, err := r.scanRegion(ctx, acct, region, start, &sum)
			sum.Scanned += scanned
			outcome.record(err)
			if err != nil {
				// Logged per region regardless of class: the aggregate decides how to
				// COUNT it, never whether to say it. Losing the per-region detail would
				// trade one blindness for another.
				log.Printf("account %s region %s: scan error (%s): %v",
					acct.label, region, classifyScanError(err), err)
				continue
			}
			sum.Expired += len(cands)
			for _, c := range cands {
				if r.dryRun {
					log.Printf("WOULD reap %s (%s) in %s/%s — %s (age %s, deadline %s)",
						c.id, c.name, c.account, c.region, c.reason, c.age.Round(time.Minute), c.deadline)
					r.deleteDNS(ctx, c) // dry-run aware: logs "WOULD delete DNS …"
					r.notify(c, true)
					sum.Skipped++
					continue
				}
				// Graceful tier (#187): when enabled, try to flush the instance's
				// pre-stop hook via SSM before the hard kill — for instances spored
				// failed to reap gracefully itself. Strictly best-effort and bounded;
				// the terminate below ALWAYS runs regardless of the outcome, so the
				// hard-deadline guarantee (#72) is preserved.
				// Task flush (#1186): a `spawn task run` instance gets its
				// command.log and terminal completion record uploaded before the
				// kill, as a spored-mediated exit would. Not gated on
				// REAPER_GRACEFUL: it runs only spawn's own root-owned hook, and
				// it is what leaves the task an answer. Bounded, best-effort.
				r.tryTaskFlush(ctx, acct, c)
				if r.graceful {
					r.tryGracefulPreStop(ctx, acct, c)
				}
				if err := r.terminate(ctx, acct, c); err != nil {
					log.Printf("account %s region %s: terminate %s failed: %v", acct.label, region, c.id, err)
					sum.Errors++
					continue
				}
				// Manual DNS teardown (#247): spored's graceful DeleteDNS never ran
				// (the reaper only fires when spored failed), so the reaper deletes
				// the instance's Route53 records itself. Best-effort, after the
				// terminate so the hard-deadline guarantee is never blocked by it.
				r.deleteDNS(ctx, c)
				log.Printf("REAPED %s (%s) in %s/%s — %s (age %s, deadline %s)",
					c.id, c.name, c.account, c.region, c.reason, c.age.Round(time.Minute), c.deadline)
				r.notify(c, false)
				sum.Reaped++
			}

			// FSx reclamation (#192): reclaim orphaned spawn-managed FSx
			// filesystems — those past their deadline/max-age with NO live
			// instance still using them (refcount 0). Independent of the instance
			// scan above; an FSx outlives its instances by design.
			r.reapFSxRegion(ctx, acct, region, start, &sum, &outcome)

			// Network resources (#685): spawn-managed security groups and
			// cluster placement groups with no instance referencing them,
			// older than netResourceGrace. Neither bills, but both consume a
			// per-VPC quota that bites at LAUNCH time — and a rejected --mpi
			// launch used to leave one of each behind on every attempt.
			r.reapNetResourcesRegion(ctx, acct, region, start, &sum, &outcome)

			// Orphaned persistent Spot requests (#950): after the instance
			// reaps above, which cancel their own requests first, so what is
			// left is a request whose instance was ended outside spawn.
			r.reapSpotRequestsRegion(ctx, acct, region, start, &sum, &outcome)

			// Empty spawn-staging / spawn-results buckets (#1301), deleted
			// once empty for a week. Never an object: a bucket holding
			// anything is kept.
			r.reapEmptyBucketsRegion(ctx, acct, region, start, &sum)

			// Launch config objects no instance or Spot request in the
			// region references (#1359), after the instance reaps above.
			r.reapLaunchConfigsRegion(ctx, acct, region, start, &sum)
		}

		// Per-task IAM roles (#1300). Once per account: IAM is global. After
		// the regional scans, so an instance the reaper just terminated is
		// already shutting-down (still counted as using its role this run).
		r.reapInstanceRolesAccount(ctx, acct, start, &sum)

		// Abandoned pool queues and staged specs (#1351). Once per account,
		// after the regional scans, like the role sweep: its worker check
		// covers every enabled region.
		r.reapPoolQueuesAccount(ctx, acct, start, &sum)

		// The account-idle sweep (#1654; reap, #1657, only under
		// REAPER_ACCOUNT_IDLE=reap / REAPER_CALQUE_IDLE=reap): last for the
		// account, so the instance reaps above are already shutting-down
		// (and still count as active this run).
		r.sweepAccountIdle(ctx, acct, infra, start, &sum)

		// DNS reconciliation sweep (#438): after scanning all regions for this
		// account, reconcile the account's {base36}.{domain} A-records against the
		// set of live instance public IPs and delete records with no live owner.
		// This catches records orphaned by abrupt exits (crash / out-of-band
		// terminate / fast spot reclaim) that the instance-driven #247 teardown
		// can't — the instance is already gone from the EC2 API. Opt-in + best-
		// effort; never affects the terminate path above.
		if r.sweepDNS {
			r.sweepAccountDNSEveryZone(ctx, acct, &sum)
		}

		outcomes = append(outcomes, outcome)
	}

	// Fold the per-account outcomes into the Summary and emit the alarmable
	// sentinels (#469). Deliberately before the unmanaged-subdomain report so the
	// "we reached nothing" conclusion is drawn from the account scan alone — the
	// DNS report runs against our OWN zone with base credentials and would succeed
	// even when every cross-account role is broken, so letting it participate would
	// mask exactly the failure this is here to catch.
	reportOutcomes(outcomes, &sum, r.registryStatusFunc(ctx, &sum))

	// Orphaned schedule params (#1398). Once per run, on the base
	// credentials: the schedules are in this account, not a member's. After
	// reportOutcomes, so it cannot mask an account scan that reached nothing.
	r.reapScheduleParams(ctx, start, &sum)

	// Unmanaged-subdomain report (#457): the sweep above is per-account and only
	// ever looks at accounts in REAPER_ROLE_ARNS, so records belonging to an
	// account NOT in that list are invisible to it — no sweep, no error, no
	// signal. Walk the zone once and report those. Deliberately after the loop:
	// it needs the full configured set to diff against.
	if r.sweepDNS {
		r.reportEveryZone(ctx, &sum, start)
	}

	log.Printf("ttl-reaper done in %s: %+v", time.Since(start).Round(time.Millisecond), sum)
	return sum, nil
}

// scanRegion lists spawn-managed instances (running AND stopped) in one
// account+region and returns those past their deadline or the max-age ceiling.
func (r *reaper) scanRegion(ctx context.Context, acct account, region string, now time.Time, sum *Summary) ([]candidate, int, error) {
	client := acct.ec2For(region)
	var cands []candidate
	scanned := 0

	paginator := ec2.NewDescribeInstancesPaginator(client, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String(tagprefix.FilterTag("managed")), Values: []string{"true"}},
			// Include stopped/stopping: an idle-stopped instance runs no daemon,
			// so only the reaper will ever reclaim it (#71). Exclude terminated/
			// shutting-down (already dying).
			{Name: aws.String("instance-state-name"), Values: []string{"pending", "running", "stopping", "stopped"}},
		},
	})

	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, scanned, fmt.Errorf("describe instances: %w", err)
		}
		for _, res := range page.Reservations {
			for _, inst := range res.Instances {
				scanned++
				// #682: report whether spored is still ticking. Read-only and
				// independent of the deadline decision below.
				r.noteHeartbeat(inst, region, acct.label, now, sum)
				if c, expired := r.evaluate(inst, region, now); expired {
					c.account = acct.label
					cands = append(cands, c)
				}
			}
		}
	}
	return cands, scanned, nil
}

// evaluate decides whether a single instance is past its deadline or max-age.
func (r *reaper) evaluate(inst ec2types.Instance, region string, now time.Time) (candidate, bool) {
	tags := tagMap(inst.Tags)
	id := aws.ToString(inst.InstanceId)
	name := tags["Name"]
	if name == "" {
		name = tags[tagprefix.Tag("dns-name")]
	}

	// Base candidate carries the graceful-tier inputs (#187), shared by both the
	// deadline and max-age branches.
	base := candidate{
		id: id, name: name, region: region,
		spotRequestID: aws.ToString(inst.SpotInstanceRequestId),
		running:       inst.State != nil && inst.State.Name == ec2types.InstanceStateNameRunning,
		taskID:        tags[tagprefix.Tag("task-id")],
		preStop:       tags[tagprefix.Tag("pre-stop")],
		localUsername: tags[tagprefix.Tag("local-username")],
		dnsName:       tags[tagprefix.Tag("dns-name")],
		accountBase36: tags[tagprefix.Tag("account-base36")],
		accountName:   tags[tagprefix.Tag("account-name")],
		dnsDomain:     tags[tagprefix.Tag("dns-domain")],
	}
	if pt := tags[tagprefix.Tag("pre-stop-timeout")]; pt != "" {
		if d, err := ttlpkg.ParseDuration(pt); err == nil {
			base.preStopTimeout = d
		}
	}

	// 1. spawn:ttl-deadline — the authoritative, launch-anchored deadline.
	haveDeadline := false
	if dl := tags[tagprefix.Tag("ttl-deadline")]; dl != "" {
		if deadline, err := time.Parse(time.RFC3339, dl); err == nil {
			haveDeadline = true
			if now.After(deadline) && !r.leaveToSpored(base, tags, deadline, now) {
				c := base
				c.reason, c.deadline, c.age = "ttl-deadline", dl, now.Sub(deadline)
				return c, true
			}
			// Within deadline — fall through to the max-age ceiling below.
			//
			// This used to `return candidate{}, false`, exempting any instance
			// with a future deadline from the ceiling entirely. That contradicted
			// this file's own stated design (see the header: the ceiling "fires
			// even for --no-timeout / missing / FAR-FUTURE deadlines — defense
			// against escape hatches and tag tampering") and defeated it as a
			// security control: the instance role can write its own
			// spawn:ttl-deadline (pkg/aws/iam.go grants ec2:CreateTags gated on
			// spawn:managed, which the instance itself satisfies), so a deadline
			// of 2099 made a spore permanently unreapable. #76 tracks signing the
			// tag; this makes the ceiling real in the meantime.
			//
			// Consequence, deliberately accepted: a deadline beyond
			// REAPER_MAX_AGE is now capped by it. `spawn launch` warns when --ttl
			// exceeds the default ceiling so this is not a surprise, and an
			// operator who wants longer-lived instances raises MaxAge explicitly.
		} else {
			// Only a value that failed to parse reaches here. This line used to
			// sit after the if, so a valid deadline still in the future — which
			// falls through to the ceiling above — logged it too, on every cycle
			// for nearly every live instance (#1524).
			log.Printf("instance %s: unparseable ttl-deadline %q, falling back to spawn:ttl, then max-age", id, dl)
		}
	}

	// 1b. No usable deadline, but a spawn:ttl: the deadline spored itself
	// enforces in that case (pkg/agent synthesizes launch-time + spawn:ttl),
	// parsed with the same shared parser (#990). Without this the reaper and
	// spored disagreed: `spawn launch --ttl 1d` used to tag spawn:ttl=1d and no
	// deadline, and a STOPPED instance — which runs no spored — was then
	// bounded only by the max-age ceiling below, days after its TTL.
	if !haveDeadline {
		if deadline, ok := ttlFallbackDeadline(tags, inst.LaunchTime); ok && now.After(deadline) && !r.leaveToSpored(base, tags, deadline, now) {
			c := base
			c.reason, c.deadline, c.age = "ttl", deadline.UTC().Format(time.RFC3339), now.Sub(deadline)
			return c, true
		}
	}

	// 2. Hard max-age ceiling — fires for --no-timeout / missing / unparseable
	// deadlines. Anchored to the EARLIER of spawn:launch-time and EC2 LaunchTime,
	// so an instance cannot make itself younger by rewriting the tag.
	launch := launchTime(tags[tagprefix.Tag("launch-time")], inst.LaunchTime)
	if !launch.IsZero() && now.Sub(launch) > r.maxAge {
		c := base
		c.reason, c.deadline, c.age = "max-age", launch.UTC().Format(time.RFC3339), now.Sub(launch)
		return c, true
	}
	return candidate{}, false
}

// leaveToSpored reports whether an instance just past its TTL deadline should
// be left one more cycle for spored to end itself (#1186).
//
// spored enforces the same deadline from inside the instance, and on the way
// out it runs the task flush hook that uploads command.log and the terminal
// completion record (up to 45 s, then a warning delay). A reaper cycle that
// lands in that window terminated the instance first, and the record was lost.
// So while the instance is running, its heartbeat is fresh and it is less than
// ttlGrace past the deadline, the reaper waits. Anything else reaps at the
// deadline as before: a stale or missing heartbeat means spored is not there to
// do it, and a stopped instance runs no spored at all (#71).
//
// The heartbeat is instance-writable, so this lets an instance live at most
// ttlGrace (capped at reaperconfig.MaxTTLGrace) past its deadline; the max-age
// ceiling below still applies.
func (r *reaper) leaveToSpored(c candidate, tags map[string]string, deadline, now time.Time) bool {
	if r.ttlGrace <= 0 || !c.running || !now.Before(deadline.Add(r.ttlGrace)) {
		return false
	}
	state, age := classifyHeartbeat(tags, now)
	if state != heartbeatFresh {
		return false
	}
	log.Printf("instance %s: %s past its TTL deadline, but spored checked in %s ago — leaving it "+
		"up to %s for spored to flush and terminate it (REAPER_TTL_GRACE)",
		c.id, now.Sub(deadline).Round(time.Second), age.Round(time.Second), r.ttlGrace)
	return true
}

// reapFSxRegion scans spawn-managed FSx Lustre filesystems in one account+region
// and reclaims those that are orphaned (#192): past their deadline/max-age AND
// no live instance still references them (refcount 0). It mirrors the instance
// path's dry-run / notify behavior and updates the FSx counters on sum.
//
// Safety properties:
//   - refcount: an FSx with ANY live instance tagged spawn:fsx-id=<this fs> is
//     never reaped, regardless of deadline — the in-use lease wins.
//   - deadline: only filesystems past spawn:ttl-deadline (or, lacking one, older
//     than max-age) are eligible, same logic as instances.
//   - export-flush: a filesystem with an export DRA still catching up is held
//     back (counted Skipped), so we never delete data that hasn't reached S3 —
//     the #184 lesson. DeleteFileSystem then runs WITHOUT SkipFinalExport so any
//     remaining changes flush on delete.
//
// outcome accumulates this account's FSx reachability across regions so a role
// missing fsx:* is reported as one denied account rather than as N operational
// errors — and, critically, is reported at all even when the instance scan for the
// same account succeeded. That combination was #212.
func (r *reaper) reapFSxRegion(ctx context.Context, acct account, region string, now time.Time, sum *Summary, outcome *accountOutcome) {
	if acct.fsxFor == nil {
		return
	}
	fsxClient := acct.fsxFor(region)

	paginator := fsx.NewDescribeFileSystemsPaginator(fsxClient, &fsx.DescribeFileSystemsInput{})
	firstPage := true
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		// Only the first page speaks to reachability. A failure on page 3 means the
		// grant is fine and something else broke, and recording that as a denial
		// would understate a real operational problem.
		if firstPage {
			outcome.recordFSx(err)
			firstPage = false
		}
		if err != nil {
			log.Printf("account %s region %s: describe filesystems (%s): %v",
				acct.label, region, classifyScanError(err), err)
			// A denial is a standing configuration fact, counted once per account in
			// FSxAccountsDenied instead of once per region here (#469). Everything else
			// is operational and still counts, unchanged.
			if classifyScanError(err) != failureDenied {
				sum.Errors++
			}
			return
		}
		for i := range page.FileSystems {
			fsItem := page.FileSystems[i]
			sum.FSxScanned++

			id, reason, deadline, expired := r.evaluateFSx(fsItem, now)
			if !expired {
				continue
			}
			sum.FSxExpired++

			// Refcount: any live instance still using this filesystem?
			inUse, err := r.fsxInUse(ctx, acct, region, id)
			if err != nil {
				log.Printf("account %s region %s: fsx %s refcount check: %v — holding back", acct.label, region, id, err)
				sum.FSxSkipped++
				continue
			}
			if inUse {
				log.Printf("fsx %s in %s/%s expired (%s) but still in use by a live instance — not reaping",
					id, acct.label, region, reason)
				sum.FSxSkipped++
				continue
			}

			if r.dryRun {
				log.Printf("WOULD reap fsx %s in %s/%s — %s (deadline %s), refcount 0",
					id, acct.label, region, reason, deadline)
				r.notifyFSx(id, acct.label, region, reason, deadline, true)
				sum.FSxSkipped++
				continue
			}

			if err := r.deleteFSx(ctx, fsxClient, id); err != nil {
				log.Printf("account %s region %s: delete fsx %s: %v", acct.label, region, id, err)
				sum.Errors++
				continue
			}
			log.Printf("REAPED fsx %s in %s/%s — %s (deadline %s), refcount 0",
				id, acct.label, region, reason, deadline)
			r.notifyFSx(id, acct.label, region, reason, deadline, false)
			sum.FSxReaped++
		}
	}
}

// evaluateFSx decides whether a filesystem is past its deadline/max-age. Mirrors
// evaluate() for instances: spawn:ttl-deadline is authoritative; lacking one,
// fall back to a max-age ceiling anchored on spawn:fsx-created (or CreationTime).
// Only spawn-managed filesystems in a deletable lifecycle are considered.
func (r *reaper) evaluateFSx(fsItem fsxtypes.FileSystem, now time.Time) (id, reason, deadline string, expired bool) {
	id = aws.ToString(fsItem.FileSystemId)
	tags := fsxTagMap(fsItem.Tags)
	if tags[tagprefix.Tag("managed")] != "true" {
		return id, "", "", false
	}
	// Skip filesystems already being created/deleted/failed — only reap AVAILABLE.
	if fsItem.Lifecycle != fsxtypes.FileSystemLifecycleAvailable {
		return id, "", "", false
	}

	if dl := tags[tagprefix.Tag("ttl-deadline")]; dl != "" {
		if t, err := time.Parse(time.RFC3339, dl); err == nil {
			if now.After(t) {
				return id, "ttl-deadline", dl, true
			}
			return id, "", "", false // within deadline — honored intent
		}
		log.Printf("fsx %s: unparseable ttl-deadline %q, falling back to max-age", id, dl)
	}

	created := launchTime(tags[tagprefix.Tag("fsx-created")], fsItem.CreationTime)

	// Ephemeral-orphan safety net (#210): an ephemeral FSx carries no ttl-deadline
	// (it relies on refcount→0 reclamation on instance termination). If its launch
	// never succeeded, no instance ever references it and that reclamation never
	// fires — so once it's older than the orphan grace it's eligible regardless of
	// max-age. The refcount check in reapFSxRegion (which now also counts
	// spawn:fsx-pending) still gates the actual delete, so a legitimately-
	// provisioning filesystem inside its mount window is never reaped here.
	if tags[tagprefix.Tag("fsx-lifecycle")] == "ephemeral" {
		if !created.IsZero() && now.Sub(created) > ephemeralOrphanGrace {
			return id, "ephemeral-orphan", created.UTC().Format(time.RFC3339), true
		}
	}

	if !created.IsZero() && now.Sub(created) > r.maxAge {
		return id, "max-age", created.UTC().Format(time.RFC3339), true
	}
	return id, "", "", false
}

// fsxInUse reports whether any live instance still references the filesystem.
// Two leases count as in-use:
//   - spawn:fsx-id=<fs> — the mounted lease, written once the filesystem is
//     AVAILABLE and bound to the instance (the normal refcount).
//   - spawn:fsx-pending=<fs> — the provisioning lease, written at launch while
//     spored waits for the filesystem to reach AVAILABLE and mounts it (the ~10-
//     min window). Counting this prevents the #210 orphan safety net from reaping
//     a healthy ephemeral FSx during its legitimate provisioning window.
//
// A single live user (either lease) blocks reaping. Stopped instances count —
// they still "own" the data and may restart. Self-heals leaked leases: a gone
// instance simply isn't returned by DescribeInstances.
func (r *reaper) fsxInUse(ctx context.Context, acct account, region, fsxID string) (bool, error) {
	client := acct.ec2For(region)
	for _, leaseTag := range []string{"fsx-id", "fsx-pending"} {
		out, err := client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			Filters: []ec2types.Filter{
				{Name: aws.String(tagprefix.FilterTag(leaseTag)), Values: []string{fsxID}},
				{Name: aws.String("instance-state-name"), Values: []string{"pending", "running", "stopping", "stopped"}},
			},
		})
		if err != nil {
			return false, err
		}
		for _, res := range out.Reservations {
			if len(res.Instances) > 0 {
				return true, nil
			}
		}
	}
	return false, nil
}

// deleteFSx deletes a filesystem. It does NOT set SkipFinalExport, so an attached
// export DRA flushes remaining changes to S3 on delete — never silently dropping
// un-exported data (#184). Idempotent on already-deleting/not-found.
func (r *reaper) deleteFSx(ctx context.Context, fsxClient fsxAPI, id string) error {
	_, err := fsxClient.DeleteFileSystem(ctx, &fsx.DeleteFileSystemInput{
		FileSystemId: aws.String(id),
	})
	if err != nil {
		if strings.Contains(err.Error(), "FileSystemNotFound") || strings.Contains(err.Error(), "BadRequest") {
			// Already gone / already deleting — idempotent success.
			return nil
		}
		return err
	}
	return nil
}

func fsxTagMap(tags []fsxtypes.Tag) map[string]string {
	m := make(map[string]string, len(tags))
	for _, t := range tags {
		m[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return m
}

// notifyFSx posts an FSx reap (or dry-run would-reap) to REAPER_NOTIFY_URL,
// mirroring notify() for instances. Best-effort.
func (r *reaper) notifyFSx(id, account, region, reason, deadline string, dryRun bool) {
	if r.notifyURL == "" {
		return
	}
	verb := "🪓 Reaped FSx"
	if dryRun {
		verb = "🔎 [dry-run] would reap FSx"
	}
	text := fmt.Sprintf("%s `%s` in %s/%s — %s expired (deadline %s), no live users",
		verb, id, account, region, reason, deadline)
	body, _ := json.Marshal(map[string]string{"text": text})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", r.notifyURL, bytes.NewReader(body))
	if err != nil {
		log.Printf("notifyFSx: build request: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		log.Printf("notifyFSx: post: %v", err)
		return
	}
	_ = resp.Body.Close()
}

// tryGracefulPreStop attempts to run the instance's --pre-stop hook via SSM
// RunCommand before the reaper hard-terminates it (#187). It exists for the case
// spored is dead/wedged and never ran pre-stop itself — when spored is healthy,
// the in-instance path already flushed and this is just a (harmless) no-op the
// reaper rarely reaches.
//
// It is STRICTLY best-effort and bounded: it skips silently unless the instance
// is running, has a pre-stop hook, and the account exposes an SSM client. Any
// error (not SSM-managed, command failed, timed out) is logged and swallowed —
// the caller terminates regardless, so the hard-deadline guarantee (#72) is
// never weakened by a graceful attempt.
func (r *reaper) tryGracefulPreStop(ctx context.Context, acct account, c candidate) {
	if c.preStop == "" || !c.running || acct.ssmFor == nil {
		return
	}

	// Bound the whole attempt: min(the hook's own timeout, the reaper's hard cap).
	wait := r.gracefulWait
	if c.preStopTimeout > 0 && c.preStopTimeout < wait {
		wait = c.preStopTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	command, err := buildPreStopCommand(c.preStop, c.localUsername)
	if err != nil {
		log.Printf("graceful pre-stop: %s has no usable %s tag (%v) — skipping the hook rather than "+
			"running it as root; terminating without flush",
			c.id, tagprefix.Tag("local-username"), err)
		return
	}

	ssmClient := acct.ssmFor(c.region)
	send, err := ssmClient.SendCommand(ctx, &ssm.SendCommandInput{
		InstanceIds:  []string{c.id},
		DocumentName: aws.String("AWS-RunShellScript"),
		Parameters: map[string][]string{
			"commands":         {command},
			"executionTimeout": {fmt.Sprintf("%d", int(wait.Seconds()))},
		},
	})
	if err != nil {
		// Most common: instance isn't SSM-managed (no agent / no role) →
		// InvalidInstanceId. Nothing we can do; terminate proceeds.
		log.Printf("graceful pre-stop: %s not reachable via SSM (%v) — terminating without flush", c.id, err)
		return
	}
	cmdID := aws.ToString(send.Command.CommandId)
	log.Printf("graceful pre-stop: running hook on %s (cmd %s, wait %s)", c.id, cmdID, wait)

	// Poll for terminal status, bounded by ctx.
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("graceful pre-stop: %s did not finish within %s — terminating anyway", c.id, wait)
			return
		case <-ticker.C:
			out, err := ssmClient.GetCommandInvocation(ctx, &ssm.GetCommandInvocationInput{
				CommandId:  aws.String(cmdID),
				InstanceId: aws.String(c.id),
			})
			if err != nil {
				continue // invocation may not be registered yet; keep polling until ctx expires
			}
			switch out.Status {
			case ssmtypes.CommandInvocationStatusSuccess:
				log.Printf("graceful pre-stop: hook succeeded on %s — terminating", c.id)
				return
			case ssmtypes.CommandInvocationStatusFailed,
				ssmtypes.CommandInvocationStatusCancelled,
				ssmtypes.CommandInvocationStatusTimedOut:
				log.Printf("graceful pre-stop: hook %s on %s — terminating anyway", out.Status, c.id)
				return
			}
		}
	}
}

// taskFlushWait bounds the reaper's task flush per instance: the hook's own
// 45 s cap (taskproto.FlushHookSeconds) plus SSM delivery and polling. A flush
// granted output seconds waits that grant and taskproto.FlushOutputsSlackSeconds
// longer (taskFlushBudget).
const taskFlushWait = 60 * time.Second

// The reaper's output grant (#1312). The reaper ends instances one after
// another inside one invocation (the function's Timeout, 900 s in
// template.yaml), so it grants far less than a task may declare (up to
// taskproto.MaxFlushOutputsSeconds): at most reaperFlushOutputsSeconds, and
// none once the invocation has less than reaperOutputsReserve left, so staging
// outputs never costs a later instance its terminate.
const (
	reaperFlushOutputsSeconds = 30
	reaperOutputsReserve      = 5 * time.Minute
)

// taskFlushBudget returns the output seconds the reaper grants a task flush
// and how long it waits for it, given the invocation's ctx.
func taskFlushBudget(ctx context.Context) (grant int, wait time.Duration) {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < reaperOutputsReserve {
		return 0, taskFlushWait
	}
	grant = reaperFlushOutputsSeconds
	return grant, taskFlushWait + time.Duration(grant+taskproto.FlushOutputsSlackSeconds)*time.Second
}

// tryTaskFlush runs a task instance's terminal-flush hook over SSM before the
// reaper terminates it (#1186), with the command `spawn terminate` sends
// (taskproto.FlushCommandWithOutputs) under the reaper's own output grant
// (taskFlushBudget, #1312). spored runs the hook itself on every exit it
// mediates; the reaper only reaches an instance whose spored did not end it,
// and before this a task reaped here left an empty results prefix.
//
// Only for a running instance tagged spawn:task-id. The tag is
// instance-writable, but that grants nothing: the command is a constant that
// runs /etc/spawn/task-flush.sh only if it is a root-owned, owner-writable
// regular file, so a forged tag runs spawn's own hook or nothing. Every
// failure (not SSM-managed, hook failed, timed out) is logged and swallowed;
// the terminate always follows.
func (r *reaper) tryTaskFlush(ctx context.Context, acct account, c candidate) {
	if c.taskID == "" || !c.running || acct.ssmFor == nil {
		return
	}
	grant, wait := taskFlushBudget(ctx)
	if grant == 0 {
		log.Printf("task flush: %s (task %s): the invocation is near its deadline, so no outputs are staged", c.id, c.taskID)
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	client := acct.ssmFor(c.region)
	send, err := client.SendCommand(ctx, &ssm.SendCommandInput{
		InstanceIds:  []string{c.id},
		DocumentName: aws.String("AWS-RunShellScript"),
		Parameters: map[string][]string{
			"commands":         {taskproto.FlushCommandWithOutputs(taskproto.ExitTTLExpired, grant)},
			"executionTimeout": {fmt.Sprintf("%d", int(wait.Seconds()))},
		},
	})
	if err != nil {
		log.Printf("task flush: %s (task %s) not reachable via SSM (%v) — terminating without flush", c.id, c.taskID, err)
		return
	}
	cmdID := aws.ToString(send.Command.CommandId)
	log.Printf("task flush: running the flush hook on %s (task %s, cmd %s)", c.id, c.taskID, cmdID)

	poll := r.taskFlushPoll
	if poll <= 0 {
		poll = 5 * time.Second
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("task flush: %s (task %s) did not finish within %s — terminating anyway", c.id, c.taskID, wait)
			return
		case <-ticker.C:
			out, err := client.GetCommandInvocation(ctx, &ssm.GetCommandInvocationInput{
				CommandId:  aws.String(cmdID),
				InstanceId: aws.String(c.id),
			})
			if err != nil {
				continue // the invocation may not be registered yet
			}
			switch out.Status {
			case ssmtypes.CommandInvocationStatusSuccess:
				log.Printf("task flush: %s (task %s) flushed — terminating", c.id, c.taskID)
				return
			case ssmtypes.CommandInvocationStatusFailed,
				ssmtypes.CommandInvocationStatusCancelled,
				ssmtypes.CommandInvocationStatusTimedOut:
				log.Printf("task flush: %s (task %s) %s (exit %d): %s — terminating anyway", c.id, c.taskID,
					out.Status, out.ResponseCode, strings.TrimSpace(aws.ToString(out.StandardErrorContent)))
				return
			}
		}
	}
}

// shellQuote single-quotes a string for safe embedding in `su - user -c '<cmd>'`,
// escaping any embedded single quotes.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// buildPreStopCommand renders the shell the reaper hands to SSM for an
// instance's --pre-stop hook, running it as the instance's own user (#63) to
// match what spored does in-instance. It returns an error — meaning "do not run
// the hook at all" — rather than falling back to root.
//
// Both inputs come from instance tags, and the spored instance role holds
// ec2:CreateTags on every instance carrying spawn:managed=true, so a spore can
// rewrite these tags on ANY spawn-managed instance in the account, not only its
// own. SSM runs AWS-RunShellScript as root. Two separate ways that used to become
// root execution on the victim (GHSA-8q3p-qcv8-2pr4):
//
//   - No username meant no `su` at all, so the hook ran as root. The guard was
//     `if localUsername != ""`, which made root the *default* for any instance
//     whose tag was missing — or deleted, which the same role can do. Refusing is
//     the fail-closed reading of #63 ("run the hook as this user"), and it cannot
//     weaken the hard-deadline guarantee (#72) because the caller terminates
//     either way. The only loss is the flush, which is already what happens when
//     the instance isn't SSM-managed.
//
//   - The username was spliced in unquoted while the hook body was quoted. su
//     takes its first non-option argument as the user, so `x -c 'id > /tmp/p' #`
//     supplied its own -c and ran as root instead of as the unprivileged user.
//
// Validate, then quote — the same order as pkg/launcher/bootstrap.go, and what
// pkg/agent/agent.go already does before handing a username to `su`. Validation
// is the load-bearing half: ValidateUsername admits only
// ^[a-z][a-z0-9_-]{0,31}$, which contains no shell metacharacter, so the quoting
// is belt-and-braces against the validator being loosened later.
func buildPreStopCommand(preStop, localUsername string) (string, error) {
	if err := security.ValidateUsername(localUsername); err != nil {
		return "", err
	}
	// ValidateUsername is about POSIX login syntax, so "root" satisfies it — and
	// `su - root` makes the privilege drop a no-op, which is the thing this
	// function exists to prevent. Caught by the gate, which was written from the
	// intent ("never as root") rather than from the code.
	if localUsername == "root" {
		return "", fmt.Errorf("refusing to run the pre-stop hook as %q: the point of the su is to "+
			"drop privilege", localUsername)
	}
	return fmt.Sprintf("su - %s -c %s", shellQuote(localUsername), shellQuote(preStop)), nil
}

func (r *reaper) terminate(ctx context.Context, acct account, c candidate) error {
	client := acct.ec2For(c.region)

	// Cancel the Spot request BEFORE the terminate (#922): terminating first
	// reopens a persistent request, and EC2 launches a replacement before a later
	// cancel could land. Best-effort, never blocking the reap (the hard-deadline
	// guarantee, #72): an instance past its deadline dies even if the cancel is
	// refused — which it is until the account's spawn-ttl-reaper-ec2 role carries
	// ec2:CancelSpotInstanceRequests. The failure is logged with the request id
	// so it can be cancelled by hand.
	if err := spotrequest.Cancel(ctx, client, c.spotRequestID); err != nil {
		log.Printf("account %s region %s: SPOT_CANCEL_FAILED %s request %s — a persistent request "+
			"will launch a replacement; cancel it by hand: %v", acct.label, c.region, c.id, c.spotRequestID, err)
	}

	_, err := client.TerminateInstances(ctx, &ec2.TerminateInstancesInput{
		InstanceIds: []string{c.id},
	})
	if err != nil {
		// Already gone is success (idempotent).
		if strings.Contains(err.Error(), "InvalidInstanceID.NotFound") {
			r.releaseLaunchElasticIPs(ctx, acct, c)
			return nil
		}
		return err
	}
	r.releaseLaunchElasticIPs(ctx, acct, c)
	return nil
}

// releaseLaunchElasticIPs releases the Elastic IP a multi-interface EFA launch
// allocated for an instance the reaper has just terminated (#661). The instance
// cannot: the reaper only reaches instances whose spored failed to end them.
//
// ReleaseAddress alone, as spored does: in a default VPC it disassociates too.
// In a nondefault VPC EC2 answers InUse until it deletes the primary interface,
// and the orphan sweep releases the address on a later cycle once it is
// unassociated. That leaves DisassociateAddress out of the reaper role, whose
// authorization also touches the network interface, which carries no
// spawn:managed tag for the tag rail to match.
//
// Best-effort and never an error: the terminate is what the hard deadline (#72)
// is about. Governed by REAPER_ELASTIC_IPS like the sweep (#1232): only `reap`
// releases here. In `report` (the default) nothing is released and nothing is
// logged at terminate time, because most terminated instances have no launch
// Elastic IP and finding out costs a describe; the sweep reports the address as
// WOULD release on a later cycle, once it is unassociated and past the grace.
// `off` skips it, for an account where someone else owns these addresses.
func (r *reaper) releaseLaunchElasticIPs(ctx context.Context, acct account, c candidate) {
	if acct.netFor == nil || r.elasticIPsReportOnly() {
		return
	}
	res, err := elasticip.ReleaseForInstance(ctx, acct.netFor(c.region), c.id)
	for _, a := range res.Released {
		log.Printf("RELEASED Elastic IP %s of terminated instance %s in %s/%s", a, c.id, acct.label, c.region)
	}
	for _, a := range res.InUse {
		log.Printf("Elastic IP %s of terminated instance %s in %s/%s is still associated; the net-resources sweep releases it once EC2 detaches it",
			a, c.id, acct.label, c.region)
	}
	if err != nil {
		log.Printf("account %s region %s: release Elastic IP of %s: %v (the net-resources sweep retries)", acct.label, c.region, c.id, err)
	}
}

// deleteDNS removes the Route53 records the instance registered, since spored's
// graceful DeleteDNS never ran (the reaper only fires when spored failed) (#247).
// It deletes the canonical A-record {dns-name}.{account-base36}.{domain} and, if
// the instance carried the #121 friendly-name alias, the CNAME
// {dns-name}.{account-name}.{domain}. The zone is in the reaper's own account, so
// it uses r.route53Client (base creds), NOT the per-instance cross-account role.
//
// Strictly best-effort: a disabled/zoneless reaper, an instance that registered
// no DNS, a missing record, or a Route53 error are all logged and skipped — DNS
// cleanup must never block or fail a reap (the hard-deadline guarantee, #72).
func (r *reaper) deleteDNS(ctx context.Context, c candidate) {
	if r.route53Client == nil {
		return // teardown disabled
	}
	// The zone the instance registered in (#1065): its spawn:dns-domain, else the
	// primary. One this reaper does not cover is reported, not guessed at.
	z, ok := r.zoneFor(c.dnsDomain)
	if !ok {
		if c.dnsName != "" {
			log.Printf("DNS teardown: %s registered in %s, which this reaper does not cover — add its zone to REAPER_DNS_EXTRA_ZONE_IDS", c.id, c.dnsDomain)
		}
		return
	}
	r = r.inZone(z)
	records := dnsRecordsToDelete(c, r.dnsDomain)
	if records == nil && c.dnsName != "" && c.accountBase36 == "" {
		log.Printf("DNS teardown: %s has spawn:dns-name=%q but no spawn:account-base36 tag — skipping", c.id, c.dnsName)
		return
	}
	for _, rec := range records {
		r.deleteRecord(ctx, rec.fqdn, rec.rrType)
	}
}

// dnsRecord is a single Route53 record the reaper will delete for a candidate.
type dnsRecord struct {
	fqdn   string
	rrType r53types.RRType
}

// dnsRecordsToDelete computes the Route53 records a reaped instance registered,
// from its tags (#247) — pure, so it's unit-tested without AWS. Returns nil when
// the instance registered no DNS (no spawn:dns-name) or lacks the account-base36
// needed to build the canonical FQDN. The canonical A-record is
// {dns-name}.{account-base36}.{domain}; if the instance also carried the #121
// friendly-name alias (spawn:account-name), its CNAME
// {dns-name}.{account-name}.{domain} is included too.
func dnsRecordsToDelete(c candidate, domain string) []dnsRecord {
	if c.dnsName == "" || c.accountBase36 == "" || domain == "" {
		return nil
	}
	canonical := fmt.Sprintf("%s.%s.%s", c.dnsName, c.accountBase36, domain)
	recs := []dnsRecord{
		{fqdn: canonical, rrType: r53types.RRTypeA},
		// The record's ownership marker (lambda/dns-updater ownership.go), which
		// the updater deletes with the record and so must the reaper. Absent
		// for a record written before ownership, which deleteRecord skips.
		{fqdn: dns.OwnerName(canonical), rrType: r53types.RRTypeTxt},
	}
	if c.accountName != "" {
		recs = append(recs, dnsRecord{
			fqdn:   fmt.Sprintf("%s.%s.%s", c.dnsName, c.accountName, domain),
			rrType: r53types.RRTypeCname,
		})
	}
	return recs
}

// deleteRecord deletes a single Route53 record set by name+type. It must first
// read the existing record set (Route53 DELETE requires the exact current
// rdata/TTL), so a missing record is a clean no-op. Best-effort + dry-run aware.
func (r *reaper) deleteRecord(ctx context.Context, fqdn string, rrType r53types.RRType) {
	if r.dryRun {
		log.Printf("WOULD delete DNS %s record %s", rrType, fqdn)
		return
	}
	out, err := r.route53Client.ListResourceRecordSets(ctx, &route53.ListResourceRecordSetsInput{
		HostedZoneId:    aws.String(r.dnsZoneID),
		StartRecordName: aws.String(fqdn),
		StartRecordType: rrType,
		MaxItems:        aws.Int32(1),
	})
	if err != nil {
		log.Printf("DNS teardown: list %s %s failed: %v", rrType, fqdn, err)
		return
	}
	var rec *r53types.ResourceRecordSet
	for i := range out.ResourceRecordSets {
		rs := out.ResourceRecordSets[i]
		if strings.TrimSuffix(aws.ToString(rs.Name), ".") == fqdn && rs.Type == rrType {
			rec = &rs
			break
		}
	}
	if rec == nil {
		return // already gone — fine
	}
	if _, err := r.route53Client.ChangeResourceRecordSets(ctx, &route53.ChangeResourceRecordSetsInput{
		HostedZoneId: aws.String(r.dnsZoneID),
		ChangeBatch: &r53types.ChangeBatch{
			Comment: aws.String("ttl-reaper: instance reaped (#247)"),
			Changes: []r53types.Change{
				{Action: r53types.ChangeActionDelete, ResourceRecordSet: rec},
			},
		},
	}); err != nil {
		log.Printf("DNS teardown: delete %s %s failed: %v", rrType, fqdn, err)
		return
	}
	log.Printf("DNS teardown: deleted %s record %s", rrType, fqdn)
}

// sweepAccountDNS reconciles the account's {base36}.{domain} A-records against the
// set of live instance public IPs and deletes any A-record whose IP has no live
// owner (#438). It's the record-driven complement to the instance-driven #247
// teardown: #247 can only delete a record while the instance is still visible via
// DescribeInstances, so a record orphaned by an abrupt exit (crash / out-of-band
// terminate / fast spot reclaim) that has since aged out of the EC2 API is
// unreachable by #247 — this catches it.
//
// Safety: strictly opt-in (REAPER_DNS_SWEEP), dry-run aware, and it aborts without
// deleting anything if the live-IP scan errored (a partial live set could delete a
// healthy record). It only touches the exact {base36}.{domain} A-records, never the
// #121 friendly CNAMEs (those alias the A-record and are torn down with it by #247;
// a CNAME carries no IP to reconcile).
func (r *reaper) sweepAccountDNS(ctx context.Context, acct account, sum *Summary) {
	if r.route53Client == nil || acct.accountID == "" {
		if acct.accountID == "" {
			log.Printf("DNS sweep: account %s has no resolved account ID — skipping", acct.label)
		}
		return
	}
	subdomain := dns.EncodeAccountID(acct.accountID) + "." + r.dnsDomain

	// Build the live public-IP set across all regions. If ANY region errors we
	// abort the sweep for this account — deleting against an incomplete live set
	// could remove a healthy instance's record.
	live := map[string]bool{}
	for _, region := range r.regions {
		ips, err := r.liveInstanceIPs(ctx, acct, region)
		if err != nil {
			log.Printf("DNS sweep: account %s region %s live-IP scan failed: %v — aborting sweep for this account", acct.label, region, err)
			return
		}
		for _, ip := range ips {
			live[ip] = true
		}
	}

	// List the account's A-records and find the orphans.
	records, err := r.listAccountARecords(ctx, subdomain)
	if err != nil {
		log.Printf("DNS sweep: account %s list records under %s failed: %v", acct.label, subdomain, err)
		return
	}
	sum.DNSScanned += len(records)
	orphans := orphanedRecords(records, live)

	for _, o := range orphans {
		if r.dryRun {
			log.Printf("DNS sweep: WOULD delete orphaned A-record %s -> %s (no live instance)", o.fqdn, o.ip)
			sum.DNSReaped++
			continue
		}
		r.deleteRecord(ctx, o.fqdn, r53types.RRTypeA)
		log.Printf("DNS sweep: deleted orphaned A-record %s -> %s (no live instance)", o.fqdn, o.ip)
		sum.DNSReaped++
	}
}

// aRecord is a Route53 A-record observed during the sweep: its FQDN and the single
// IPv4 address it points at.
type aRecord struct {
	fqdn string
	ip   string
}

// orphanedRecords returns the A-records whose IP is not in the live set — pure, so
// the reconciliation logic is unit-tested without AWS. A record with no resource
// values (shouldn't happen for an A-record) is treated as orphaned.
func orphanedRecords(records []aRecord, live map[string]bool) []aRecord {
	var orphans []aRecord
	for _, rec := range records {
		if !live[rec.ip] {
			orphans = append(orphans, rec)
		}
	}
	return orphans
}

// liveInstanceIPs returns the public IPv4 addresses of all spawn-managed instances
// in one account+region that currently HOLD an IP (running or pending). A stopped
// instance has no public IP and its record was already released by AWS, so it need
// not be represented. Errors propagate so the caller can abort the sweep.
func (r *reaper) liveInstanceIPs(ctx context.Context, acct account, region string) ([]string, error) {
	client := acct.ec2For(region)
	var ips []string
	paginator := ec2.NewDescribeInstancesPaginator(client, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String(tagprefix.FilterTag("managed")), Values: []string{"true"}},
			{Name: aws.String("instance-state-name"), Values: []string{"pending", "running"}},
		},
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("describe instances: %w", err)
		}
		for _, res := range page.Reservations {
			for _, inst := range res.Instances {
				if ip := aws.ToString(inst.PublicIpAddress); ip != "" {
					ips = append(ips, ip)
				}
			}
		}
	}
	return ips, nil
}

// listAccountARecords lists every A-record under the account's {base36}.{domain}
// subdomain, returning each record's FQDN and its (first) IP. Paginates the whole
// zone and filters by the subdomain suffix — Route53 has no per-subdomain list, so
// we walk and match. Best-effort per record: an A-record with no values is skipped.
func (r *reaper) listAccountARecords(ctx context.Context, subdomain string) ([]aRecord, error) {
	var out []aRecord
	suffix := "." + subdomain
	input := &route53.ListResourceRecordSetsInput{HostedZoneId: aws.String(r.dnsZoneID)}
	for {
		page, err := r.route53Client.ListResourceRecordSets(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("list records: %w", err)
		}
		for i := range page.ResourceRecordSets {
			if rec, ok := sweepableRecord(page.ResourceRecordSets[i], subdomain, suffix); ok {
				out = append(out, rec)
			}
		}
		if page.IsTruncated {
			input.StartRecordName = page.NextRecordName
			input.StartRecordType = page.NextRecordType
			input.StartRecordIdentifier = page.NextRecordIdentifier
			continue
		}
		break
	}
	return out, nil
}

// sweepableRecord decides whether one Route53 record set is in scope for the #438
// sweep, and if so extracts the (fqdn, ip) the reconciliation keys off. Pure, so
// the in-scope rules — the only thing standing between the sweep and deleting a
// record it has no business touching — are unit-testable without AWS.
//
// In scope: a plain A-record strictly BELOW the account subdomain. Everything else
// is skipped: other types (the #121 friendly CNAMEs carry no IP to reconcile and
// are torn down with their A-record by #247), the subdomain apex itself, records
// under a different account's subdomain, and alias A-records (which point at an AWS
// resource, not a literal IP — e.g. the zone's CloudFront/API Gateway aliases).
func sweepableRecord(rs r53types.ResourceRecordSet, subdomain, suffix string) (aRecord, bool) {
	if rs.Type != r53types.RRTypeA {
		return aRecord{}, false
	}
	name := strings.TrimSuffix(aws.ToString(rs.Name), ".")
	if !strings.HasSuffix(name, suffix) || name == subdomain {
		return aRecord{}, false
	}
	if len(rs.ResourceRecords) == 0 {
		return aRecord{}, false
	}
	return aRecord{fqdn: name, ip: aws.ToString(rs.ResourceRecords[0].Value)}, true
}

// reportUnmanagedSubdomains walks the hosted zone once and reports account
// subdomains that belong to accounts this reaper has no credentials for (#457),
// annotating each with the portal registry's lifecycle verdict (#466).
//
// The hazard it surfaces is real: a released public IP returns to the EC2 pool, so
// an abandoned A-record eventually resolves to an unrelated instance.
//
// The original #458 version deleted nothing, because an unmanaged subdomain is
// ambiguous — an account that uninstalled and left records, or an account still in
// active use that nobody added to REAPER_ROLE_ARNS — and we could not tell the two
// apart *precisely because we lack the credentials*: DescribeInstances is how
// emptiness is proven. The portal's account-prober holds credentials the registry
// knows about and does prove it, so for a registered account the ambiguity is now
// resolvable and accountlifecycle.DNSExpiryEligible is the answer (see expiry.go).
//
// The verdict is ALWAYS reported. Acting on it requires REAPER_DNS_EXPIRE on top of
// the sweep's own opt-in, because spored registers DNS once at boot — a wrongly
// deleted record never self-heals.
func (r *reaper) reportUnmanagedSubdomains(ctx context.Context, sum *Summary, now time.Time) {
	if r.dnsZoneID == "" || r.dnsDomain == "" {
		return
	}
	managed := make(map[string]bool, len(r.accounts))
	for _, acct := range r.accounts {
		if acct.accountID != "" {
			managed[acct.accountID] = true
		}
	}
	// With no resolved account IDs we cannot diff — every subdomain would look
	// unmanaged. Stay quiet rather than cry wolf about the whole zone.
	if len(managed) == 0 {
		log.Printf("unmanaged-subdomain report: no resolved account IDs — skipping")
		return
	}

	names, err := r.listZoneRecordNames(ctx)
	if err != nil {
		log.Printf("unmanaged-subdomain report: list zone failed: %v", err)
		sum.Errors++
		return
	}

	// Read the registry ONCE for the whole walk, not per subdomain. registryOK is
	// false when we have no verdicts to work from at all, which is reported at the
	// end — a quiet fallback to the old report would look like the expiry feature
	// simply found nothing eligible.
	rows, registryOK := r.loadRegistry(ctx, sum)

	for _, u := range unmanagedSubdomains(names, r.dnsDomain, managed) {
		sum.DNSUnmanagedSubdomains++
		sum.DNSUnmanagedRecords += u.records

		v := classifySubdomain(u.accountID, rows, now)
		if v.eligible {
			sum.DNSExpiryEligible++
		} else {
			sum.DNSExpiryIneligible++
		}

		if authorizeExpiry(v, registryOK, r.expireDNS) == actionExpire {
			log.Printf("EXPIRING subdomain %s (account %s) — %d record(s); %s (#466)",
				u.subdomain, u.accountID, u.records, v.detail)
			r.expireSubdomain(ctx, u, sum)
			continue
		}
		hint := ""
		if v.eligible && !r.expireDNS {
			hint = "; set REAPER_DNS_EXPIRE=true to act (#466)"
		}
		log.Printf("UNMANAGED subdomain %s (account %s) — %d record(s); %s%s (#457)",
			u.subdomain, u.accountID, u.records, v.detail, hint)
	}

	if !registryOK && sum.DNSUnmanagedSubdomains > 0 {
		log.Printf("unmanaged-subdomain report: no registry verdicts available for %d subdomain(s) — nothing was deleted (#466)",
			sum.DNSUnmanagedSubdomains)
	}
}

// registryStatusFunc returns a lookup from account ID to the portal registry's
// lifecycle status, for annotating a denied-account log line with a second
// opinion. Returns nil when there is no registry configured or it cannot be read,
// and reportOutcomes then simply says nothing about it.
//
// CORROBORATION ONLY, and structurally incapable of gating anything: the returned
// closure produces a string for a log line and nothing else. That is not fussiness
// about layering — the registry describes a DIFFERENT ROLE. REAPER_ROLE_ARNS holds
// spawn-ttl-reaper-ec2, which trusts this Lambda and is deployed by hand;
// the registry's rows describe spore-portal-onboard, which trusts
// portal-phone-home and is created by onboarding. Either can be healthy while the
// other is broken, in both directions. So "the registry says unreachable" is a
// second opinion about a different door: worth printing next to the denial,
// never worth believing over our own AccessDenied.
//
// Note this is read once per run, after the scan loop, so a run where no account
// was denied does not pay for the Scan at all.
func (r *reaper) registryStatusFunc(ctx context.Context, sum *Summary) func(string) string {
	if r.registry == nil {
		return nil
	}
	var (
		loaded bool
		rows   map[string]accountlifecycle.Account
		ok     bool
	)
	return func(accountID string) string {
		if !loaded {
			rows, ok = r.loadRegistry(ctx, sum)
			loaded = true
		}
		if !ok {
			return ""
		}
		acct, found := rows[accountID]
		if !found {
			// Presence is checked explicitly rather than reading the zero value's
			// status: an absent row means "the prober has no opinion", and rendering
			// that as some default status would fabricate a second opinion that nobody
			// actually holds.
			return ""
		}
		return acct.AccountStatus()
	}
}

// loadRegistry reads the portal account registry into a map keyed by account ID.
// The bool is whether we have usable verdicts; on false the map is nil, and
// classifySubdomain then treats every account as unregistered, so nothing is
// eligible and nothing is deleted.
//
// A registry with zero rows returns false too. It is indistinguishable from a
// truncated Scan for our purposes, and either way there is no verdict to act on —
// the distinction only matters for whether we say so out loud, which we do.
func (r *reaper) loadRegistry(ctx context.Context, sum *Summary) (map[string]accountlifecycle.Account, bool) {
	if r.registry == nil {
		return nil, false
	}
	accts, err := r.registry.ListAccounts(ctx)
	if err != nil {
		// An error is NOT "no accounts are eligible". Count it so a registry that
		// has been unreadable for weeks is visible, and fall back to report-only.
		log.Printf("unmanaged-subdomain report: read portal registry failed: %v — reporting without verdicts", err)
		sum.Errors++
		return nil, false
	}
	if len(accts) == 0 {
		return nil, false
	}
	rows := make(map[string]accountlifecycle.Account, len(accts))
	for _, a := range accts {
		rows[a.AccountID] = a
	}
	return rows, true
}

// expireSubdomain deletes the A-records under one unmanaged subdomain whose account
// the registry has proven eligible. A-records only, mirroring the sweep: the #121
// friendly CNAMEs alias the A-record and carry no IP, and leaving a dangling CNAME
// resolves to nothing, whereas leaving the A-record resolves to a stranger's IP.
func (r *reaper) expireSubdomain(ctx context.Context, u unmanagedSubdomain, sum *Summary) {
	records, err := r.listAccountARecords(ctx, u.subdomain)
	if err != nil {
		log.Printf("DNS expiry: list records under %s failed: %v", u.subdomain, err)
		sum.Errors++
		return
	}
	for _, rec := range records {
		if r.dryRun {
			log.Printf("DNS expiry: WOULD delete A-record %s -> %s (account eligible for expiry)", rec.fqdn, rec.ip)
			sum.DNSExpiredRecords++
			continue
		}
		r.deleteRecord(ctx, rec.fqdn, r53types.RRTypeA)
		log.Printf("DNS expiry: deleted A-record %s -> %s (account eligible for expiry)", rec.fqdn, rec.ip)
		sum.DNSExpiredRecords++
	}
}

// unmanagedSubdomain is one account subdomain in the zone with no credentials.
type unmanagedSubdomain struct {
	subdomain string // e.g. "4zlw3a1t.spore.host"
	accountID string // decoded, e.g. "390967728545"
	records   int    // record sets at or below it
}

// unmanagedSubdomains groups zone record names by their account subdomain and
// returns those whose decoded account is absent from managed. Pure, so the
// classification — which decides what gets reported as abandoned — is testable
// without AWS. Results are sorted for stable, diffable log output.
func unmanagedSubdomains(names []string, domain string, managed map[string]bool) []unmanagedSubdomain {
	suffix := "." + domain
	counts := map[string]int{}
	accounts := map[string]string{}

	for _, raw := range names {
		// Strip the trailing dot FIRST, then require the domain suffix. Testing
		// suffix presence explicitly (rather than comparing pre/post TrimSuffix)
		// is what actually excludes names outside the zone's domain — e.g.
		// box.4zlw3a1t.example.com, whose account label would otherwise be read
		// as one of ours.
		fqdn := strings.TrimSuffix(raw, ".")
		if !strings.HasSuffix(fqdn, suffix) {
			continue // not under the domain (this also drops the apex itself)
		}
		name := strings.TrimSuffix(fqdn, suffix)
		if name == "" {
			continue
		}
		// The account label is the LAST label before the domain, so this also
		// counts records nested deeper than one level.
		label := name
		if i := strings.LastIndex(name, "."); i >= 0 {
			label = name[i+1:]
		}
		acctID, ok := dns.DecodeAccountID(label)
		if !ok || managed[acctID] {
			continue
		}
		sub := label + suffix
		counts[sub]++
		accounts[sub] = acctID
	}

	out := make([]unmanagedSubdomain, 0, len(counts))
	for sub, n := range counts {
		out = append(out, unmanagedSubdomain{subdomain: sub, accountID: accounts[sub], records: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].subdomain < out[j].subdomain })
	return out
}

// listZoneRecordNames returns every record-set name in the zone, paginated. Names
// only: the report keys off subdomain ownership, never record contents.
func (r *reaper) listZoneRecordNames(ctx context.Context) ([]string, error) {
	var out []string
	input := &route53.ListResourceRecordSetsInput{HostedZoneId: aws.String(r.dnsZoneID)}
	for {
		page, err := r.route53Client.ListResourceRecordSets(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("list records: %w", err)
		}
		for i := range page.ResourceRecordSets {
			out = append(out, aws.ToString(page.ResourceRecordSets[i].Name))
		}
		if page.IsTruncated {
			input.StartRecordName = page.NextRecordName
			input.StartRecordType = page.NextRecordType
			input.StartRecordIdentifier = page.NextRecordIdentifier
			continue
		}
		break
	}
	return out, nil
}

// notify posts a plain Slack-incoming-webhook payload ({"text":...}) to
// REAPER_NOTIFY_URL. Unlike the in-instance notifier, this needs no IMDS
// identity document, so it works from Lambda. Best-effort; never blocks a reap.
func (r *reaper) notify(c candidate, dryRun bool) {
	if r.notifyURL == "" {
		return
	}
	verb := "🪓 Reaped"
	if dryRun {
		verb = "🔎 [dry-run] would reap"
	}
	text := fmt.Sprintf("%s spore `%s` (%s) in %s/%s — %s expired, age %s (deadline %s)",
		verb, c.name, c.id, c.account, c.region, c.reason, c.age.Round(time.Minute), c.deadline)

	body, _ := json.Marshal(map[string]string{"text": text})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", r.notifyURL, bytes.NewReader(body))
	if err != nil {
		log.Printf("notify: build request: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		log.Printf("notify: post: %v", err)
		return
	}
	_ = resp.Body.Close()
}

func tagMap(tags []ec2types.Tag) map[string]string {
	m := make(map[string]string, len(tags))
	for _, t := range tags {
		m[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return m
}

// launchTime prefers the spawn:launch-time tag (RFC3339, anchored at launch and
// stable across stop/start) and falls back to the EC2 API LaunchTime, which is
// reset on each start and so is only a loose lower bound.
// ttlFallbackDeadline is spawn:launch-time (else EC2 LaunchTime) + spawn:ttl,
// the deadline spored synthesizes for an instance without spawn:ttl-deadline
// (pkg/agent.NewAgent). ok is false when there is no positive spawn:ttl —
// "0" is how `spored config set ttl 0` disables the TTL — or no launch time.
func ttlFallbackDeadline(tags map[string]string, apiLaunch *time.Time) (time.Time, bool) {
	raw := tags[tagprefix.Tag("ttl")]
	if raw == "" {
		return time.Time{}, false
	}
	d, err := ttlpkg.ParseDuration(raw)
	if err != nil || d <= 0 {
		return time.Time{}, false
	}
	launch := launchTime(tags[tagprefix.Tag("launch-time")], apiLaunch)
	if launch.IsZero() {
		return time.Time{}, false
	}
	return launch.Add(d), true
}

// launchTime is the earlier of a resource's launch-time tag and the time AWS
// reports, whichever are present.
//
// The earlier, not the tag first (GHSA-c93q-4jh7-6pvj). The tag used to win
// outright, and the max-age ceiling is the control that contains a tampered
// deadline, so an instance that rewrote its own spawn:launch-time to "now" every
// day was never older than the ceiling. The instance role now cannot write the
// tag (reaperControlTagKeys in pkg/aws/iam.go), but the reaper must not depend on
// that alone: the role may be one an older spawn created, or one a user wrote.
//
// Why not AWS's time alone: EC2 LaunchTime is the most recent START, so an
// idle-stopped instance that was started again would look new. The tag, set
// once by the CLI at launch, is the earlier of the two in that case. Taking the
// minimum keeps the legitimate case and makes a forged later value harmless.
func launchTime(tagVal string, apiLaunch *time.Time) time.Time {
	// The rule lives in pkg/ttl so the CLI's displays (spawn status/list/cost)
	// measure age from the same instant this reaper enforces against (#1029).
	var api time.Time
	if apiLaunch != nil {
		api = *apiLaunch
	}
	return ttlpkg.LaunchAnchor(tagVal, api)
}

func main() {
	configure()
	lambda.Start(handler)
}

// netSweepModesFromEnv resolves REAPER_NET_RESOURCES and REAPER_ELASTIC_IPS.
// Together, because an unset REAPER_ELASTIC_IPS follows the resolved
// REAPER_NET_RESOURCES (off stays off), as it did before #1232 gave the Elastic
// IP sweep its own switch. A separate function so that wiring is testable.
func netSweepModesFromEnv() (netResources, elasticIPs string) {
	netResources = parseNetResources(os.Getenv("REAPER_NET_RESOURCES"))
	return netResources, parseElasticIPs(os.Getenv("REAPER_ELASTIC_IPS"), netResources)
}
