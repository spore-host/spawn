// Package lifecyclemark is spawn's creator half of the shared-account lease
// (github.com/spore-host/libs/lifecycle, spawn#1654, part of the
// leave-no-trace epic spore-host/spore-host#752).
//
// Every spawn path that creates something an idle teardown could later delete
// (an instance, a security group, a key pair, a placement group, an Elastic
// IP, an IAM role, instance profile or managed policy, a bucket, a pool queue,
// an FSx filesystem) calls Mark first, in the account it creates in, with the
// region it creates in, or ScopeGlobal for IAM. A launch marks ScopeGlobal
// too whenever its instance runs on spawn's IAM, created or reused
// (LaunchScopes, spawn#1743). Mark is lifecycle.MarkActive:
// it records spawn ACTIVE in that scope's item of the spore-host-lifecycle
// table, after any teardown that holds the lease has finished or given it up
// (it waits for one, up to lifecycle's 10 minutes), and takes over a lease
// whose holder has gone. internal/iamcoverage holds every creating path to
// it (TestEveryCreatorMarksTheLease), and every launch and IAM create to a
// mark that includes ScopeGlobal (TestEveryLaunchMarksTheGlobalLease).
//
// # A pulse, not a mark that ends (spawn#1705)
//
// MarkActive is activity with no end of its own (libs v0.57.0 stamps it as
// pulseAt). Readers judge it by the timed rules (lifecycle InUse and
// IdleSince, pkg/leasejudge): the scope is in use for their mark bound (an
// hour) after the pulse and idle from then, so no teardown claims it until a
// grace (24 h by default) after that. It also removes idleSince, which older
// readers (libs v0.55.0) start the grace from. lifecycle's Mark and MarkDone
// end a creator's activity precisely; spawn does not use them: its creates are
// fire-and-forget calls in a short-lived process, which the resources they
// make (instances, queues, filesystems) outlive as activity the reaper sees,
// and a mark never ended (a process killed, a Ctrl-C) ages out after the same
// hour a pulse does. spawn-ts marks with MarkActive too.
//
// # A launch fails because of the lease only while a teardown runs
//
// Mark fails (returns an error) in one case only: a teardown is running in a
// scope it marks. One holds the scope's lease, or is deleting its table, all
// through lifecycle's 10 minute wait (ErrTeardownRunning). The caller must
// then not create: the teardown may delete what it creates (spawn#1726).
// Every caller returns the error, and internal/iamcoverage holds each call
// to it (TestEveryMarkFailsItsCreate).
//
// A scope whose wait ran out on a teardown is not waited for again in the
// same process. A later Mark of it, by the same credentials, does not wait
// for a teardown: it fails at once with the same error while a teardown
// still holds the lease or is deleting the table. Anything else marks as
// usual, waits included: a table the finished teardown deleted is created
// again and waited for, and a write conflict is retried. Any other failure is
// logged and returns nil, as below. So one process waits for a teardown at
// most once per scope, and what its caller checked after the first mark
// stays current through the later ones.
//
// A mark that waited for a teardown and then marked (the teardown finished,
// or gave the lease up) returns nil, as any mark does. The teardown may have
// deleted what it covers while spawn waited, so TeardownWaitedOut tells a
// caller that one was: a launch that reuses spawn's instance profile checks
// the profile is still there before it runs the instance (spawn#1754).
//
// Whatever else goes wrong (the caller's identity may not read or write the
// table, DynamoDB is throttling or cannot be reached, the wait ran out on
// something else), Mark returns nil and prints nothing a user sees. It writes a line to spawn's
// diagnostic log (~/.spawn/spawn.log, and stderr with --verbose: the
// standard log package, which cmd routes there) and the launch goes on.
// One line per credentials, kind of failure and table, each worded for what
// it means (failureLine): a refusal, credentials AWS rejects, a teardown
// holding the lease (named, with its heartbeat), the table being deleted, a
// wait that ran out, or anything else; a later failure of another kind, or
// of another table, is never silent. A user whose IAM
// lacks the lease actions is the normal case today, and every CLI
// invocation is a new process, so even a once-per-process warning would be
// a warning on every launch. `spawn doctor` reports it instead ("idle
// teardown", Probe). An identity refused one region's table is not asked
// about that table again in the same process, so a pool of a hundred
// workers waits for the lease at most once; a refusal of one table (an SCP
// that denies us-east-1, say) does not stop the marks in another
// (spawn#1672). A refusal is the identity's: it is kept by credentials and
// table, as a mark is cached, so one identity's refusal never stops another
// identity's marks in the same process (the CLI's credentials and a member
// account's, say; spawn#1682). Credentials AWS rejects outright (an expired
// session, or a request not signed as their key signs:
// partitionWideRejections) are not asked about again at any table of that
// partition, which would reject them as well. Credentials one region does not
// know (regionRejections: an opt-in region the account has not enabled, a
// global-STS session token in an opt-in region, another partition's keys) are
// refused by that table alone, as a refusal is: they may work in every other
// region. A table it could not reach is not asked about again for
// unreachableFor (below). What a user does see is
// a long wait, and its end: when a teardown really holds the lease, a mark
// waits (up to lifecycle's 10 minutes), after waitNotice it says why on
// stderr, and if the teardown still holds it then, the command fails with
// ErrTeardownRunning.
//
// Each call to a table is bounded by callTimeout, and a table that could
// not be reached in it, or at all (a dial or DNS failure), is not asked
// about again for unreachableFor (spawn#1743). Unlike a refusal, which is
// the identity's IAM and lasts the process, that may pass: a long-lived
// process (an MCP server, an embedding of pkg/launcher) tries the table
// again once the window is over, so one passing blip does not leave every
// later launch unfenced until it restarts. A launch marks the global
// scope's table in ControlRegion from any region, and a host with no route
// there (a nested spore's head on a private subnet with only its own
// region's endpoints) would otherwise wait the SDK's three attempts at its
// 30 s dial timeout, about a minute and a half, at every launch. The
// teardown wait is not bounded by it: that is lifecycle's polling between
// calls, each of which is.
//
// Nothing is marked in spore.host's own infra account
// (footprintspawn.InfraAccountID): no idle teardown ever runs there (the
// reaper's GuardTeardown refuses it), and a mark would only leave a lifecycle
// table beside the live service. `spawn pipeline launch` and the schedule
// paths create there.
//
// The idle teardown (the TTL reaper's account-idle sweep) only claims a
// scope whose item a creator has marked at least once (lifecycle.Item.Epoch
// > 0), so a scope no creator could ever mark is "lease unavailable" and not
// torn down for idleness. But one mark is enough, and a launch by a user who
// cannot mark is not fenced by the lease in a scope someone else marked. An
// administrator's `spawn setup-account` marks the global scope, so the global
// scope of an account set up with it is judged on its own item, whichever
// regions are marked (spawn#1743), even when none of its users can mark:
// their launches are then not fenced against its teardown. What protects
// them is that a launch is a live spawn instance from the moment its
// RunInstances returns, which the global verdict counts in every enabled
// region, the re-check after the claim sees, and the deleter reads again
// right before it deletes each instance profile, role or pool queue
// (pkg/teardown); what lands in a region after that last read covered it and
// before the delete is not seen. `spawn setup-account` provisions these
// actions as the customer-managed policy UserPolicy (spawn#1666), and `spawn
// doctor` tells a user without them to have it attached; an account is
// lease-enabled for the users an administrator attaches it to.
//
// Outside the aws partition (GovCloud, China, the ISO partitions) ScopeGlobal
// is not marked: its table is in ControlRegion, which those credentials
// cannot reach (GlobalReachable). The partition is read from the caller's
// ARN when it is known, else from the config's region, else from the
// regional scopes of the same mark; only when none of them says is the
// global scope tried. The ARN comes first because it is the credentials'
// own: a config's region may be a default the caller set for signing
// (cmd/sweep_role.go sets us-east-1 for IAM), which says nothing of them
// (spawn#1682). It is known only when sts:GetCallerIdentity answered, asked
// with the config as it is, or an earlier mark of the same credentials in
// this process cached it: us-east-1's STS does not know GovCloud keys, so
// with a us-east-1 config and nothing cached the config's region rules and
// the global scope is tried. Its table then answers UnrecognizedClient, a
// rejection by that table alone (regionRejections), and GovCloud is marked
// as before. Regional scopes are marked as anywhere else.
package lifecyclemark

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/spore-host/libs/lifecycle"
	"github.com/spore-host/libs/tags"

	"github.com/spore-host/spawn/pkg/footprintspawn"
)

