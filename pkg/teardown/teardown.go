// Package teardown is spawn's footprint.Deleter (spawn#1653, part of the
// leave-no-trace epic spore-host/spore-host#752): the per-type Describe and
// Delete that github.com/spore-host/libs/footprint.Execute calls to carry out
// a plan built from `spawn footprint -o json`.
//
// Each type's delete is the one call that deletes it, or the deleter spawn
// already has for it:
//
//	AWS::EC2::Instance          pkg/aws Client.Terminate, never a live one
//	AWS::EC2::Volume            DeleteVolume, never an attached one
//	AWS::EC2::SecurityGroup     pkg/egressproxy/deploy Delete for an egress
//	                            proxy's groups (they name each other), else
//	                            DeleteSecurityGroup
//	AWS::EC2::PlacementGroup    pkg/aws Client.DeletePlacementGroupWithRetry
//	AWS::EC2::KeyPair           DeleteKeyPair, session keys only
//	                            (pkg/keypairsweep.IsSessionKey)
//	AWS::EC2::EIP               ReleaseAddress, launch-allocated and orphaned
//	                            only (pkg/aws.IsOrphanedSpawnAddress)
//	AWS::IAM::InstanceProfile   its roles taken out, then DeleteInstanceProfile;
//	                            or pkg/instancerole DeleteOrphan for a
//	                            per-task profile whose role is gone
//	AWS::IAM::Role              pkg/instancerole Delete for a per-task role;
//	                            for spored-instance-role, deleteSharedRole
//	                            ("The shared role")
//	AWS::IAM::ManagedPolicy     DeletePolicy, spored managed policies only
//	                            (pkg/instancerole.IsSporedPolicyName)
//	AWS::S3::Bucket             pkg/bucketsweep Sweep (empty, past its grace)
//	AWS::SQS::Queue             DeleteQueue once pkg/poolqueue.Decide allows
//
// These are made here rather than through pkg/aws RemoveResource, so that no
// delete of another type (a log group, a DynamoDB table) is reachable from a
// teardown, and its IAM coverage asks for none (internal/iamcoverage,
// spawn#1657); and so that a role is never taken apart the way
// RemoveResource takes one apart (every inline policy, every spored policy
// attached, every profile, errors ignored). NewAccountIdle, the reaper's,
// reaches neither an instance's delete nor a volume's.
//
// # Nothing in use is deleted
//
// Nothing in use is deleted, in report mode as in reap mode (spawn#1720):
//
//   - footprint.Execute refuses a resource the plan classes active without
//     calling Describe at all: footprint.Deletable refuses class active
//     (libs#99, libs v0.59.0), so a plan that kept it keeps it, with the
//     footprint's own reason ("in use (active: instance is running)");
//   - Describe re-derives "in use" from the live account for every other
//     resource, with the same checks the footprint uses, and refuses one in
//     use now: what became active since the plan was made is kept too.
//
// Each refusal is InUse's: a *footprint.RefusalError wrapping ErrInUse, so
// footprint.Execute records the step refused, with why, not failed; never
// deletes it; and skips everything it depends on. Delete still refuses one
// Describe found in use, as a backstop, and refuses at the delete what only
// the delete can find in use (an egress proxy's groups, a policy IAM still
// reports attached, a bucket bucketsweep finds in use).
//
// A read the re-check needs and cannot make is not a refusal (spawn#1735):
// Describe returns its error, so the step is failed, the teardown fails with
// it, and nothing is deleted for it or behind it. Only what the account
// shows in use is refused. A denied region or a throttled read is then a
// failure to look into, not a quiet "in use". The one exception is a
// per-task role or profile while the schedules that may name it were not
// collected (Options.RoleReferences): that is kept as in use, as the command
// that did not collect them has already said.
//
// The workers are read in every enabled region. A role or profile, which a
// worker in any region may use, fails while any region cannot be read, and
// its error names the region; a pool queue fails only when its own region
// cannot be read, or was not read at all.
//
// The re-checks share one read of the workers, which may be minutes old by
// the time a later step is re-checked: a teardown's steps run one after
// another, and the reaper's plans for every scope of an account share one
// Deleter. So right before an instance profile, a role or a pool queue is
// deleted, the workers are read again, and the delete is refused (InUse) if
// a live instance has come to hold it since (spawn#1743); that read is then
// the one the re-checks after it use. What remains is a launch whose
// instance appears in a region after that region was read for the delete,
// and before the delete itself: about as long as one read of every enabled
// region and the delete's own calls. The teardown lease shuts that window to
// a launch that marks the lease (pkg/lifecyclemark), and leaves it open to
// one that cannot.
//
// # A profile whose role is gone
//
// A per-task profile whose same-name role is gone is not a failed read
// either. It is orphaned, and decided by the orphan rule
// (instancerole.DecideOrphan, spawn#1739), since profile names are
// deterministic and a launch with the same policies reuses an empty one
// (#1318): its age does not show it is unused, so the grace counts from the
// spawn:last-launch tag each launch writes on it. One a launch stamped
// within the grace is refused as left for now (footprint.Refuse), and so is
// one without the stamp, which an older spawn left, or with a stamp that is
// not a time, until a launch stamps it. Right before one is deleted, the
// instances, the role and the profile are read again, and the delete never
// takes a role out of the profile, so IAM refuses it if a launch has put its
// role back.
//
// The stamp counts for a role and profile that both exist too: a launch
// reusing an old, idle pair changes neither's age and has no instance up
// yet. While the profile's stamp is within the grace the pair is refused as
// left for now, the role's step and the profile's alike
// (instancerole.Decision.Wait). The stamp is read again right before the
// pair is deleted, at the profile's step and at the role's (spawn#1749):
// after the instances, the role and then the profile are read again, as the
// orphan path reads them, and the per-task rule is applied to what they say
// then (pairAtDelete). A launch that stamped the profile since the re-check
// keeps the pair, refused as left for now; one whose role has gone since is
// decided by the orphan rule. At the profile's step the profile is read once
// more, right before its role is taken out, and a stamp then keeps the pair
// too (deleteProfileAndRoles), so no other call comes between that read and
// the first change; at the role's, the role's profiles are listed after it.
// What remains is a launch that stamps the profile after that last read and
// before the delete calls: it fails, or comes up without credentials,
// loudly.
//
// # A policy and the roles that hold it
//
// A spored managed policy is in use while anything holds it that this
// teardown does not remove first. The roles it does are the plan's roles
// that list the policy (DependsOn, so footprint.Execute re-checks the policy
// after them) and have it attached now, read at their re-check: report mode
// excuses their attachments, and reap mode removes them. IAM's attachment
// count lags a removal, so in reap mode the policy's re-check notes the count
// before the first of them went and re-reads it, a bounded while, until it is
// that less the roles removed (describePolicy).
//
// # The shared role
//
// spored-instance-role is shared by every launch in the account, and a user
// may have added to it. So its delete (deleteSharedRole) changes nothing
// unless all of this holds, read right before the first change:
//
//   - it is in no instance profile. The plan's profiles go before their role
//     (each DependsOn it), so a profile that still holds it is one this
//     teardown does not remove: in use, refused, nothing changed.
//   - it carries no inline policy but the ones spawn's setup of the role
//     writes (pkg/aws.IsSporedRoleInlinePolicyName), and has no managed
//     policy attached but the ones that setup attaches
//     (pkg/aws.IsSporedRoleManagedPolicyARN: the spored policies at
//     /spore-host/, and AmazonSSMManagedInstanceCore). Those are the
//     policies teardown owns. Any other is refused with its name, nothing
//     changed: remove or detach it, or delete the role by hand. That
//     includes the inline policies a launch naming the role with --iam-role
//     writes, and a managed policy it names with --iam-managed-policies:
//     what that launch's user asked for is not teardown's to take.
//
// spored-instance-profile is refused with it, at its re-check and its delete
// (sharedPairKept), so that the profile is not deleted from under a role that
// is kept. Then the role's delete deletes its inline policies, detaches its
// managed ones and deletes the role. A managed policy is only detached, never
// deleted here: a spored one is the plan's own row, re-checked after the role
// and judged on its own tags (one tagged spore-host:permanent=true is kept),
// and the SSM one is AWS's. The re-check (describeRole) makes the same
// checks, so report mode shows the refusal too; there a profile counts as
// removed when its own re-check in this teardown passed.
package teardown

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/spore-host/libs/footprint"

	spawnaws "github.com/spore-host/spawn/pkg/aws"
	"github.com/spore-host/spawn/pkg/bucketsweep"
	"github.com/spore-host/spawn/pkg/egressproxy/deploy"
	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/instancerole"
	"github.com/spore-host/spawn/pkg/keypairsweep"
	"github.com/spore-host/spawn/pkg/poolqueue"
	"github.com/spore-host/spawn/pkg/taskproto"
)

// ErrInUse is wrapped by every refusal InUse makes: Describe's of a resource
// it finds in use, and Delete's.
var ErrInUse = errors.New("in use")

// InUse is the refusal of a resource that is in use, and why: a
// *footprint.RefusalError, so footprint.Execute records the step refused,
// with the reason "in use: <why>" (after "at the re-check: " or "at the
// delete: "), and not failed; and skips everything it depends on. It wraps
// ErrInUse. pkg/lastmilespawn's re-check of the reaper's residue refuses
// with it too.
func InUse(why string) error {
	return &footprint.RefusalError{Reason: footprint.ReasonInUse + ": " + why, Err: ErrInUse}
}