// Tool is the tool spawn marks.
const Tool = tags.ToolSpawn

// ControlRegion is the region whose lifecycle table holds ScopeGlobal's item:
// spawn's account-wide resources (IAM). calque's lease defaults to the same
// region (its --lease-region), and the reaper reads it from here. It is in the
// aws partition: credentials for another partition cannot reach it
// (GlobalReachable).
const ControlRegion = "us-east-1"

// awsPartitionRegion is the aws partition's region pattern, as the SDK's
// endpoint rules give it (internal/endpoints/awsrulesfn, partition "aws").
// GovCloud (us-gov-*), China (cn-*), the ISO partitions and the European
// Sovereign Cloud do not match.
var awsPartitionRegion = regexp.MustCompile(`^(us|eu|ap|sa|ca|me|af|il|mx)-\w+-\d+$`)

// GlobalReachable reports whether credentials used in region can reach
// ControlRegion's table, which holds ScopeGlobal: whether region is in the aws
// partition. An empty region says nothing about the partition and counts as
// reachable; Mark looks further (globalReachable). Outside the aws partition
// Mark does not mark ScopeGlobal (spawn#1672): the call could only be refused.
func GlobalReachable(region string) bool {
	return region == "" || awsPartitionRegion.MatchString(region)
}

// globalReachable decides, for one mark, whether ScopeGlobal's table can be
// reached: from the caller's ARN partition when it is known, else from
// cfgRegion when it is set, else from the mark's regional scopes (a GovCloud
// user with no default region still marks a us-gov-* region). The ARN is the
// credentials' own, when the caller resolved it (marker.caller); cfgRegion
// may be a default a caller set to sign with (spawn#1682). With none of them
// it is tried: a refusal, or a region's rejection of the credentials
// (another partition's keys), then refuses only ControlRegion's table, and
// an outright rejection only the aws partition's tables.
func globalReachable(cfgRegion string, scopes []string, arnPartition string) bool {
	if arnPartition != "" {
		return arnPartition == "aws"
	}
	if cfgRegion != "" {
		return GlobalReachable(cfgRegion)
	}
	for _, s := range scopes {
		if s != "" && s != ScopeGlobal {
			return GlobalReachable(s)
		}
	}
	return true
}

// partitions are the partitions' region patterns, as the SDK's endpoint
// rules give them (internal/endpoints/awsrulesfn): awsPartitionRegion, and
// the rest.
var partitions = []struct {
	id     string
	region *regexp.Regexp
}{
	{"aws", awsPartitionRegion},
	{"aws-cn", regexp.MustCompile(`^cn-\w+-\d+$`)},
	{"aws-eusc", regexp.MustCompile(`^eusc-(de)-\w+-\d+$`)},
	{"aws-iso", regexp.MustCompile(`^us-iso-\w+-\d+$`)},
	{"aws-iso-b", regexp.MustCompile(`^us-isob-\w+-\d+$`)},
	{"aws-iso-e", regexp.MustCompile(`^eu-isoe-\w+-\d+$`)},
	{"aws-iso-f", regexp.MustCompile(`^us-isof-\w+-\d+$`)},
	{"aws-us-gov", regexp.MustCompile(`^us-gov-\w+-\d+$`)},
}

// partitionOf is the partition region is in, by its name ("aws-us-gov" for
// us-gov-west-1), or "" when its name matches no partition's pattern.
func partitionOf(region string) string {
	for _, p := range partitions {
		if p.region.MatchString(region) {
			return p.id
		}
	}
	return ""
}

// tableRegion is the region whose lifecycle table holds scope's item.
func tableRegion(scope string) string {
	if scope == ScopeGlobal {
		return ControlRegion
	}
	return scope
}

// ScopeGlobal is the scope of spawn's account-wide resources.
const ScopeGlobal = lifecycle.ScopeGlobal

// LaunchScopes are what a launch in region, of an instance with the instance
// profile profile, marks before it runs the instance (spawn#1743): region,
// and ScopeGlobal when the profile is spawn's (UsesSpawnIAM), whether this
// launch created it or reuses it. The global lease then fences every launch
// that runs on spawn's IAM, in every region, so a global teardown never
// deletes a role or profile a launch is about to hand to an instance, and the
// idle teardown needs no covered region to have been marked before it judges
// the global scope.
//
// A profile that is not spawn's (--instance-profile naming the user's own)
// marks only region: spawn's teardown never deletes it (it matches none of
// footprintspawn.Patterns, which are what a plan is made with, and it carries
// no spore-host:managed-by=spawn tag), so the global lease would fence
// nothing, and the launch would only wait on, and be refused by, a teardown
// that cannot touch what it uses. No profile at all is the same: the instance
// runs with no IAM.
func LaunchScopes(region, profile string) []string {
	if UsesSpawnIAM(profile) {
		return []string{region, ScopeGlobal}
	}
	return []string{region}
}

// UsesSpawnIAM reports whether an instance profile is one spawn's teardown
// may delete: its name matches footprintspawn.Patterns for instance profiles
// (the shared spored-instance-profile, and the spawn-instance-* family:
// per-task, pool and nested profiles). The rule is the teardown's own, so the
// two cannot drift apart. It is matched without case: IAM names are unique
// regardless of case, so a profile named in another case can only be spawn's.
func UsesSpawnIAM(profile string) bool {
	if profile == "" {
		return false
	}
	name := strings.ToLower(profile)
	for _, p := range footprintspawn.Patterns {
		if p.Type == footprintspawn.TypeInstanceProfile && p.Pattern.MatchString(name) {
			return true
		}
	}
	return false
}

// Owner is how a CLI's marks identify themselves in the table's tags.
const Owner = "spawn-cli"