// Options configures New.
type Options struct {
	// Account is the account the plan is for: the expected owner of every
	// bucket, and the account every ARN must name.
	Account string
	// Now is the clock; default time.Now.
	Now func() time.Time
	// RoleReferences are the deferred launchers (schedules) that name
	// per-task roles (instancerole.CollectReferences). When they were not
	// collected, no per-task role or profile is deleted.
	RoleReferences instancerole.References
	// Workers returns what poolqueue.WorkersInUseByRegion finds across
	// every enabled region, with InUse.Regions the regions it read.
	// Default: read from the config. It is called for the first re-check
	// that needs it, and again right before each instance profile, role
	// and pool queue is deleted (spawn#1743). An error fails the re-check
	// of every role and instance profile, which any region's worker may
	// use. A pool queue is decided only when its own region is in
	// InUse.Regions (a pool's workers run in its queue's region); otherwise
	// it fails, naming the region (spawn#1735).
	Workers func(ctx context.Context) (poolqueue.InUse, error)
	// Egress bounds the egress-proxy group teardown's waits.
	Egress deploy.DeleteOptions

	// sleep waits between a policy's re-reads (policySettle); default a
	// timer that ctx can end. Tests set it.
	sleep func(ctx context.Context, d time.Duration) error
}

// New returns spawn's Deleter over cfg's credentials: one per type in
// footprintspawn.DeletableTypes.
func New(cfg aws.Config, opts Options) footprint.ByType {
	d := buildDeleter(cfg, opts)
	return footprint.ByType{
		fs.TypeInstance:        typed{d, d.describeInstance, d.deleteInstance},
		fs.TypeVolume:          typed{d, d.describeVolume, d.deleteVolume},
		fs.TypeSecurityGroup:   typed{d, d.describeSecurityGroup, d.deleteSecurityGroup},
		fs.TypePlacementGroup:  typed{d, d.describePlacementGroup, d.deletePlacementGroup},
		fs.TypeKeyPair:         typed{d, d.describeKeyPair, d.deleteKeyPair},
		fs.TypeEIP:             typed{d, d.describeEIP, d.deleteEIP},
		fs.TypeInstanceProfile: typed{d, d.describeProfile, d.deleteProfile},
		fs.TypeRole:            typed{d, d.describeRole, d.deleteRole},
		fs.TypeManagedPolicy:   typed{d, d.describePolicy, d.deletePolicy},
		fs.TypeBucket:          typed{d, d.describeBucket, d.deleteBucket},
		fs.TypeQueue:           typed{d, d.describeQueue, d.deleteQueue},
	}
}

// NewAccountIdle is New for the reaper's account-idle sweep in reap mode
// (spawn#1657): every type New deletes, but an instance or a volume. Their
// Describe re-reads them as New's does; their Delete refuses (keepInstance,
// keepVolume), making no AWS call.
//
// A detached volume may hold a user's data, so the reaper never deletes one
// (it plans spawn's volumes as user data, which the guard keeps); `spawn
// teardown` does, when a user asks. An instance in any state but terminated
// is in use, so New's delete of one is never reached from a plan either;
// leaving it out keeps a terminate, and the Elastic IP calls behind it, out
// of what this Deleter can reach. As NewReportOnly says of the deletes, the
// IAM coverage of a program follows its call graph (internal/iamcoverage):
// the reaper's role is held to grant no ec2:DeleteVolume,
// ec2:TerminateInstances or ec2:DisassociateAddress for its teardown.
func NewAccountIdle(cfg aws.Config, opts Options) footprint.ByType {
	d := buildDeleter(cfg, opts)
	return footprint.ByType{
		fs.TypeInstance:        typed{d, d.describeInstance, keepInstance},
		fs.TypeVolume:          typed{d, d.describeVolume, keepVolume},
		fs.TypeSecurityGroup:   typed{d, d.describeSecurityGroup, d.deleteSecurityGroup},
		fs.TypePlacementGroup:  typed{d, d.describePlacementGroup, d.deletePlacementGroup},
		fs.TypeKeyPair:         typed{d, d.describeKeyPair, d.deleteKeyPair},
		fs.TypeEIP:             typed{d, d.describeEIP, d.deleteEIP},
		fs.TypeInstanceProfile: typed{d, d.describeProfile, d.deleteProfile},
		fs.TypeRole:            typed{d, d.describeRole, d.deleteRole},
		fs.TypeManagedPolicy:   typed{d, d.describePolicy, d.deletePolicy},
		fs.TypeBucket:          typed{d, d.describeBucket, d.deleteBucket},
		fs.TypeQueue:           typed{d, d.describeQueue, d.deleteQueue},
	}
}

// KeepVolumeReason is why NewAccountIdle keeps a volume, and why the reaper
// plans one as user data: the guard's reason for user data, then this.
const KeepVolumeReason = "the reaper never deletes a volume: a detached volume may hold your data; delete it by hand, or with `spawn teardown`"

func keepInstance(_ context.Context, _ footprint.Resource, _ seen) error {
	return footprint.Refuse("the reaper never terminates an instance; `spawn teardown` or `spawn terminate` does")
}

func keepVolume(_ context.Context, _ footprint.Resource, _ seen) error {
	return footprint.Refuse(KeepVolumeReason)
}

// ErrReportOnly is what a report-only Deleter's Delete returns: it was built
// to re-check a plan, never to carry one out.
var ErrReportOnly = errors.New("report-only deleter: nothing is deleted")

// NewReportOnly is New without the deletes, for the reaper's account-idle
// sweep in report mode (spawn#1654): Describe re-reads every resource exactly
// as New's does, and Delete refuses with ErrReportOnly, making no AWS call.
//
// It is a separate constructor, not New with a flag, so that no delete is
// reachable from a caller that only reports. The IAM coverage of a program is
// derived from its call graph (internal/iamcoverage), and that graph counts a
// method value as callable wherever it is created: New creates every
// d.deleteX, so a program that calls New is held to grant every delete. This
// function never names one, so a report-mode sweep cannot delete through
// it even through a bug. The reaper calls NewAccountIdle for its reap mode
// (spawn#1657), and builds it only then; its role holds those deletes.
func NewReportOnly(cfg aws.Config, opts Options) footprint.ByType {
	d := buildDeleter(cfg, opts)
	return footprint.ByType{
		fs.TypeInstance:        typed{d, d.describeInstance, refuseDelete},
		fs.TypeVolume:          typed{d, d.describeVolume, refuseDelete},
		fs.TypeSecurityGroup:   typed{d, d.describeSecurityGroup, refuseDelete},
		fs.TypePlacementGroup:  typed{d, d.describePlacementGroup, refuseDelete},
		fs.TypeKeyPair:         typed{d, d.describeKeyPair, refuseDelete},
		fs.TypeEIP:             typed{d, d.describeEIP, refuseDelete},
		fs.TypeInstanceProfile: typed{d, d.describeProfile, refuseDelete},
		fs.TypeRole:            typed{d, d.describeRole, refuseDelete},
		fs.TypeManagedPolicy:   typed{d, d.describePolicy, refuseDelete},
		fs.TypeBucket:          typed{d, d.describeBucket, refuseDelete},
		fs.TypeQueue:           typed{d, d.describeQueue, refuseDelete},
	}
}

func refuseDelete(_ context.Context, r footprint.Resource, _ seen) error {
	return fmt.Errorf("%s: %w", r.ARN, ErrReportOnly)
}

func buildDeleter(cfg aws.Config, opts Options) *deleter {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	d := &deleter{cfg: cfg, opts: opts, client: spawnaws.NewClientFromConfig(cfg), seen: map[string]seen{},
		releasing: map[string][]string{}, removed: map[string][]string{}, before: map[string]int32{},
		profilesPassed: map[string]bool{}, profilesDeleted: map[string]bool{}}
	if d.opts.Workers == nil {
		d.opts.Workers = d.defaultWorkers
	}
	if d.opts.sleep == nil {
		d.opts.sleep = sleep
	}
	return d
}

// sleep waits d, or until ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// seen is what the last Describe of a resource found, for its Delete.
type seen struct {
	inUse string
	mr    spawnaws.ManagedResource
	// orphan: a per-task profile whose role is gone, which the orphan rule
	// allows deleting (orphanInUse).
	orphan   bool
	queueURL string
	vpcID    string
	// holds are, for a role, the policies it holds (deleter.holds).
	holds []string
}

type deleter struct {
	cfg    aws.Config
	opts   Options
	client *spawnaws.Client

	mu   sync.Mutex
	seen map[string]seen
	// The roles that hold a policy (the package documentation's "A policy
	// and the roles that hold it"), each with the policies it holds: those
	// it has attached, read at its re-check, that its plan lists.
	//
	// releasing are the roles the last re-check found not in use and that
	// no Delete has been called for since. Only report mode leaves one here
	// when its policies are re-checked: footprint.Execute orders every role
	// before the policies it lists, and skips them unless it is removed.
	releasing map[string][]string
	// removed are the roles this teardown has deleted (or found gone at the
	// delete), as their re-check found them.
	removed map[string][]string
	// before is each held policy's attachment count, read at the re-check
	// of the first role that holds it: before this teardown removed any.
	before map[string]int32
	// The instance profiles, by name, whose re-check passed in this
	// teardown (in report mode, the ones it would delete), and those it
	// deleted (or found gone at the delete): the shared role's ("The
	// shared role").
	profilesPassed, profilesDeleted map[string]bool

	// The workers as last read: for the first re-check that needs them,
	// and again by each delete that rests on them (rereadWorkers). A mutex
	// rather than a sync.Once: the IAM inventory's call graph
	// (internal/iamcoverage) cannot tell one Once.Do closure from another,
	// and a closure here made every command look as if it read every
	// region's instances.
	workersMu   sync.Mutex
	workersRead bool
	workers     poolqueue.InUse
	workersErr  error
}