// RequiredActions are what an identity needs on the lifecycle table
// (arn:aws:dynamodb:*:*:table/spore-host-lifecycle) for Mark to work.
// MarkActive is one transaction of a ConditionCheck and an Update, and creates
// the table, tagged, the first time. DynamoDB authorizes a transaction per
// item action. internal/iamcoverage follows a transaction's items where the
// call site builds them, but MarkActive's condition check comes from a helper
// (libs/lifecycle sentinelAbsent) it does not look into, so it counts every
// item action a TransactWriteItems may hold, hence PutItem. DeleteItem is for
// one rare case: removing the closing sentinel a crashed CloseTableIfEmpty
// abandoned, which would otherwise block every mark in that region. A test
// (TestLeaseRequiredActionsAreWhatMarkCalls) holds this list to the actions
// internal/iamcoverage finds Mark calling.
var RequiredActions = []string{
	"dynamodb:ConditionCheckItem", "dynamodb:UpdateItem", "dynamodb:PutItem", "dynamodb:DeleteItem",
	"dynamodb:DescribeTable", "dynamodb:CreateTable", "dynamodb:TagResource",
}

// TableARNPattern is the resource RequiredActions are needed on.
const TableARNPattern = "arn:aws:dynamodb:*:*:table/" + lifecycle.TableName

// VerdictReadActions are what `spawn reaper teardown --if-idle-for` needs on
// the lifecycle table beyond RequiredActions: it reads the idle verdict
// (pkg/reaperdeploy.LeaseReader).
var VerdictReadActions = []string{"dynamodb:GetItem"}

// TableCloseActions are what `spawn teardown --plan --mode reap` needs on the
// lifecycle table beyond RequiredActions and VerdictReadActions to close a
// table it created (spawn#1804): lifecycle CloseTableIfEmpty's strongly
// consistent Scan for any tool's item, and its DeleteTable. Its other calls
// (the closing sentinel's PutItem, GetItem and DeleteItem, and a
// DescribeTable) are in those two lists already.
var TableCloseActions = []string{"dynamodb:Scan", "dynamodb:DeleteTable"}

// UserPolicy is the customer-managed policy, at its IAM path, that
// `spawn setup-account` creates to grant a CLI user UserActions on the
// lifecycle table (spawn#1666). An administrator attaches it to the groups or
// roles spawn users sign in with; `spawn setup-account --remove` deletes it.
const UserPolicy = "spore-host/spawn-user-lifecycle"

// UserActions are what UserPolicy grants: RequiredActions (the mark, and
// `spawn doctor`'s read-only probe, which uses three of them: DescribeTable,
// ConditionCheckItem and UpdateItem), VerdictReadActions and
// TableCloseActions, sorted. They are also all `spawn teardown --plan --mode
// reap` needs to take the teardown lease, heartbeat it and give it back
// (spawn#1796): it reads each scope's item, records an absent one idle
// (creating its region's table, tagged, if it has none), claims, steps,
// releases or finishes it, and removes an item it recorded and could not
// claim. Once every lease is given back, it closes each table it created, if
// no tool's item is in it (spawn#1804).
func UserActions() []string {
	out := append(append(append([]string{}, RequiredActions...), VerdictReadActions...), TableCloseActions...)
	sort.Strings(out)
	return out
}

// cacheFor is how long a successful mark stands in for the next one in the
// same process and scope. Well inside the 24 h grace, so a long-running
// process still marks again before any later create (the lease assumes a
// creator creates within the grace of its MarkActive).
const cacheFor = time.Hour

// callTimeout bounds each call a mark makes to a lease table (one
// TransactWriteItems, CreateTable or DescribeTable, with the SDK's retries
// inside it): a mark that cannot reach a table gives up on it in this long,
// and the process does not try that table again for unreachableFor
// (unreachable). A reachable table answers in well under a second. A
// variable for tests.
var callTimeout = 5 * time.Second

// unreachableFor is how long a table a mark could not reach is not tried
// again (failUnreachable). A one-shot CLI is over well inside it, so it pays
// callTimeout once; a long-lived process pays it at most once per window.
const unreachableFor = 10 * time.Minute

// waitNotice is how long a mark waits on the lease before it tells the user
// on stderr. Creating the table on a region's first mark takes a few seconds
// and is not worth a line; a teardown holding the lease is.
const waitNotice = 30 * time.Second

// Factory returns the DynamoDB client for one region of cfg's account.
type Factory func(cfg aws.Config, region string) (lifecycle.API, error)

// marker is the process's marking state.
type marker struct {
	mu      sync.Mutex
	factory Factory
	// out is user-visible (stderr): only the long-wait notice goes there.
	out io.Writer
	// debugf is spawn's diagnostic log; every failure goes there, and only
	// there.
	debugf func(format string, args ...any)
	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) error
	// refused: the tables an identity was refused, by credentials and table
	// region (who|region, as marked is keyed); none is asked again with
	// those credentials this process (spawn#1682). A rejection by the
	// answering region alone (regionRejections) is kept here too. rejected:
	// the partitions whose tables rejected an identity's credentials outright
	// (who|partition: partitionWideRejections), or who|* when a refusal or
	// rejection named no table; none of their tables is asked again with
	// them. refusedAll: no table is, by any credentials (a test binary).
	refused    map[string]bool
	rejected   map[string]bool
	refusedAll bool
	// unreachable: the tables (by region) a mark could not reach, each with
	// when it may be tried again (unreachableFor). By region alone: what
	// cannot be reached is the host's route to the table, whoever asks.
	// Never refusedAll.
	unreachable map[string]time.Time
	// logged: the failures logged, by credentials, kind and table region.
	logged map[string]bool
	// loggedGlobal: the skip of an unreachable global scope was logged.
	loggedGlobal bool
	marked       map[string]time.Time
	// held: the scopes (by credentials and scope, as marked) a teardown held
	// all through a mark's wait this process, and the error that mark
	// returned. A later mark of one does not wait for a teardown again.
	held map[string]error
	// waitedOut: by credentials and scope (as marked), the latest mark that
	// waited for a teardown holding the scope and then marked, numbered by
	// waitSeq, which counts every such mark this process makes
	// (TeardownWaitedOut, spawn#1754). waitSeq is never reset, so a number
	// names one mark for the life of the process.
	waitedOut map[string]uint64
	waitSeq   uint64
	// accountOf resolves cfg's caller (sts:GetCallerIdentity, which needs no
	// permission); accounts caches it by access key.
	accountOf func(ctx context.Context, cfg aws.Config) (caller, error)
	accounts  map[string]caller
}

// caller is who a mark's credentials belong to: the account, and the
// partition of their ARN (aws, aws-us-gov, aws-cn, ...).
type caller struct {
	account   string
	partition string
}

func newMarker() *marker {
	return &marker{
		factory:     defaultFactory,
		out:         os.Stderr,
		debugf:      log.Printf,
		now:         time.Now,
		refused:     map[string]bool{},
		rejected:    map[string]bool{},
		unreachable: map[string]time.Time{},
		logged:      map[string]bool{},
		marked:      map[string]time.Time{},
		held:        map[string]error{},
		waitedOut:   map[string]uint64{},
		accountOf:   defaultAccountOf,
		accounts:    map[string]caller{},
	}
}

func defaultAccountOf(ctx context.Context, cfg aws.Config) (caller, error) {
	if testing.Testing() {
		return caller{}, errInTest
	}
	out, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return caller{}, err
	}
	return caller{account: aws.ToString(out.Account), partition: arnPartition(aws.ToString(out.Arn))}, nil
}

// arnPartition is the partition of an ARN ("aws-us-gov" in
// arn:aws-us-gov:sts::...), or "" when it is not one.
func arnPartition(s string) string {
	a, err := arn.Parse(s)
	if err != nil {
		return ""
	}
	return a.Partition
}

var std = newMarker()

// errInTest is the default factory's answer in a test binary: a test reaches
// AWS only through a client it built, never through a mark it did not ask
// for (#968). A test that wants marks installs a Factory with Override.
var errInTest = errors.New("lifecyclemark: no lease client in a test binary")

// Tables is a lifecycle Options.DynamoDB over cfg's credentials: each
// region's DynamoDB client, for a lease client a command builds itself over
// the tables Mark writes (`spawn teardown --mode reap`'s, spawn#1796).
func Tables(cfg aws.Config) func(region string) (lifecycle.API, error) {
	return func(region string) (lifecycle.API, error) {
		c := cfg.Copy()
		c.Region = region
		return dynamodb.NewFromConfig(c), nil
	}
}

// TableAbsent reports whether api's region has no lifecycle table: its
// DescribeTable answered ResourceNotFound. A table in any state (ACTIVE,
// CREATING, UPDATING, DELETING) is there, so false; a DescribeTable that
// failed any other way returns its error. `spawn teardown --mode reap` asks
// right before it records an absent scope idle, the write that creates the
// table when there is none, so it closes only a table it made (spawn#1804).
func TableAbsent(ctx context.Context, api lifecycle.API) (bool, error) {
	_, err := api.DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: aws.String(lifecycle.TableName)})
	var nf *ddbtypes.ResourceNotFoundException
	switch {
	case errors.As(err, &nf):
		return true, nil
	case err != nil:
		return false, err
	}
	return false, nil
}

func defaultFactory(cfg aws.Config, region string) (lifecycle.API, error) {
	if testing.Testing() {
		return nil, errInTest
	}
	c := cfg.Copy()
	c.Region = region
	return dynamodb.NewFromConfig(c), nil
}

// Override replaces the client factory, the user-visible writer and the
// diagnostic logger (nil keeps the current one), and clears the process's
// state, for a test. It returns the function that restores them.
func Override(f Factory, out io.Writer, debugf func(format string, args ...any)) (restore func()) {
	std.mu.Lock()
	defer std.mu.Unlock()
	saved := struct {
		factory Factory
		out     io.Writer
		debugf  func(format string, args ...any)
		now     func() time.Time
		sleep   func(ctx context.Context, d time.Duration) error
	}{std.factory, std.out, std.debugf, std.now, std.sleep}
	if f != nil {
		std.factory = f
	}
	if out != nil {
		std.out = out
	}
	if debugf != nil {
		std.debugf = debugf
	}
	std.refused, std.rejected, std.refusedAll, std.logged, std.loggedGlobal = map[string]bool{}, map[string]bool{}, false, map[string]bool{}, false
	std.marked, std.accounts, std.held = map[string]time.Time{}, map[string]caller{}, map[string]error{}
	std.unreachable, std.waitedOut = map[string]time.Time{}, map[string]uint64{}
	return func() {
		std.mu.Lock()
		defer std.mu.Unlock()
		std.factory, std.out, std.debugf, std.now, std.sleep = saved.factory, saved.out, saved.debugf, saved.now, saved.sleep
		std.refused, std.rejected, std.refusedAll, std.logged, std.loggedGlobal = map[string]bool{}, map[string]bool{}, false, map[string]bool{}, false
		std.marked, std.accounts, std.held = map[string]time.Time{}, map[string]caller{}, map[string]error{}
		std.waitedOut = map[string]uint64{}
	}
}

// OverrideSleep replaces the waits of a mark (lifecycle's polls of a held
// lease or a table being created) with sleep, for a test of a caller that
// must not wait lifecycle's 10 minutes in real time. A nil sleep waits for
// real. It returns the function that restores the previous one.
func OverrideSleep(sleep func(ctx context.Context, d time.Duration) error) (restore func()) {
	std.mu.Lock()
	defer std.mu.Unlock()
	saved := std.sleep
	std.sleep = sleep
	return func() {
		std.mu.Lock()
		defer std.mu.Unlock()
		std.sleep = saved
	}
}

// Mark records that spawn is about to create resources in each scope (a
// region, or ScopeGlobal) of cfg's account. Call it before creating, then
// create, unless it returns an error.
//
// It returns an error only while a teardown is running in one of the scopes
// (ErrTeardownRunning, at the first such scope; the rest are not marked):
// the caller must not create, and returns the error. Any other failure is
// logged and is nil: see the package documentation.
func Mark(ctx context.Context, cfg aws.Config, scopes ...string) error {
	return std.mark(ctx, cfg, scopes...)
}

// TeardownWaitedOut names the latest mark of scope, by cfg's credentials,
// that this process made after waiting for a teardown that held the scope,
// or after an earlier mark a teardown made give up (spawn#1754); it is 0
// when there is none. Each such mark has its own number for
// the life of the process, so a caller that keeps the number it last saw
// can tell whether one has been made since.
//
// Such a mark returns nil: the teardown finished, or gave the lease up, and
// spawn is marked. But while spawn waited the teardown may have deleted what
// it covers, which for ScopeGlobal is spawn's roles and instance profiles. A
// caller about to reuse one, rather than create it (a launch naming spawn's
// profile), checks it is still there when this has changed since it last
// knew, and makes it again or fails at once, rather than hand EC2 a profile
// that is gone and fail a minute later.
func TeardownWaitedOut(ctx context.Context, cfg aws.Config, scope string) uint64 {
	who := identity(ctx, cfg)
	std.mu.Lock()
	defer std.mu.Unlock()
	return std.waitedOut[who+"|"+scope]
}

// ErrTeardownRunning is in Mark's error (errors.Is) when a teardown is
// running in a scope it marks: it holds the scope's lease, or is deleting
// its table, all through lifecycle's 10 minute wait, or did earlier in this
// process and still does. The teardown may delete what the caller would
// create, so the caller must not create.
var ErrTeardownRunning = errors.New("a teardown is running")

// teardownError is a mark that a running teardown made give up: in scope,
// as lifecycle's wait says.
type teardownError struct {
	scope string
	wait  *lifecycle.WaitError
}

func (e *teardownError) Error() string {
	what := "anything in " + e.scope
	if e.scope == ScopeGlobal {
		what = "IAM roles or instance profiles"
	}
	held := fmt.Sprintf("it holds spawn's lifecycle lease (%s, heartbeat %s)", e.wait.Owner, e.wait.Heartbeat.UTC().Format(time.RFC3339))
	if e.wait.Blocker == "sentinel" {
		held = "it is deleting spawn's lifecycle table there"
	}
	return fmt.Sprintf("a teardown is running in %s: %s, and spawn waited %s for it. spawn will not create %s while the "+
		"teardown runs, as it may delete what spawn creates: try again once it has finished",
		where(e.scope), held, e.wait.Waited.Round(time.Second), what)
}