// typed adapts one type's describe and delete to footprint.Deleter. describe
// returns the live resource and what Delete needs; typed records it, sets the
// live class to active when it is in use, and refuses it then (InUse; the
// package documentation's "Nothing in use is deleted").
type typed struct {
	d        *deleter
	describe func(ctx context.Context, r footprint.Resource) (footprint.Resource, seen, error)
	del      func(ctx context.Context, r footprint.Resource, s seen) error
}

func (t typed) Describe(ctx context.Context, r footprint.Resource) (footprint.Resource, error) {
	if err := t.d.checkAccount(r); err != nil {
		return footprint.Resource{}, err
	}
	live, s, err := t.describe(ctx, r)
	if err != nil {
		return footprint.Resource{}, err
	}
	if r.Type == fs.TypeRole {
		t.d.mu.Lock()
		if s.inUse == "" {
			t.d.releasing[r.ARN] = s.holds
		} else {
			delete(t.d.releasing, r.ARN)
		}
		t.d.mu.Unlock()
	}
	if s.inUse != "" {
		if live.Class == "" {
			live.Class = footprint.ClassActive
		}
		return live, InUse(s.inUse)
	}
	// Ownership from what the account says now, by the footprint's own
	// rule: a resource that has since gained another tool's tag, or that
	// carries another tool's name, is not spawn's to delete.
	name := live.Name
	if name == "" {
		name = r.Name
	}
	live.Ownership = fs.OwnershipOf(name, live.Tags)
	t.d.mu.Lock()
	t.d.seen[r.ARN] = s
	if r.Type == fs.TypeInstanceProfile {
		t.d.profilesPassed[r.Name] = true
	}
	t.d.mu.Unlock()
	return live, nil
}

func (t typed) Delete(ctx context.Context, r footprint.Resource) error {
	t.d.mu.Lock()
	s, ok := t.d.seen[r.ARN]
	delete(t.d.seen, r.ARN)
	// Removed or not, it no longer releases its policies at their re-check:
	// if it goes, removed has them; if not, they are skipped.
	holds, releasing := t.d.releasing[r.ARN]
	delete(t.d.releasing, r.ARN)
	t.d.mu.Unlock()
	switch {
	case !ok:
		return fmt.Errorf("refusing to delete %s: it was not re-read first", r.ARN)
	case s.inUse != "":
		return InUse(s.inUse)
	}
	err := t.del(ctx, r, s)
	if releasing && (err == nil || errors.Is(err, footprint.ErrNotFound)) {
		t.d.mu.Lock()
		t.d.removed[r.ARN] = holds
		t.d.mu.Unlock()
	}
	return err
}

// checkAccount refuses a resource whose ARN names another account: a plan is
// for one account, and a plan file edited to point elsewhere is not followed.
func (d *deleter) checkAccount(r footprint.Resource) error {
	parts := strings.SplitN(r.ARN, ":", 6)
	if len(parts) < 6 || !strings.HasPrefix(parts[0], "arn") {
		return fmt.Errorf("refusing %q: not an ARN", r.ARN)
	}
	if acct := parts[4]; acct != "" && acct != d.opts.Account {
		return fmt.Errorf("refusing %s: it is in account %s, the plan is for %s", r.ARN, acct, d.opts.Account)
	}
	return nil
}

func (d *deleter) regional(region string) aws.Config {
	c := d.cfg.Copy()
	if region != "" && region != fs.RegionGlobal {
		c.Region = region
	}
	return c
}

func (d *deleter) ec2(r footprint.Resource) *ec2.Client {
	return ec2.NewFromConfig(d.regional(r.Region))
}

func (d *deleter) defaultWorkers(ctx context.Context) (poolqueue.InUse, error) {
	clients, err := poolqueue.NewClients(ctx, d.cfg)
	if err != nil {
		return poolqueue.InUse{}, err
	}
	return poolqueue.WorkersInUseByRegion(ctx, clients.EC2)
}

// workersUnread is the re-check's error when the instances that may use (or
// work) a resource could not all be read: err from liveWorkers. It names the
// regions that could not be read, when it knows them.
func workersUnread(err error, what string) error {
	var ur poolqueue.UnreadableRegions
	if !errors.As(err, &ur) {
		return fmt.Errorf("the instances that may %s could not all be read: %w", what, err)
	}
	there := "there"
	if len(ur) > 1 {
		there = "in one of them"
	}
	return &readError{msg: fmt.Sprintf("%s; a worker %s may %s", ur.Describe(), there, what), err: err}
}

// errRegionNotRead is wrapped when the workers read did not cover a pool
// queue's region.
var errRegionNotRead = errors.New("the workers read did not cover the region")

// readError is a failed read the re-check reports in its own words, and
// unwraps to the read's error.
type readError struct {
	msg string
	err error
}

func (e *readError) Error() string { return e.msg }
func (e *readError) Unwrap() error { return e.err }

// liveWorkers is opts.Workers as last read, for a re-check: read the first
// time one needs it, and read again by every delete that rests on it
// (rereadWorkers). It may be older than the step re-checked, which is why
// those deletes read again.
func (d *deleter) liveWorkers(ctx context.Context) (poolqueue.InUse, error) {
	d.workersMu.Lock()
	defer d.workersMu.Unlock()
	if !d.workersRead {
		d.workers, d.workersErr = d.opts.Workers(ctx)
		d.workersRead = true
	}
	return d.workers, d.workersErr
}

// rereadWorkers reads opts.Workers now, for the check right before an
// instance profile, a role or a pool queue is deleted (spawn#1743), and
// keeps what it read for the re-checks that follow, which liveWorkers
// would otherwise answer from an older read.
func (d *deleter) rereadWorkers(ctx context.Context) (poolqueue.InUse, error) {
	d.workersMu.Lock()
	defer d.workersMu.Unlock()
	d.workers, d.workersErr = d.opts.Workers(ctx)
	d.workersRead = true
	return d.workers, d.workersErr
}

func idOf(arn string) string { return arn[strings.LastIndex(arn, "/")+1:] }

func errCode(err error, codes ...string) bool {
	if err == nil {
		return false
	}
	for _, c := range codes {
		if strings.Contains(err.Error(), c) {
			return true
		}
	}
	return false
}

func notFound(what string) error { return fmt.Errorf("%s: %w", what, footprint.ErrNotFound) }

func tagMap(ts []ec2types.Tag) map[string]string {
	m := make(map[string]string, len(ts))
	for _, t := range ts {
		m[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	return m
}

// liveStates are the instance states in which an instance holds what it uses.
var liveStates = []string{"pending", "running", "shutting-down", "stopping", "stopped"}

func isLive(state string) bool {
	for _, s := range liveStates {
		if s == state {
			return true
		}
	}
	return false
}

// --- EC2 ---------------------------------------------------------------------

func (d *deleter) describeInstance(ctx context.Context, r footprint.Resource) (footprint.Resource, seen, error) {
	id := idOf(r.ARN)
	out, err := d.ec2(r).DescribeInstances(ctx, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: []string{id}}},
	})
	if err != nil {
		return r, seen{}, err
	}
	var insts []ec2types.Instance
	for _, rv := range out.Reservations {
		insts = append(insts, rv.Instances...)
	}
	if len(insts) > 0 {
		inst := insts[0]
		state := ""
		if inst.State != nil {
			state = string(inst.State.Name)
		}
		if state != "terminated" {
			s := seen{mr: spawnaws.ManagedResource{Service: "ec2", ResourceType: "instance", ID: id, Region: r.Region, State: state}}
			if isLive(state) {
				s.inUse = "instance is " + state
			}
			return footprint.Resource{Tags: tagMap(inst.Tags)}, s, nil
		}
	}
	return r, seen{}, notFound("instance " + id)
}

// deleteInstance terminates an instance its re-check found not live (no
// state of liveStates); a live one is refused before this is called.
func (d *deleter) deleteInstance(ctx context.Context, r footprint.Resource, s seen) error {
	if isLive(s.mr.State) {
		return InUse("instance is " + s.mr.State)
	}
	err := d.client.Terminate(ctx, d.regional(r.Region).Region, s.mr.ID)
	if errCode(err, "InvalidInstanceID.NotFound") {
		return notFound("instance " + s.mr.ID)
	}
	return err
}

func (d *deleter) describeVolume(ctx context.Context, r footprint.Resource) (footprint.Resource, seen, error) {
	id := idOf(r.ARN)
	out, err := d.ec2(r).DescribeVolumes(ctx, &ec2.DescribeVolumesInput{
		Filters: []ec2types.Filter{{Name: aws.String("volume-id"), Values: []string{id}}},
	})
	if err != nil {
		return r, seen{}, err
	}
	if len(out.Volumes) > 0 {
		v := out.Volumes[0]
		s := seen{mr: spawnaws.ManagedResource{Service: "ec2", ResourceType: "volume", ID: id, Region: r.Region, State: string(v.State)}}
		if v.State != ec2types.VolumeStateAvailable {
			s.inUse = "volume is " + string(v.State)
		}
		return footprint.Resource{Tags: tagMap(v.Tags)}, s, nil
	}
	return r, seen{}, notFound("volume " + id)
}

func (d *deleter) deleteVolume(ctx context.Context, r footprint.Resource, s seen) error {
	_, err := d.ec2(r).DeleteVolume(ctx, &ec2.DeleteVolumeInput{VolumeId: aws.String(s.mr.ID)})
	switch {
	case errCode(err, "InvalidVolume.NotFound"):
		return notFound("volume " + s.mr.ID)
	case errCode(err, "VolumeInUse"):
		return InUse("EC2 reports it attached")
	}
	return err
}

// Egress proxy groups (pkg/egressproxy/deploy): their rules name each other,
// so they are deleted together by the egress proxy's own teardown.
func isEgressGroup(name string) bool {
	return strings.HasPrefix(name, "spawn-egress-proxy-") || strings.HasPrefix(name, "spawn-egress-clients-")
}

func (d *deleter) describeSecurityGroup(ctx context.Context, r footprint.Resource) (footprint.Resource, seen, error) {
	id := idOf(r.ARN)
	ec := d.ec2(r)
	out, err := ec.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{
		Filters: []ec2types.Filter{{Name: aws.String("group-id"), Values: []string{id}}},
	})
	if err != nil {
		return r, seen{}, err
	}
	if len(out.SecurityGroups) == 0 {
		return r, seen{}, notFound("security group " + id)
	}
	g := out.SecurityGroups[0]
	s := seen{vpcID: aws.ToString(g.VpcId), mr: spawnaws.ManagedResource{Service: "ec2", ResourceType: "security-group", ID: id, Region: r.Region}}
	live := footprint.Resource{Name: aws.ToString(g.GroupName), Tags: tagMap(g.Tags)}
	if live.Name == "default" {
		s.inUse = "a VPC's default group"
		return live, s, nil
	}
	nis, err := ec.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{
		Filters: []ec2types.Filter{{Name: aws.String("group-id"), Values: []string{id}}},
	})
	if err != nil {
		return r, seen{}, fmt.Errorf("its network interfaces could not be read: %w", err)
	}
	if len(nis.NetworkInterfaces) > 0 {
		s.inUse = fmt.Sprintf("on %d network interface(s)", len(nis.NetworkInterfaces))
	}
	if s.inUse == "" && isEgressGroup(live.Name) {
		// Delete's own refusal, made at the re-check: the proxy's group
		// names the clients group, which no network interface need carry
		// while the proxy runs. Not knowing is a failure, not a refusal.
		why, err := egressProxyThere(ctx, ec, s.vpcID)
		if err != nil {
			return r, seen{}, err
		}
		s.inUse = why
	}
	return live, s, nil
}

// egressProxyThere is why vpcID's egress proxy keeps its groups, or "": an
// instance tagged as its proxy that the egress proxy's own teardown would
// have to end, wait for or refuse (deploy.PlanDelete), as deleteSecurityGroup
// refuses at the delete. An error when the proxies could not be read.
func egressProxyThere(ctx context.Context, ec *ec2.Client, vpcID string) (string, error) {
	inv, err := deploy.Inventory(ctx, ec, vpcID, deploy.Want{})
	if err != nil {
		return "", fmt.Errorf("the VPC's egress proxy could not be read: %w", err)
	}
	for _, v := range inv {
		if v.VPCID != vpcID {
			continue
		}
		if p := deploy.PlanDelete(v); len(p.Terminate)+len(p.Await)+len(p.Refused) > 0 {
			return "the VPC's egress proxy is still there", nil
		}
	}
	return "", nil
}

func (d *deleter) deleteSecurityGroup(ctx context.Context, r footprint.Resource, s seen) error {
	if !isEgressGroup(r.Name) {
		_, err := d.ec2(r).DeleteSecurityGroup(ctx, &ec2.DeleteSecurityGroupInput{GroupId: aws.String(s.mr.ID)})
		switch {
		case errCode(err, "InvalidGroup.NotFound"):
			return notFound("security group " + s.mr.ID)
		case errCode(err, "DependencyViolation"):
			return InUse("EC2 reports a dependency on it")
		}
		return err
	}
	ec := d.ec2(r)
	inv, err := deploy.Inventory(ctx, ec, s.vpcID, deploy.Want{})
	if err != nil {
		return err
	}
	for _, v := range inv {
		if v.VPCID != s.vpcID {
			continue
		}
		plan := deploy.PlanDelete(v)
		if len(plan.Terminate)+len(plan.Await)+len(plan.Refused) > 0 {
			return InUse("the VPC's egress proxy is still there")
		}
		_, err := deploy.Delete(ctx, deploy.Deps{EC2: ec}, plan, d.opts.Egress)
		return err
	}
	// The inventory found nothing of this VPC's: the group is already gone.
	return notFound("security group " + idOf(r.ARN))
}

func (d *deleter) describePlacementGroup(ctx context.Context, r footprint.Resource) (footprint.Resource, seen, error) {
	ec := d.ec2(r)
	out, err := ec.DescribePlacementGroups(ctx, &ec2.DescribePlacementGroupsInput{GroupNames: []string{r.Name}})
	if errCode(err, "InvalidPlacementGroup.Unknown") {
		return r, seen{}, notFound("placement group " + r.Name)
	}
	if err != nil {
		return r, seen{}, err
	}
	if len(out.PlacementGroups) == 0 {
		return r, seen{}, notFound("placement group " + r.Name)
	}
	s := seen{mr: spawnaws.ManagedResource{Service: "ec2", ResourceType: "placement-group", ID: r.Name, Region: r.Region}}
	insts, err := ec.DescribeInstances(ctx, &ec2.DescribeInstancesInput{Filters: []ec2types.Filter{
		{Name: aws.String("placement-group-name"), Values: []string{r.Name}},
		{Name: aws.String("instance-state-name"), Values: liveStates},
	}})
	if err != nil {
		return r, seen{}, fmt.Errorf("its instances could not be read: %w", err)
	}
	for _, rv := range insts.Reservations {
		if len(rv.Instances) > 0 {
			s.inUse = "an instance is in the group"
		}
	}
	return footprint.Resource{Tags: tagMap(out.PlacementGroups[0].Tags)}, s, nil
}

// deletePlacementGroup uses the retrying delete: a teardown commonly follows
// a terminate, and TerminateInstances is asynchronous (#685).
func (d *deleter) deletePlacementGroup(ctx context.Context, r footprint.Resource, s seen) error {
	err := d.client.DeletePlacementGroupWithRetry(ctx, s.mr.ID, d.regional(r.Region).Region)
	if errCode(err, "InvalidPlacementGroup.Unknown") {
		return notFound("placement group " + s.mr.ID)
	}
	return err
}

func (d *deleter) describeKeyPair(ctx context.Context, r footprint.Resource) (footprint.Resource, seen, error) {
	id := idOf(r.ARN)
	out, err := d.ec2(r).DescribeKeyPairs(ctx, &ec2.DescribeKeyPairsInput{
		Filters: []ec2types.Filter{{Name: aws.String("key-pair-id"), Values: []string{id}}},
	})
	if err != nil {
		return r, seen{}, err
	}
	if len(out.KeyPairs) == 0 {
		return r, seen{}, notFound("key pair " + id)
	}
	k := out.KeyPairs[0]
	live := footprint.Resource{Name: aws.ToString(k.KeyName), Tags: tagMap(k.Tags)}
	if !keypairsweep.IsSessionKey(k.Tags) {
		// A workstation key, or one spawn did not import for a session: the
		// user's.
		live.Class = footprint.ClassUserData
	}
	return live, seen{mr: spawnaws.ManagedResource{Service: "ec2", ResourceType: "key-pair", ID: id, Region: r.Region}}, nil
}

// deleteKeyPair deletes a key pair by its id. One that is not a session key
// is classed user data at the re-check, which the guard keeps.
func (d *deleter) deleteKeyPair(ctx context.Context, r footprint.Resource, s seen) error {
	_, err := d.ec2(r).DeleteKeyPair(ctx, &ec2.DeleteKeyPairInput{KeyPairId: aws.String(s.mr.ID)})
	if errCode(err, "InvalidKeyPair.NotFound") {
		return notFound("key pair " + s.mr.ID)
	}
	return err
}