func (e *teardownError) Is(target error) bool { return target == ErrTeardownRunning }

func (e *teardownError) Unwrap() error { return e.wait }

// errNoWait is a mark's Sleep, for a scope a teardown held earlier this
// process, when a teardown is in the way again: it ends the mark at that
// wait, which is not made twice. Only a teardown's wait ends so; the table
// being created, or a write conflict, is waited for as usual.
var errNoWait = errors.New("lifecyclemark: not waiting again for a teardown that held the lease earlier in this process")

// watchAPI is a lease table's client that records, in blocker, what each
// activation MarkActive attempts was blocked by (teardownBlocker). Sleep
// reads it to tell a teardown's wait from any other. Each call is bounded
// by callTimeout.
type watchAPI struct {
	api     lifecycle.API
	blocker *string
}

func (w watchAPI) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := w.api.TransactWriteItems(ctx, in, opts...)
	*w.blocker = teardownBlocker(err)
	return out, err
}

func (w watchAPI) DescribeTable(ctx context.Context, in *dynamodb.DescribeTableInput, opts ...func(*dynamodb.Options)) (*dynamodb.DescribeTableOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.DescribeTable(ctx, in, opts...)
}

func (w watchAPI) CreateTable(ctx context.Context, in *dynamodb.CreateTableInput, opts ...func(*dynamodb.Options)) (*dynamodb.CreateTableOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.CreateTable(ctx, in, opts...)
}

func (w watchAPI) DeleteTable(ctx context.Context, in *dynamodb.DeleteTableInput, opts ...func(*dynamodb.Options)) (*dynamodb.DeleteTableOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.DeleteTable(ctx, in, opts...)
}

func (w watchAPI) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.GetItem(ctx, in, opts...)
}

func (w watchAPI) PutItem(ctx context.Context, in *dynamodb.PutItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.PutItem(ctx, in, opts...)
}

func (w watchAPI) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.UpdateItem(ctx, in, opts...)
}

func (w watchAPI) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.DeleteItem(ctx, in, opts...)
}

func (w watchAPI) Scan(ctx context.Context, in *dynamodb.ScanInput, opts ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return w.api.Scan(ctx, in, opts...)
}

// unreachableError is a mark's failure to reach a table: its call ran past
// callTimeout while the mark's own context was live, or the connection
// could not be made at all (failUnreachable).
type unreachableError struct{ err error }

func (e *unreachableError) Error() string { return e.err.Error() }
func (e *unreachableError) Unwrap() error { return e.err }

// unreachable is err as an *unreachableError when it is a table that could
// not be reached (a call past callTimeout, a failed dial or DNS lookup) and
// the mark's context ctx is still live, else err.
func unreachable(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	var dns *net.DNSError
	var op *net.OpError
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &dns) || errors.As(err, &op) && op.Op == "dial" {
		return &unreachableError{err: err}
	}
	return err
}

// teardownBlocker is what a teardown is doing to block an activation, by the
// error of its transaction, as lifecycle reads it (classifyCancel: the
// condition on the closing sentinel is the transaction's first item, the one
// on the tool item's lease its second): "sentinel" while one is deleting the
// table, "lease" while one holds the lease. "" for anything else: no error,
// a write conflict or throttle, no table.
func teardownBlocker(err error) string {
	var tc *ddbtypes.TransactionCanceledException
	if !errors.As(err, &tc) {
		return ""
	}
	ccf := func(i int) bool {
		return i < len(tc.CancellationReasons) && aws.ToString(tc.CancellationReasons[i].Code) == "ConditionalCheckFailed"
	}
	switch {
	case ccf(0):
		return "sentinel"
	case ccf(1):
		return "lease"
	}
	return ""
}

// teardownWait reports whether err is a wait that ran out on a teardown: its
// lease, or the closing sentinel.
func teardownWait(err error) bool {
	var we *lifecycle.WaitError
	return errors.As(err, &we) && (we.Blocker == "lease" || we.Blocker == "sentinel")
}

func (m *marker) mark(ctx context.Context, cfg aws.Config, scopes ...string) error {
	if len(scopes) == 0 || cfg.Credentials == nil {
		// No credentials, nothing to mark with (a zero Config in a seam).
		return nil
	}
	who := identity(ctx, cfg)
	m.mu.Lock()
	if m.refusedAll {
		m.mu.Unlock()
		return nil
	}
	now := m.now()
	var todo []string
	for _, s := range scopes {
		if s == "" || m.skippedLocked(who, tableRegion(s), now) {
			continue
		}
		if t, ok := m.marked[who+"|"+s]; ok && who != "" && now.Sub(t) < cacheFor {
			continue
		}
		todo = append(todo, s)
	}
	factory := m.factory
	m.mu.Unlock()
	if len(todo) == 0 {
		return nil
	}
	id, known := m.caller(ctx, cfg, who)
	if known && id.account == footprintspawn.InfraAccountID {
		return nil
	}
	if !globalReachable(cfg.Region, scopes, id.partition) {
		todo = m.withoutGlobal(todo, cfg.Region, scopes)
		if len(todo) == 0 {
			return nil
		}
	}

	// scope is the scope being marked, and blocker what its last activation
	// was blocked by (teardownBlocker, set by watchAPI). noWait: a teardown
	// held the scope earlier this process, so a teardown's wait is not made
	// again. MarkActive runs in this goroutine, one scope at a time, and
	// calls the client and Sleep from it, so these need no lock.
	var scope, blocker string
	noWait := false
	waits := &markWaits{teardown: map[string]time.Duration{}, logged: map[string]bool{}}
	c, err := lifecycle.New(lifecycle.Options{
		DynamoDB: func(region string) (lifecycle.API, error) {
			a, err := factory(cfg, region)
			if err != nil {
				return nil, err
			}
			return watchAPI{api: a, blocker: &blocker}, nil
		},
		ControlRegion: ControlRegion,
		Owner:         Owner,
		Now:           m.now,
		Sleep: func(ctx context.Context, d time.Duration) error {
			if blocker != "" && noWait {
				return errNoWait
			}
			return m.wait(ctx, d, scope, blocker, waits)
		},
	})
	if err != nil {
		m.fail(who, "", err)
		return nil
	}
	for _, s := range todo {
		if m.isSkipped(who, tableRegion(s)) {
			continue // refused or unreachable earlier in this mark (a region's scope and global share us-east-1)
		}
		key := who + "|" + s
		held := m.heldError(who, key)
		scope, blocker, noWait = s, "", held != nil
		err := c.MarkActive(ctx, Tool, s)
		if err == nil {
			m.mu.Lock()
			if who != "" {
				m.marked[key] = m.now()
				delete(m.held, key)
			}
			if waits.teardown[s] > 0 || held != nil {
				// It waited out a teardown, or one held the scope at an
				// earlier mark this process and has gone since: either may
				// have deleted what the caller is about to reuse
				// (TeardownWaitedOut).
				m.waitSeq++
				m.waitedOut[key] = m.waitSeq
			}
			m.mu.Unlock()
			continue
		}
		if held != nil && (errors.Is(err, errNoWait) || teardownWait(err)) {
			// A teardown is still in the way: the earlier error stands.
			return held
		}
		// Not a teardown now (gone, or the error is another): this mark's
		// failure is judged afresh, as any other.
		if held != nil {
			m.mu.Lock()
			delete(m.held, key)
			m.mu.Unlock()
		}
		if terr := m.fail(who, s, unreachable(ctx, err)); terr != nil {
			if who != "" {
				m.mu.Lock()
				m.held[key] = terr
				m.mu.Unlock()
			}
			return terr
		}
	}
	return nil
}