func (d *deleter) describeEIP(ctx context.Context, r footprint.Resource) (footprint.Resource, seen, error) {
	id := idOf(r.ARN)
	ec := d.ec2(r)
	out, err := ec.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{AllocationIds: []string{id}})
	if errCode(err, "InvalidAllocationID.NotFound") {
		return r, seen{}, notFound("Elastic IP " + id)
	}
	if err != nil {
		return r, seen{}, err
	}
	if len(out.Addresses) == 0 {
		return r, seen{}, notFound("Elastic IP " + id)
	}
	a := out.Addresses[0]
	tags := tagMap(a.Tags)
	mr := spawnaws.ManagedResource{Service: "ec2", ResourceType: "address", ID: id, Region: r.Region, Tags: tags,
		PublicIP: aws.ToString(a.PublicIp), AssociationID: aws.ToString(a.AssociationId), State: "unassociated"}
	live := footprint.Resource{Tags: tags}
	s := seen{mr: mr}
	switch {
	case !spawnaws.IsLaunchAddress(mr):
		// Classed as the footprint classes it; whose it is, the ownership
		// re-check says (spawn#1658), and deleteEIP releases only spawn's.
		live.Class = footprint.ClassUserData
	case mr.AssociationID != "":
		s.inUse = "associated with " + aws.ToString(a.InstanceId)
	default:
		inst := tags[spawnaws.ElasticIPInstanceTagKey]
		got, err := ec.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: []string{inst}}},
		})
		if err != nil {
			return r, seen{}, fmt.Errorf("the instance it was allocated for could not be read: %w", err)
		}
		s.mr.LaunchInstanceState = spawnaws.LaunchInstanceGone
		for _, rv := range got.Reservations {
			for _, in := range rv.Instances {
				if in.State != nil {
					s.mr.LaunchInstanceState = string(in.State.Name)
				}
			}
		}
		if isLive(s.mr.LaunchInstanceState) {
			s.inUse = "its instance " + inst + " is " + s.mr.LaunchInstanceState
		}
	}
	return live, s, nil
}

// deleteEIP releases an Elastic IP a launch allocated, once it is orphaned:
// unassociated, its instance terminated or gone (#661). Any other address is
// the user's, and refused: releasing one is irreversible (#262).
func (d *deleter) deleteEIP(ctx context.Context, r footprint.Resource, s seen) error {
	if !spawnaws.IsOrphanedSpawnAddress(s.mr) {
		return footprint.Refuse("not an orphaned Elastic IP a spawn launch allocated: releasing one is irreversible")
	}
	_, err := d.ec2(r).ReleaseAddress(ctx, &ec2.ReleaseAddressInput{AllocationId: aws.String(s.mr.ID)})
	if errCode(err, "InvalidAllocationID.NotFound") {
		return notFound("Elastic IP " + s.mr.ID)
	}
	return err
}

// --- IAM ---------------------------------------------------------------------

func (d *deleter) iam() *iam.Client { return iam.NewFromConfig(d.regional("")) }

// perTaskInUse decides a per-task role (or its same-name profile) with the
// reaper's rule, instancerole.Inspect: why it is kept in use, "" when it may
// go, or the error of a read the rule needed. Schedule references that were
// not collected keep it, as the package documentation says. A pair kept only
// because a launch stamped the profile within the grace, or because its
// stamp is not a time, is refused as left for now (footprint.Refuse, not
// InUse): nothing is seen using it (spawn#1739).
func (d *deleter) perTaskInUse(ctx context.Context, name string, inUse map[string]bool) (string, bool, error) {
	dec, profileExists, err := instancerole.Inspect(ctx, d.iam(), name, inUse, d.opts.RoleReferences, d.opts.Now(), instancerole.Options{LegacyPoolWorkers: true})
	switch {
	case errors.Is(err, instancerole.ErrReferencesNotCollected):
		return "the per-task rule could not be applied: " + err.Error(), profileExists, nil
	case err != nil:
		return "", profileExists, fmt.Errorf("the per-task rule could not be applied: %w", err)
	case dec.Wait || dec.Unproven:
		return "", profileExists, footprint.Refuse(dec.Reason)
	case !dec.Delete:
		return dec.Reason, profileExists, nil
	}
	return "", profileExists, nil
}

func (d *deleter) describeProfile(ctx context.Context, r footprint.Resource) (footprint.Resource, seen, error) {
	got, err := d.iam().GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: aws.String(r.Name)})
	if errCode(err, "NoSuchEntity") {
		return r, seen{}, notFound("instance profile " + r.Name)
	}
	if err != nil {
		return r, seen{}, err
	}
	tags := map[string]string{}
	for _, t := range got.InstanceProfile.Tags {
		tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	s := seen{mr: spawnaws.ManagedResource{Service: "iam", ResourceType: "instance-profile", ID: r.Name}}
	var roles []string
	for _, role := range got.InstanceProfile.Roles {
		roles = append(roles, aws.ToString(role.RoleName))
	}
	u, err := d.liveWorkers(ctx)
	switch {
	case err != nil:
		return r, seen{}, workersUnread(err, "use this profile")
	case u.Profiles[r.Name]:
		s.inUse = "attached to a live instance"
	case r.Name == instancerole.SharedProfileName:
		if s.inUse, err = d.sharedPairKept(ctx, d.iam(), r.Name, roles); err != nil {
			return r, seen{}, err
		}
	case instancerole.IsCandidate(r.Name):
		// A per-task profile goes with its role, by the role's rule. One
		// whose role is gone is not a failed read: it is orphaned, and
		// decided by the orphan rule (spawn#1739).
		why, _, err := d.perTaskInUse(ctx, r.Name, u.Profiles)
		switch {
		case errors.Is(err, instancerole.ErrRoleGone):
			if why, err = d.orphanInUse(ctx, r.Name, u.Profiles); err != nil {
				return r, seen{}, err
			}
			s.orphan = why == ""
		case err != nil:
			return r, seen{}, err
		}
		s.inUse = why
	}
	return footprint.Resource{Tags: tags}, s, nil
}

// orphanInUse decides a per-task profile whose same-name role is gone by the
// orphan rule (instancerole.InspectOrphan, spawn#1739), against inUse, the
// profiles live instances hold: why it is kept in use, or "" when it may go.
// One a launch stamped within the grace is refused as left for now
// (footprint.Refuse, not InUse: nothing uses it, and a later teardown
// deletes it). So is one without the stamp, which an older spawn left, or
// with a stamp that is not a time: nothing is seen using it, but nothing
// shows a launch is not reusing it, so it stays until a launch stamps it, as
// every orphan did before the stamp existed. One whose role exists again is
// refused in use; one gone since is not found.
func (d *deleter) orphanInUse(ctx context.Context, name string, inUse map[string]bool) (string, error) {
	dec, err := instancerole.InspectOrphan(ctx, d.iam(), name, inUse, d.opts.RoleReferences, d.opts.Now())
	switch {
	case errors.Is(err, instancerole.ErrProfileGone):
		return "", notFound("instance profile " + name)
	case errors.Is(err, instancerole.ErrReferencesNotCollected):
		return "the orphan rule could not be applied: " + err.Error(), nil
	case err != nil:
		return "", fmt.Errorf("the orphan rule could not be applied: %w", err)
	case dec.Wait || dec.Unproven:
		return "", footprint.Refuse(dec.Reason)
	case !dec.Delete:
		return dec.Reason, nil
	}
	return "", nil
}

// deleteProfile deletes an instance profile once no live instance holds it,
// by the workers read again right before the delete (rereadWorkers): one
// may have launched with it since its re-check read them. A per-task
// profile's pair is then decided again (pairAtDelete, spawn#1749); one whose
// role has gone since its re-check is orphaned, and goes only by the orphan
// rule (deleteOrphanWith).
func (d *deleter) deleteProfile(ctx context.Context, r footprint.Resource, s seen) error {
	if s.orphan {
		return d.deleteOrphan(ctx, r)
	}
	u, err := d.rereadWorkers(ctx)
	switch {
	case err != nil:
		return workersUnread(err, "use this profile")
	case u.Profiles[r.Name]:
		return InUse("attached to a live instance")
	}
	if instancerole.IsCandidate(r.Name) {
		switch _, err := d.pairAtDelete(ctx, r.Name, u.Profiles); {
		case errors.Is(err, instancerole.ErrRoleGone):
			return d.deleteOrphanWith(ctx, r, u.Profiles)
		case err != nil:
			return err
		}
	}
	err = d.deleteProfileAndRoles(ctx, d.iam(), r.Name)
	if err == nil || errors.Is(err, footprint.ErrNotFound) {
		d.mu.Lock()
		d.profilesDeleted[r.Name] = true
		d.mu.Unlock()
	}
	return err
}

// deleteProfileAndRoles takes every role out of profile name, then deletes
// it. The roles stay: each is its own row of the plan, after the profile.
// Every error is returned, so that a profile left holding a role is not
// reported deleted. The shared profile is refused first, with nothing
// changed, when the shared role in it would be (sharedPairKept). A per-task
// profile is refused as left for now, with nothing changed, when the read
// of it here, the last before its role is taken out, shows a launch's stamp
// the per-task rule keeps it for (instancerole.ProfileStampKeeps): one
// written since pairAtDelete read the profile (spawn#1749).
func (d *deleter) deleteProfileAndRoles(ctx context.Context, ic *iam.Client, name string) error {
	got, err := ic.GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: aws.String(name)})
	switch {
	case errCode(err, "NoSuchEntity"):
		return notFound("instance profile " + name)
	case err != nil:
		return err
	case got.InstanceProfile == nil:
		return errors.New("get instance profile: empty response")
	}
	if instancerole.IsCandidate(name) {
		tags := map[string]string{}
		for _, t := range got.InstanceProfile.Tags {
			tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
		if why, _ := instancerole.ProfileStampKeeps(tags, d.opts.Now()); why != "" {
			return footprint.Refuse(why)
		}
	}
	var roles []string
	for _, role := range got.InstanceProfile.Roles {
		roles = append(roles, aws.ToString(role.RoleName))
	}
	switch why, err := d.sharedPairKept(ctx, ic, name, roles); {
	case err != nil:
		return err
	case why != "":
		return InUse(why)
	}
	for _, role := range got.InstanceProfile.Roles {
		_, err := ic.RemoveRoleFromInstanceProfile(ctx, &iam.RemoveRoleFromInstanceProfileInput{
			InstanceProfileName: aws.String(name), RoleName: role.RoleName,
		})
		if err != nil && !errCode(err, "NoSuchEntity") {
			return fmt.Errorf("taking role %s out of it: %w", aws.ToString(role.RoleName), err)
		}
	}
	_, err = ic.DeleteInstanceProfile(ctx, &iam.DeleteInstanceProfileInput{InstanceProfileName: aws.String(name)})
	switch {
	case errCode(err, "NoSuchEntity"):
		return notFound("instance profile " + name)
	case errCode(err, "DeleteConflict"):
		return InUse("IAM reports a role in it: a launch has put one back")
	}
	return err
}

// deleteOrphan deletes an orphaned per-task profile, once the orphan rule
// allows it again right before the delete (spawn#1739): the instances that
// may hold it, read again now rather than as this teardown first read them,
// and then, closest to the delete, the role and the profile
// (instancerole.InspectOrphan). The delete never takes a role out of the
// profile, so IAM refuses it if a launch has put its role back since
// (instancerole.DeleteOrphan), which is refused in use.
func (d *deleter) deleteOrphan(ctx context.Context, r footprint.Resource) error {
	u, err := d.rereadWorkers(ctx)
	switch {
	case err != nil:
		return workersUnread(err, "use this profile")
	case u.Profiles[r.Name]:
		return InUse("attached to a live instance")
	}
	return d.deleteOrphanWith(ctx, r, u.Profiles)
}

// deleteOrphanWith is deleteOrphan once the instances have been read again:
// inUse are the profiles they hold. The orphan rule is applied to the role
// and the profile as they are read now, and IAM's DeleteConflict refuses the
// delete of a profile a launch has put its role back in.
func (d *deleter) deleteOrphanWith(ctx context.Context, r footprint.Resource, inUse map[string]bool) error {
	why, err := d.orphanInUse(ctx, r.Name, inUse)
	switch {
	case err != nil:
		return err
	case why != "":
		return InUse(why)
	}
	err = instancerole.DeleteOrphan(ctx, d.iam(), r.Name)
	switch {
	case errors.Is(err, instancerole.ErrProfileGone):
		return notFound("instance profile " + r.Name)
	case errors.Is(err, instancerole.ErrProfileHoldsRole):
		return InUse(instancerole.ErrProfileHoldsRole.Error() + ": a launch with the same policies is reusing it")
	}
	return err
}

func (d *deleter) describeRole(ctx context.Context, r footprint.Resource) (footprint.Resource, seen, error) {
	ic := d.iam()
	got, err := ic.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(r.Name)})
	if errCode(err, "NoSuchEntity") {
		return r, seen{}, notFound("role " + r.Name)
	}
	if err != nil {
		return r, seen{}, err
	}
	tags := map[string]string{}
	for _, t := range got.Role.Tags {
		tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	s := seen{mr: spawnaws.ManagedResource{Service: "iam", ResourceType: "role", ID: r.Name}}
	u, err := d.liveWorkers(ctx)
	if err != nil {
		return r, seen{}, workersUnread(err, "use this role")
	}
	var profiles []string
	switch s.inUse, profiles, err = roleHeld(ctx, ic, r.Name, u); {
	case err != nil:
		return r, seen{}, err
	case s.inUse != "":
		return footprint.Resource{Tags: tags}, s, nil
	}
	if r.Name == instancerole.SharedRoleName {
		// The shared role's delete refuses these; so does its re-check.
		if s.inUse = d.profileKept(profiles, "", d.profilesPassed); s.inUse != "" {
			return footprint.Resource{Tags: tags}, s, nil
		}
		if _, _, err := sharedRoleOwned(ctx, ic, r.Name); err != nil {
			return r, seen{}, err
		}
	}
	if instancerole.IsCandidate(r.Name) {
		if s.inUse, _, err = d.perTaskInUse(ctx, r.Name, u.Profiles); err != nil {
			return r, seen{}, err
		}
	}
	if s.inUse == "" {
		if s.holds, err = d.holds(ctx, ic, r); err != nil {
			return r, seen{}, err
		}
	}
	return footprint.Resource{Tags: tags}, s, nil
}

// holds are the policies role r has attached now that its plan lists, so
// that footprint.Execute re-checks them after it. For each that no role
// re-checked before r holds, it notes the policy's attachment count: the
// count before this teardown removes any role that holds it.
func (d *deleter) holds(ctx context.Context, ic *iam.Client, r footprint.Resource) ([]string, error) {
	var held []string
	p := iam.NewListAttachedRolePoliciesPaginator(ic, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String(r.Name)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("the policies attached to role %s could not be read: %w", r.Name, err)
		}
		for _, ap := range page.AttachedPolicies {
			if arn := aws.ToString(ap.PolicyArn); slices.Contains(r.DependsOn, arn) {
				held = append(held, arn)
			}
		}
	}
	out := held[:0]
	for _, arn := range held {
		d.mu.Lock()
		_, noted := d.before[arn]
		d.mu.Unlock()
		if !noted {
			got, err := ic.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(arn)})
			switch {
			case errCode(err, "NoSuchEntity"):
				continue // gone since the list: it holds nothing
			case err != nil:
				return nil, fmt.Errorf("policy %s, attached to role %s, could not be read: %w", arn, r.Name, err)
			}
			d.mu.Lock()
			d.before[arn] = aws.ToInt32(got.Policy.AttachmentCount)
			d.mu.Unlock()
		}
		out = append(out, arn)
	}
	return out, nil
}

// roleHeld is why a live instance in u holds role name, through one of the
// instance profiles IAM lists it in now, or "" when none does; and the names
// of those profiles.
func roleHeld(ctx context.Context, ic *iam.Client, name string, u poolqueue.InUse) (string, []string, error) {
	var names []string
	p := iam.NewListInstanceProfilesForRolePaginator(ic, &iam.ListInstanceProfilesForRoleInput{RoleName: aws.String(name)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		switch {
		case errCode(err, "NoSuchEntity"):
			return "", nil, notFound("role " + name)
		case err != nil:
			return "", nil, fmt.Errorf("its instance profiles could not be read: %w", err)
		}
		for _, prof := range page.InstanceProfiles {
			names = append(names, aws.ToString(prof.InstanceProfileName))
		}
	}
	for _, n := range names {
		if u.Profiles[n] {
			return "its instance profile " + n + " is attached to a live instance", names, nil
		}
	}
	return "", names, nil
}

// profileKept is why the shared role is in use through profiles, the
// instance profiles IAM lists it in: one other than self that removed does
// not name, "" when there is none. removed are the profiles this teardown
// removes first (at the role's re-check, those whose own re-check passed; at
// its delete, none: by then every profile of the plan that held it is
// deleted). self is the profile asking, at its own re-check and delete.
func (d *deleter) profileKept(profiles []string, self string, removed map[string]bool) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, n := range profiles {
		switch {
		case n == self, removed[n]:
		case d.profilesDeleted[n]:
			return "IAM still lists it in instance profile " + n + ", which this teardown deleted"
		default:
			return "in instance profile " + n + ", which this teardown does not remove"
		}
	}
	return ""
}

// sharedRoleOwned are the shared role's inline policy names and attached
// managed policy ARNs, when teardown owns every one: the ones spawn's setup
// of the role writes and attaches (spawnaws.IsSporedRoleInlinePolicyName,
// spawnaws.IsSporedRoleManagedPolicyARN). It refuses the role
// (footprint.Refuse) when it carries any other: a user's, which deleting the
// role would delete, or detaching would take from whatever else uses the
// role. The refusal names every such policy (foreignPoliciesRefusal,
// spawn#1837), so that whoever clears them clears them all at once rather
// than one per plan.
func sharedRoleOwned(ctx context.Context, ic *iam.Client, name string) (inline, attached []string, err error) {
	if inline, err = inlinePolicies(ctx, ic, name); err != nil {
		return nil, nil, err
	}
	var foreignInline, foreignManaged []string
	for _, n := range inline {
		if !spawnaws.IsSporedRoleInlinePolicyName(n) {
			foreignInline = append(foreignInline, n)
		}
	}
	p := iam.NewListAttachedRolePoliciesPaginator(ic, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String(name)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		switch {
		case errCode(err, "NoSuchEntity"):
			return nil, nil, notFound("role " + name)
		case err != nil && len(foreignInline) > 0:
			// Refused whatever is attached: say what is known.
			return nil, nil, foreignPoliciesRefusal(foreignInline, nil)
		case err != nil:
			return nil, nil, fmt.Errorf("the policies attached to it could not be read: %w", err)
		}
		for _, ap := range page.AttachedPolicies {
			arn := aws.ToString(ap.PolicyArn)
			if !spawnaws.IsSporedRoleManagedPolicyARN(arn) {
				foreignManaged = append(foreignManaged, arn)
				continue
			}
			attached = append(attached, arn)
		}
	}
	if len(foreignInline) > 0 || len(foreignManaged) > 0 {
		return nil, nil, foreignPoliciesRefusal(foreignInline, foreignManaged)
	}
	return inline, attached, nil
}