// heldError is the error of the mark a teardown made give up earlier this
// process in the scope key names, or nil. Credentials that cannot be read
// (who "") are never cached.
func (m *marker) heldError(who, key string) error {
	if who == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.held[key]
}

// withoutGlobal drops ScopeGlobal from todo, logging the first time why.
func (m *marker) withoutGlobal(todo []string, cfgRegion string, scopes []string) []string {
	out := todo[:0:0]
	for _, s := range todo {
		if s != ScopeGlobal {
			out = append(out, s)
		}
	}
	if len(out) != len(todo) {
		m.mu.Lock()
		if !m.loggedGlobal {
			m.loggedGlobal = true
			m.debugf("lifecyclemark: not marking the global scope: its table is in %s, outside these credentials' partition "+
				"(region %q, scopes %v)", ControlRegion, cfgRegion, scopes)
		}
		m.mu.Unlock()
	}
	return out
}

// markWaits is what one Mark has waited: for a teardown, by scope, and the
// waits logged, by scope and kind.
type markWaits struct {
	teardown map[string]time.Duration
	logged   map[string]bool
}

// wait is one of lifecycle's polls while a Mark marks scope: blocker is
// "lease" or "sentinel" while a teardown is in the way (teardownBlocker), ""
// while the table is being created (seconds, on a region's first mark) or a
// write conflicted. Each kind of wait goes to the diagnostic log at once,
// once per scope. Only a teardown's waits count toward waitNotice, and per
// scope: past it the user is told a teardown holds the lease. So a first
// mark of many regions, each creating its table, says nothing to the user,
// however long the tables take together.
func (m *marker) wait(ctx context.Context, d time.Duration, scope, blocker string, w *markWaits) error {
	m.mu.Lock()
	if k := scope + "|" + blocker; !w.logged[k] {
		w.logged[k] = true
		switch blocker {
		case "":
			m.debugf("lifecyclemark: waiting on the %s table in %s (being created, or a write conflicted)", lifecycle.TableName, where(scope))
		case "sentinel":
			m.debugf("lifecyclemark: waiting on a teardown in %s (it is deleting the %s table)", where(scope), lifecycle.TableName)
		default:
			m.debugf("lifecyclemark: waiting on a teardown in %s (it holds the lease)", where(scope))
		}
	}
	if blocker != "" {
		before := w.teardown[scope]
		w.teardown[scope] = before + d
		if before < waitNotice && before+d >= waitNotice {
			fmt.Fprintf(m.out, "waiting for spawn's teardown lease in %s (a teardown holds it; up to %s)...\n",
				where(scope), lifecycle.DefaultWaitTimeout)
		}
	}
	sleep := m.sleep
	m.mu.Unlock()
	if sleep != nil {
		return sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// caller resolves who cfg's credentials belong to, cached by access key. ok
// is false when it cannot be resolved; the mark then goes on as in any
// account (it will most likely fail, and log), with the partition unknown.
func (m *marker) caller(ctx context.Context, cfg aws.Config, who string) (caller, bool) {
	m.mu.Lock()
	id, ok := m.accounts[who]
	lookup := m.accountOf
	m.mu.Unlock()
	if ok && who != "" {
		return id, true
	}
	id, err := lookup(ctx, cfg)
	if err != nil {
		return caller{}, false
	}
	if who != "" {
		m.mu.Lock()
		m.accounts[who] = id
		m.mu.Unlock()
	}
	return id, true
}

// isSkipped reports whether region's table is not to be asked now with who's
// credentials: it refused them, or rejected them, this process, or could not
// be reached within the last unreachableFor.
func (m *marker) isSkipped(who, region string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.skippedLocked(who, region, m.now())
}

// skippedLocked is isSkipped at now, with m.mu held. Credentials that
// cannot be read (who "") are refused together: they cannot sign a request
// anyway.
func (m *marker) skippedLocked(who, region string, now time.Time) bool {
	return m.refusedAll || m.refused[who+"|"+region] || m.rejected[who+"|*"] ||
		m.rejected[who+"|"+partitionOf(region)] || now.Before(m.unreachable[region])
}

// fail records a failed mark of scope ("" when the failure names no scope
// or table) by who's credentials: nothing the user sees, one diagnostic log
// line per credentials, kind of failure and table region per process
// (failureLine), no more marks of that table with those credentials after a
// refusal or a rejection by its region alone (regionRejections), nor of any
// table of its partition after an outright rejection of the credentials
// (partitionWideRejections), and none of that table for unreachableFor after
// it could not be reached. A teardown that made the
// mark give up is the error it returns, for the caller to refuse its create
// with; any other kind is nil, other tables are still marked, and the create
// goes on.
func (m *marker) fail(who, scope string, err error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if errors.Is(err, errInTest) {
		m.refusedAll = true
		return nil
	}
	region := ""
	if scope != "" {
		region = tableRegion(scope)
	}
	kind := failureKind(err)
	_, wide := credentialRejection(err)
	switch {
	case (kind == failRejected || kind == failRefusal) && region == "":
		// Names no table: these credentials ask no table again.
		m.rejected[who+"|*"] = true
	case kind == failRejected && wide && partitionOf(region) != "":
		m.rejected[who+"|"+partitionOf(region)] = true
	case kind == failRejected, kind == failRefusal:
		// A refusal; a rejection by this region alone (regionRejections:
		// an opt-in region not enabled, a global-STS token in an opt-in
		// region), which says nothing of any other region; or an outright
		// rejection by a table whose region names no partition: that
		// table's alone.
		m.refused[who+"|"+region] = true
	case kind == failUnreachable && region != "":
		// Passing, unlike a refusal: tried again after the window, and
		// never every table at once.
		m.unreachable[region] = m.now().Add(unreachableFor)
	}
	var terr error
	var we *lifecycle.WaitError
	if (kind == failTeardown || kind == failClosing) && errors.As(err, &we) {
		terr = &teardownError{scope: scope, wait: we}
	}
	key := who + "|" + kind + " " + region
	if !m.logged[key] {
		m.logged[key] = true
		m.debugf("%s", failureLine(kind, scope, err))
	}
	return terr
}

// The kinds of failed mark, each logged once per credentials and table
// region.
const (
	failRefusal = "refusal" // this identity may not use the table (isRefusal, and not failRejected)
	// failRejected: AWS does not accept the credentials (credentialRejection):
	// no table of the partition is asked again after an outright rejection,
	// and no more than the one table after a region's own.
	failRejected = "rejected"
	failTeardown = "teardown" // a teardown held the lease all through the wait
	failClosing  = "closing"  // the table was being deleted all through the wait
	failWait     = "wait"     // the wait ran out on anything else (a table transition, contention)
	// failUnreachable: the table could not be reached in callTimeout, or at
	// all (unreachableError); not asked again for unreachableFor.
	failUnreachable = "unreachable"
	failOther       = "other" // throttling, a 5xx, ...
)

// failureKind classifies a failed MarkActive.
func failureKind(err error) string {
	var we *lifecycle.WaitError
	var ue *unreachableError
	switch {
	case rejectedBy(err):
		return failRejected
	case isRefusal(err):
		return failRefusal
	case errors.As(err, &ue):
		return failUnreachable
	case errors.As(err, &we) && we.Blocker == "lease":
		return failTeardown
	case errors.As(err, &we) && we.Blocker == "sentinel":
		return failClosing
	case errors.As(err, &we):
		return failWait
	}
	return failOther
}

// where is scope as a reader knows it.
func where(scope string) string {
	switch scope {
	case "":
		return "this account"
	case ScopeGlobal:
		return "the global scope (" + ControlRegion + ")"
	}
	return scope
}

// atRisk is what of a launch a teardown in scope may delete.
func atRisk(scope string) string {
	if scope == ScopeGlobal {
		return "the IAM roles and instance profiles this command creates or uses"
	}
	return "spawn's resources in " + scope + " that this command creates or uses, such as its security groups or key pair"
}

// failureLine is the one diagnostic line for a failed mark of scope, by kind.
// Each says what becomes of the create: refused while a teardown runs, and
// otherwise going on, fenced or not.
func failureLine(kind, scope string, err error) string {
	table := "DynamoDB table " + lifecycle.TableName
	if scope != "" {
		table += " in " + tableRegion(scope)
	}
	var we *lifecycle.WaitError
	errors.As(err, &we)
	switch kind {
	case failRefusal:
		return fmt.Sprintf("lifecyclemark: could not mark spawn active in %s in the shared-account lifecycle lease (%s): %v. "+
			"This identity may not use the lease, so its creates are not recorded there: the create goes on, not fenced from a teardown. "+
			"A scope no identity has marked is lease unavailable to the idle teardown, which skips it; but once one has (`spawn setup-account` "+
			"marks the global scope), it is judged, and torn down once idle, whatever this identity creates there. "+
			"It needs %s on %s, which the policy %s grants: `spawn setup-account` creates it, and an administrator attaches it "+
			"to this identity's group or role. `spawn doctor` checks it.",
			where(scope), table, err, strings.Join(RequiredActions, ", "), TableARNPattern, UserPolicy)
	case failRejected:
		code, wide := credentialRejection(err)
		if !wide {
			return fmt.Sprintf("lifecyclemark: could not mark spawn active in %s: the region does not know these credentials (%s): %v. "+
				"No permission fixes that: it may be an opt-in region this account has not enabled, the credentials may carry a "+
				"session token from the global STS endpoint, which opt-in regions do not accept, or they may be another partition's. "+
				"This process does not ask that table again with them, so what it creates there with them is not recorded in the "+
				"lease, and not fenced from a teardown; other regions are still marked. (%s)",
				where(scope), code, err, table)
		}
		in := "that table"
		switch p := partitionOf(tableRegion(scope)); {
		case scope == "":
			in = "any table"
		case p != "":
			in = "any table in the " + p + " partition"
		}
		return fmt.Sprintf("lifecyclemark: could not mark spawn active in %s: AWS rejected these credentials (%s): %v. "+
			"No permission fixes that: they are expired, or their requests are not signed as their key signs. This process does "+
			"not ask %s with them again, so what it creates with them is not recorded in the lease, and not fenced from a "+
			"teardown. Renew them (`aws login`, or your usual sign-in). (%s)",
			where(scope), code, err, in, table)
	case failTeardown:
		return fmt.Sprintf("lifecyclemark: a teardown is running in %s right now: it holds spawn's lifecycle lease (%s, heartbeat %s), "+
			"and this mark gave up after waiting %s. The create is refused, as that teardown may delete %s; "+
			"a later mark of this scope in this process does not wait for a teardown again. (%s)",
			where(scope), we.Owner, we.Heartbeat.UTC().Format(time.RFC3339), we.Waited.Round(time.Second), atRisk(scope), table)
	case failClosing:
		return fmt.Sprintf("lifecyclemark: a teardown is deleting the lifecycle table for %s right now, and this mark gave up after waiting %s. "+
			"The create is refused, as that teardown may delete %s; a later mark of this scope in this process does not "+
			"wait for a teardown again. (%s)",
			where(scope), we.Waited.Round(time.Second), atRisk(scope), table)
	case failWait:
		return fmt.Sprintf("lifecyclemark: gave up marking spawn active in %s: %v. The create goes on unmarked and not fenced from a teardown; "+
			"the next create tries again. (%s)", where(scope), err, table)
	case failUnreachable:
		return fmt.Sprintf("lifecyclemark: could not reach the lease for %s within %s: %v. The create goes on unmarked and not fenced "+
			"from a teardown, and this process does not try that table again for %s: a host with no route to it (a private subnet "+
			"with only its own region's endpoints, say) would otherwise wait on it at every create. (%s)",
			where(scope), callTimeout, err, unreachableFor, table)
	}
	return fmt.Sprintf("lifecyclemark: could not mark spawn active in %s: %v. The create goes on unmarked and not fenced from a teardown; "+
		"the next create tries again. (%s)", where(scope), err, table)
}

// isRefusal reports whether err means this identity may not use the table at
// all (rather than a passing failure), so it is not asked again: an
// AccessDenied, or a rejection of the credentials (credentialRejection).
func isRefusal(err error) bool {
	if rejectedBy(err) {
		return true
	}
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return strings.Contains(ae.ErrorCode(), "AccessDenied")
	}
	s := err.Error()
	return strings.Contains(s, "AccessDenied") || strings.Contains(s, "not authorized")
}

// The error codes with which AWS rejects a request's credentials, rather
// than refusing the identity an action, by how far the rejection reaches
// (spawn#1682). Each is matched within the code, so the Exception-suffixed
// form DynamoDB answers with counts.
//
// partitionWideRejections reject the credentials wherever their partition is
// asked: the session has expired (ExpiredToken), or the request's signature
// is not one its key makes (InvalidSignature, IncompleteSignature) or is
// missing (MissingAuthenticationToken).
//
// regionRejections reject them in the region that answers, and say nothing
// of any other: the access key or session token is not known there
// (UnrecognizedClient, as DynamoDB says it; InvalidClientTokenId, as STS and
// the query APIs do). Keys that work in us-east-1 get it from an opt-in
// region the account has not enabled, a session token from the global STS
// endpoint (a v1 token) gets it in an enabled opt-in region, and GovCloud
// keys get it from us-east-1. A mark makes the regional scopes before the
// global one (cmd/launch_sweep.go marks every region, then global), so
// taking one of these for the whole partition would leave the rest of that
// mark, and every later one, unfenced.
var (
	partitionWideRejections = []string{"ExpiredToken", "InvalidSignature", "IncompleteSignature", "MissingAuthenticationToken"}
	regionRejections        = []string{"UnrecognizedClient", "InvalidClientTokenId"}
)

// credentialRejection is the error code with which AWS rejected err's
// credentials, or "" when err is no such rejection, and whether it reaches
// every table of the partition (partitionWideRejections) or only the
// answering region's (regionRejections). An outright rejection reaches only
// the partition's tables, never another partition's, which never knew the
// credentials.
func credentialRejection(err error) (code string, partitionWide bool) {
	var ae smithy.APIError
	if !errors.As(err, &ae) {
		return "", false
	}
	code = ae.ErrorCode()
	for _, c := range partitionWideRejections {
		if strings.Contains(code, c) {
			return code, true
		}
	}
	for _, c := range regionRejections {
		if strings.Contains(code, c) {
			return code, false
		}
	}
	return "", false
}

// rejectedBy reports whether err is a rejection of its credentials, of
// either reach (credentialRejection).
func rejectedBy(err error) bool {
	code, _ := credentialRejection(err)
	return code != ""
}

// CredentialsRejected reports whether err, a mark's or Probe's, is AWS
// rejecting the credentials themselves, which no policy fixes, and whether
// only the answering region rejects them (it does not know them: an opt-in
// region not enabled, a global-STS session token in an opt-in region) rather
// than every region of the partition (expired, or badly signed): for `spawn
// doctor`'s wording.
func CredentialsRejected(err error) (rejected, regionOnly bool) {
	code, wide := credentialRejection(err)
	return code != "", code != "" && !wide
}

// identity keys the cache: the credentials' access key ID, or "" (no cache)
// when they cannot be read.
func identity(ctx context.Context, cfg aws.Config) string {
	if cfg.Credentials == nil {
		return ""
	}
	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return ""
	}
	return creds.AccessKeyID
}