// maxNamedPolicies is how many foreign policies of each kind a refusal
// names before it counts the rest.
const maxNamedPolicies = 8

// foreignPoliciesRefusal is the refusal of a shared role that carries the
// inline policies inline and has the managed policies managed attached,
// none of which teardown owns: each named, up to maxNamedPolicies of a
// kind, with how many more there are.
func foreignPoliciesRefusal(inline, managed []string) error {
	var has []string
	if len(inline) > 0 {
		has = append(has, "carries inline "+policyNoun(len(inline))+" "+namedList(inline))
	}
	if len(managed) > 0 {
		has = append(has, "has managed "+policyNoun(len(managed))+" "+namedList(managed)+" attached")
	}
	it := "it"
	if len(inline)+len(managed) > 1 {
		it = "them"
	}
	verb := "remove"
	switch {
	case len(inline) > 0 && len(managed) > 0:
		verb = "remove and detach"
	case len(managed) > 0:
		verb = "detach"
	}
	return footprint.Refuse(fmt.Sprintf("it %s, which teardown does not own: %s %s, or delete the role by hand",
		strings.Join(has, " and "), verb, it))
}

func policyNoun(n int) string {
	if n == 1 {
		return "policy"
	}
	return "policies"
}

// namedList is names as "a", "a and b" or "a, b and c", with no more than
// maxNamedPolicies named: past that, "a, b, … and 3 more".
func namedList(names []string) string {
	shown, more := names, 0
	if len(names) > maxNamedPolicies {
		shown, more = names[:maxNamedPolicies], len(names)-maxNamedPolicies
	}
	switch {
	case more > 0:
		return strings.Join(shown, ", ") + fmt.Sprintf(" and %d more", more)
	case len(shown) == 1:
		return shown[0]
	default:
		return strings.Join(shown[:len(shown)-1], ", ") + " and " + shown[len(shown)-1]
	}
}

// sharedPairKept refuses the shared profile, at its re-check and its
// delete, when the shared role in it would be refused (deleteSharedRole):
// the role is in another profile this teardown does not remove (in use), or
// carries a policy teardown does not own (sharedRoleOwned). The pair stays
// together: the profile is not deleted from under a role that is kept.
func (d *deleter) sharedPairKept(ctx context.Context, ic *iam.Client, profile string, roles []string) (string, error) {
	if profile != instancerole.SharedProfileName || !slices.Contains(roles, instancerole.SharedRoleName) {
		return "", nil
	}
	role := instancerole.SharedRoleName
	_, profiles, err := roleHeld(ctx, ic, role, poolqueue.InUse{})
	if errors.Is(err, footprint.ErrNotFound) {
		return "", nil // gone since the profile was read: nothing to keep together
	}
	if err != nil {
		return "", fmt.Errorf("its role %s: %w", role, err)
	}
	if why := d.profileKept(profiles, profile, nil); why != "" {
		return "its role " + role + ": " + why, nil
	}
	if _, _, err := sharedRoleOwned(ctx, ic, role); err != nil {
		var refusal *footprint.RefusalError
		if errors.As(err, &refusal) {
			return "", footprint.Refuse("its role " + role + ": " + refusal.Reason)
		}
		return "", fmt.Errorf("its role %s: %w", role, err)
	}
	return "", nil
}

// inlinePolicies are the names of role name's inline policies.
func inlinePolicies(ctx context.Context, ic *iam.Client, name string) ([]string, error) {
	var names []string
	p := iam.NewListRolePoliciesPaginator(ic, &iam.ListRolePoliciesInput{RoleName: aws.String(name)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		switch {
		case errCode(err, "NoSuchEntity"):
			return nil, notFound("role " + name)
		case err != nil:
			return nil, fmt.Errorf("its inline policies could not be read: %w", err)
		}
		names = append(names, page.PolicyNames...)
	}
	return names, nil
}

// deleteSharedRole deletes spored-instance-role as the package
// documentation's "The shared role" says: every read first, refusing with
// nothing changed; then its inline policies, its managed policies detached
// (never deleted), and the role, all of them teardown's (sharedRoleOwned).
// profiles are the instance profiles IAM lists it in, read by the caller
// right before.
func (d *deleter) deleteSharedRole(ctx context.Context, ic *iam.Client, name string, profiles []string) error {
	if why := d.profileKept(profiles, "", nil); why != "" {
		return InUse(why)
	}
	inline, attached, err := sharedRoleOwned(ctx, ic, name)
	if err != nil {
		return err
	}
	for _, n := range inline {
		_, err := ic.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: aws.String(name), PolicyName: aws.String(n)})
		if err != nil && !errCode(err, "NoSuchEntity") {
			return fmt.Errorf("deleting its inline policy %s: %w", n, err)
		}
	}
	for _, arn := range attached {
		_, err := ic.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: aws.String(name), PolicyArn: aws.String(arn)})
		if err != nil && !errCode(err, "NoSuchEntity") {
			return fmt.Errorf("detaching %s: %w", arn, err)
		}
	}
	_, err = ic.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String(name)})
	switch {
	case errCode(err, "NoSuchEntity"):
		return notFound("role " + name)
	case errCode(err, "DeleteConflict"):
		return InUse("IAM refuses to delete it: a launch has given it a profile or a policy since it was read")
	}
	return err
}

// pairAtDelete applies the per-task rule (perTaskInUse) to role and profile
// name again, right before the pair is deleted (spawn#1749), against inUse,
// the profiles live instances hold as read again for the delete. A launch
// reusing an old pair changes neither's age, and its instance is not up
// yet: only its spawn:last-launch stamp on the profile shows it, and it may
// have written that since the re-check. instancerole.Inspect reads the role
// and then the profile, as the orphan path reads them right before its
// delete (instancerole.InspectOrphan), so the profile, whose stamp is all a
// launch reusing the pair writes before its instance runs, is read after
// the role.
//
// It returns whether the profile exists now (for instancerole.Delete), and
// nil when the pair may go. A stamp now within the grace, or no longer a
// time, is refused as left for now (footprint.Refuse); anything else the
// rule keeps the pair for is refused in use (InUse). A read it could not
// make is its error, which wraps instancerole.ErrRoleGone when the role is
// gone.
func (d *deleter) pairAtDelete(ctx context.Context, name string, inUse map[string]bool) (bool, error) {
	why, profileExists, err := d.perTaskInUse(ctx, name, inUse)
	switch {
	case err != nil:
		return profileExists, err
	case why != "":
		return profileExists, InUse(why)
	}
	return profileExists, nil
}

// deleteRole deletes a role once no live instance holds it, by the workers
// read again right before the delete (rereadWorkers) and the instance
// profiles IAM lists it in then: one may have launched with it since its
// re-check read them. A per-task role is held by its same-name profile too
// (instancerole.Inspect's rule), in or out of it, and its pair is decided
// again (pairAtDelete, spawn#1749): instancerole.Delete deletes the profile
// with it when the profile exists then.
func (d *deleter) deleteRole(ctx context.Context, r footprint.Resource, _ seen) error {
	ic := d.iam()
	u, err := d.rereadWorkers(ctx)
	if err != nil {
		return workersUnread(err, "use this role")
	}
	why, profiles, err := roleHeld(ctx, ic, r.Name, u)
	switch {
	case err != nil:
		return err
	case why == "" && instancerole.IsCandidate(r.Name) && u.Profiles[r.Name]:
		why = "its instance profile " + r.Name + " is attached to a live instance"
	}
	if why != "" {
		return InUse(why)
	}
	switch {
	case instancerole.IsCandidate(r.Name):
		profileExists, err := d.pairAtDelete(ctx, r.Name, u.Profiles)
		switch {
		case errors.Is(err, instancerole.ErrRoleGone):
			return notFound("role " + r.Name)
		case err != nil:
			return err
		}
		return instancerole.Delete(ctx, ic, r.Name, profileExists)
	case r.Name == instancerole.SharedRoleName:
		return d.deleteSharedRole(ctx, ic, r.Name, profiles)
	}
	// fs.Patterns name no other role.
	return fmt.Errorf("refusing to delete role %s: neither a per-task role nor %s", r.Name, instancerole.SharedRoleName)
}

// policySettle are the waits between a policy's re-reads while IAM may still
// count the attachment of a role this teardown removed (describePolicy): IAM
// is eventually consistent, and its count lags a removal by seconds.
var policySettle = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second}