// ErrNoTable is Probe's answer when the region has no lifecycle table yet:
// the identity may describe it, and the first mark creates it if it may.
var ErrNoTable = errors.New("no " + lifecycle.TableName + " table in this region yet")

// ErrInconclusive is Probe's answer when its transaction was cancelled for a
// reason other than its conditions (a throttle, a conflicting transaction):
// that proves nothing either way, so it is neither a pass nor a refusal.
var ErrInconclusive = errors.New("the lease probe was inconclusive")

// probeKey and probeCheckKey are the items Probe's transaction names: the
// update's and the condition check's (a transaction may not name one item
// twice). Neither condition can ever hold, so neither item is ever written:
// a stray item would stop CloseTableIfEmpty from ever removing the table.
const (
	probeKey      = "probe#spawn-doctor"
	probeCheckKey = "probe#spawn-doctor-check"
)

// probeNever is a condition no item satisfies.
const probeNever = "attribute_exists(#k) AND attribute_not_exists(#k)"

// Probe reports, changing nothing, whether api's identity can use the lease
// table, for `spawn doctor`: a DescribeTable, then a transaction of the shape
// a mark makes (lifecycle.MarkActive: a ConditionCheck and an Update) whose
// conditions can never hold. DynamoDB authorizes a transaction per item
// action, dynamodb:ConditionCheckItem and dynamodb:UpdateItem here, before it
// evaluates any condition, so a cancellation by those conditions proves both
// are allowed and that nothing was written; a refusal of either is an
// AccessDeniedException for the whole call. A cancellation for any other
// reason is ErrInconclusive. Probing the UpdateItem alone would pass an
// identity granted UpdateItem but not ConditionCheckItem, whose every mark is
// refused (spawn#1672). nil means usable; ErrNoTable that the table does not
// exist yet; ErrInconclusive that the probe proved nothing (a throttle, a
// timeout, a 5xx, a table being created or deleted); any other error is the
// refusal, and only what isRefusal calls one (AccessDenied and the
// credential errors) is.
func Probe(ctx context.Context, api lifecycle.API) error {
	out, err := api.DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: aws.String(lifecycle.TableName)})
	var nf *ddbtypes.ResourceNotFoundException
	switch {
	case errors.As(err, &nf):
		return ErrNoTable
	case err != nil:
		return probeFailure("dynamodb:DescribeTable", err)
	}
	if out != nil && out.Table != nil {
		switch st := out.Table.TableStatus; st {
		case ddbtypes.TableStatusCreating, ddbtypes.TableStatusDeleting:
			return fmt.Errorf("%w: the table is %s; try again", ErrInconclusive, st)
		}
	}
	key := func(k string) map[string]ddbtypes.AttributeValue {
		return map[string]ddbtypes.AttributeValue{"pk": &ddbtypes.AttributeValueMemberS{Value: k}}
	}
	_, err = api.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []ddbtypes.TransactWriteItem{
		{ConditionCheck: &ddbtypes.ConditionCheck{
			TableName:                aws.String(lifecycle.TableName),
			Key:                      key(probeCheckKey),
			ConditionExpression:      aws.String(probeNever),
			ExpressionAttributeNames: map[string]string{"#k": "pk"},
		}},
		{Update: &ddbtypes.Update{
			TableName:                 aws.String(lifecycle.TableName),
			Key:                       key(probeKey),
			UpdateExpression:          aws.String("SET #p = :p"),
			ConditionExpression:       aws.String(probeNever),
			ExpressionAttributeNames:  map[string]string{"#p": "probe", "#k": "pk"},
			ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":p": &ddbtypes.AttributeValueMemberS{Value: "spawn doctor"}},
		}},
	}})
	var cancelled *ddbtypes.TransactionCanceledException
	switch {
	case errors.As(err, &cancelled):
		if codes, ok := cancelledByConditions(cancelled.CancellationReasons); !ok {
			return fmt.Errorf("%w: its transaction was cancelled for %s; try again", ErrInconclusive, codes)
		}
		return nil
	case err == nil:
		return errors.New("the probe's never-true conditions held; the table is not behaving as DynamoDB")
	}
	return probeFailure("the mark's transaction (dynamodb:ConditionCheckItem, dynamodb:UpdateItem)", err)
}

// probeFailure is a failed probe call: a refusal when isRefusal says so, and
// ErrInconclusive otherwise. A throttle, a timeout, a 5xx or a table that
// vanished between the calls proves nothing about the identity, and must not
// send an administrator to attach a policy.
func probeFailure(what string, err error) error {
	if isRefusal(err) {
		return fmt.Errorf("%s: %w", what, err)
	}
	return fmt.Errorf("%w: %s: %v; try again", ErrInconclusive, what, err)
}

// cancelledByConditions reports whether a cancellation is the probe's own:
// at least one ConditionalCheckFailed and nothing but ConditionalCheckFailed
// or None. It also returns the reasons' codes, for the message when it is not.
func cancelledByConditions(reasons []ddbtypes.CancellationReason) (string, bool) {
	codes := make([]string, 0, len(reasons))
	failed, other := false, false
	for _, r := range reasons {
		code := aws.ToString(r.Code)
		codes = append(codes, code)
		switch code {
		case "ConditionalCheckFailed":
			failed = true
		case "None":
		default:
			other = true
		}
	}
	if len(codes) == 0 {
		return "no reason", false
	}
	return strings.Join(codes, ", "), failed && !other
}