func (d *deleter) describePolicy(ctx context.Context, r footprint.Resource) (footprint.Resource, seen, error) {
	ic := d.iam()
	read := func() (*iam.GetPolicyOutput, error) {
		got, err := ic.GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(r.ARN)})
		if errCode(err, "NoSuchEntity") {
			return nil, notFound("policy " + r.ARN)
		}
		return got, err
	}
	got, err := read()
	if err != nil {
		return r, seen{}, err
	}
	releasing, removed, before := d.holders(r.ARN)
	attached, boundary := aws.ToInt32(got.Policy.AttachmentCount), aws.ToInt32(got.Policy.PermissionsBoundaryUsageCount)
	// Once IAM stops counting the roles this teardown removed, the count is
	// what it was before they went, less them.
	settled := max(before-removed, 0)
	waited := time.Duration(0)
	for i := 0; removed > 0 && boundary == 0 && attached > settled && i < len(policySettle); i++ {
		if err := d.opts.sleep(ctx, policySettle[i]); err != nil {
			return r, seen{}, err
		}
		waited += policySettle[i]
		if got, err = read(); err != nil {
			return r, seen{}, err
		}
		attached, boundary = aws.ToInt32(got.Policy.AttachmentCount), aws.ToInt32(got.Policy.PermissionsBoundaryUsageCount)
	}
	tags := map[string]string{}
	for _, t := range got.Policy.Tags {
		tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
	}
	var s seen
	switch outside := attached - min(releasing, attached); {
	case boundary > 0:
		s.inUse = fmt.Sprintf("the permissions boundary of %d user(s) or role(s)", boundary)
	case removed > 0 && attached > settled:
		// Still counting a role this teardown removed, or attached to
		// something since: which, IAM's count cannot tell.
		return r, seen{}, fmt.Errorf("IAM still counts %d attachment(s) of %s after %v, not the %d it should once the %d role(s) this teardown removed drop off",
			attached, r.Name, waited, settled, removed)
	case outside > 0:
		s.inUse = fmt.Sprintf("attached to %d user(s), group(s) or role(s) this teardown does not remove first", outside)
	}
	return footprint.Resource{Name: aws.ToString(got.Policy.PolicyName), Tags: tags}, s, nil
}

// holders are, of the roles that hold policy: how many are releasing (in
// report mode, the roles it would remove first, whose attachments go with
// them), how many this teardown removed, and the policy's attachment count
// before it removed any.
func (d *deleter) holders(policy string) (releasing, removed, before int32) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, held := range d.releasing {
		if slices.Contains(held, policy) {
			releasing++
		}
	}
	for _, held := range d.removed {
		if slices.Contains(held, policy) {
			removed++
		}
	}
	return releasing, removed, d.before[policy]
}

func (d *deleter) deletePolicy(ctx context.Context, r footprint.Resource, _ seen) error {
	if !strings.HasSuffix(r.ARN, ":policy"+instancerole.SporedPolicyPath+r.Name) || !instancerole.IsSporedPolicyName(r.Name) {
		return fmt.Errorf("refusing to delete %s: not a spored managed policy at %s", r.ARN, instancerole.SporedPolicyPath)
	}
	_, err := d.iam().DeletePolicy(ctx, &iam.DeletePolicyInput{PolicyArn: aws.String(r.ARN)})
	switch {
	case errCode(err, "NoSuchEntity"):
		return notFound("policy " + r.ARN)
	case errCode(err, "DeleteConflict"):
		return InUse("IAM reports it attached")
	}
	return err
}

// --- S3 ----------------------------------------------------------------------

func bucketKind(name string) (bucketsweep.Kind, bool) {
	switch {
	case strings.HasPrefix(name, taskproto.StagingBucketPrefix):
		return bucketsweep.KindStaging, true
	case strings.HasPrefix(name, "spawn-results-"):
		return bucketsweep.KindResults, true
	}
	return "", false
}

func (d *deleter) describeBucket(ctx context.Context, r footprint.Resource) (footprint.Resource, seen, error) {
	sc := s3.NewFromConfig(d.regional(r.Region))
	out, err := sc.GetBucketTagging(ctx, &s3.GetBucketTaggingInput{Bucket: aws.String(r.Name), ExpectedBucketOwner: aws.String(d.opts.Account)})
	tags := map[string]string{}
	switch {
	case errCode(err, "NoSuchBucket"):
		return r, seen{}, notFound("bucket " + r.Name)
	case errCode(err, "NoSuchTagSet"):
	case err != nil:
		return r, seen{}, err
	default:
		for _, t := range out.TagSet {
			tags[aws.ToString(t.Key)] = aws.ToString(t.Value)
		}
	}
	live := footprint.Resource{Tags: tags}
	if _, ok := bucketKind(r.Name); !ok {
		live.Class = footprint.ClassUserData
	}
	return live, seen{}, nil
}

func (d *deleter) deleteBucket(ctx context.Context, r footprint.Resource, _ seen) error {
	kind, ok := bucketKind(r.Name)
	if !ok {
		return fmt.Errorf("refusing to delete bucket %s: not spawn's staging or results bucket", r.Name)
	}
	res := bucketsweep.Sweep(ctx, bucketsweep.ClientsFor(d.cfg)(r.Region), bucketsweep.Bucket{Name: r.Name, Region: r.Region, Kind: kind},
		bucketsweep.Options{Account: d.opts.Account, Now: d.opts.Now(), Writes: true, Delete: true})
	switch res.Action {
	case bucketsweep.Deleted:
		return nil
	case bucketsweep.Absent:
		return notFound("bucket " + r.Name)
	case bucketsweep.InUse:
		return InUse(res.Reason)
	case bucketsweep.Stamped, bucketsweep.Waiting:
		// Left for now, not failed (#1742): nothing is wrong, and a later
		// teardown deletes it.
		return footprint.Refuse(fmt.Sprintf("kept %s: empty, but not yet for the %s grace (%s since %s); a later teardown deletes it",
			r.Name, bucketsweep.Grace, bucketsweep.EmptySinceTagKey, res.EmptySince.Format(time.RFC3339)))
	case bucketsweep.Failed:
		return fmt.Errorf("bucket %s: %s: %w", r.Name, res.Reason, res.Err)
	}
	return fmt.Errorf("kept %s: %s (%s)", r.Name, res.Action, res.Reason)
}

// --- SQS ---------------------------------------------------------------------

func (d *deleter) describeQueue(ctx context.Context, r footprint.Resource) (footprint.Resource, seen, error) {
	qc := sqs.NewFromConfig(d.regional(r.Region))
	url, err := qc.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String(r.Name), QueueOwnerAWSAccountId: aws.String(d.opts.Account)})
	if errCode(err, "QueueDoesNotExist", "NonExistentQueue") {
		return r, seen{}, notFound("queue " + r.Name)
	}
	if err != nil {
		return r, seen{}, err
	}
	s := seen{queueURL: aws.ToString(url.QueueUrl)}
	tg, err := qc.ListQueueTags(ctx, &sqs.ListQueueTagsInput{QueueUrl: url.QueueUrl})
	if err != nil {
		return r, seen{}, err
	}
	tags := tg.Tags
	if tags == nil {
		tags = map[string]string{}
	}
	attrs, err := qc.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{QueueUrl: url.QueueUrl, AttributeNames: []sqstypes.QueueAttributeName{sqstypes.QueueAttributeNameAll}})
	if err != nil {
		return r, seen{}, err
	}
	f := poolqueue.Facts{Name: r.Name, Tags: tags, CountsKnown: true}
	for _, n := range []sqstypes.QueueAttributeName{
		sqstypes.QueueAttributeNameApproximateNumberOfMessages,
		sqstypes.QueueAttributeNameApproximateNumberOfMessagesNotVisible,
		sqstypes.QueueAttributeNameApproximateNumberOfMessagesDelayed,
	} {
		c, ok := poolqueue.Count(attrs.Attributes, n)
		f.CountsKnown = f.CountsKnown && ok
		f.Messages += c
	}
	if v, ok := poolqueue.Count(attrs.Attributes, sqstypes.QueueAttributeNameCreatedTimestamp); ok {
		f.Created = time.Unix(int64(v), 0)
	}
	u, err := d.liveWorkers(ctx)
	if err := queueWorkersRead(r, u, err); err != nil {
		return r, seen{}, err
	}
	if id, ok := poolqueue.RunID(r.Name); ok {
		f.InUse = u.Holds(id)
	}
	if ok, why := poolqueue.Decide(f, d.opts.Now()); !ok {
		s.inUse = why
	}
	return footprint.Resource{Tags: tags}, s, nil
}

// queueWorkersRead is the error of a workers read (u, err) that cannot
// decide pool queue r, or nil. A pool's workers run in its queue's region
// (spawn pool), so once that region was read the queue is decided from it,
// whatever other regions could not be read.
func queueWorkersRead(r footprint.Resource, u poolqueue.InUse, err error) error {
	var unread poolqueue.UnreadableRegions
	switch {
	case errors.As(err, &unread) && unread[r.Region] != nil:
		return workersUnread(poolqueue.UnreadableRegions{r.Region: unread[r.Region]}, "work this queue")
	case err != nil && !errors.As(err, &unread):
		return workersUnread(err, "work this queue")
	case !u.Regions[r.Region]:
		// Neither read nor unreadable: the read never covered the region.
		return &readError{msg: r.Region + " was not read; a worker there may work this queue", err: errRegionNotRead}
	}
	return nil
}

// deleteQueue deletes a pool queue once no live instance works it, by the
// workers read again right before the delete (rereadWorkers): a pool may
// have started workers on it since its re-check read them.
func (d *deleter) deleteQueue(ctx context.Context, r footprint.Resource, s seen) error {
	u, err := d.rereadWorkers(ctx)
	if err := queueWorkersRead(r, u, err); err != nil {
		return err
	}
	if id, ok := poolqueue.RunID(r.Name); ok && u.Holds(id) {
		return InUse(poolqueue.KeepInUse)
	}
	_, err = sqs.NewFromConfig(d.regional(r.Region)).DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: aws.String(s.queueURL)})
	if errCode(err, "QueueDoesNotExist", "NonExistentQueue") {
		return notFound("queue " + r.Name)
	}
	return err
}
