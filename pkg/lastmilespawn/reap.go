package lastmilespawn

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	schedulertypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/permission"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/reaperdeploy"
	"github.com/spore-host/spawn/pkg/teardown"
)

// Reap mode's Deleter (spawn#1824). spawn's last mile deletes exactly what
// `spawn reaper teardown` removes beyond the reaper itself, once the
// self-hosted reaper's self-removal has run: the invoke role and each
// region's schedule group (Residue). Nothing else. A resumed teardown is
// finished only when its plan has nothing left to delete (ReapDeleter).

// The not-found codes the probes expect: IAM and EventBridge Scheduler
// authorize a call before they look its resource up, so this answer, to a
// name that cannot exist, means IAM allowed the call (package permission).
const (
	notFoundIAM       = "NoSuchEntity"
	notFoundScheduler = "ResourceNotFoundException"
)

// The service limits on the probe names' length.
const (
	maxRoleName          = 64
	maxScheduleGroupName = 64
)

// IAMDeleteAPI are the IAM calls ResidueDeleter makes: the invoke role's
// inline policy and the role, as reaperdeploy.Deployer.Teardown deletes
// them; and, for CanDelete, the same calls on a role that cannot exist.
// *iam.Client satisfies it.
type IAMDeleteAPI interface {
	DeleteRolePolicy(ctx context.Context, in *iam.DeleteRolePolicyInput, optFns ...func(*iam.Options)) (*iam.DeleteRolePolicyOutput, error)
	DeleteRole(ctx context.Context, in *iam.DeleteRoleInput, optFns ...func(*iam.Options)) (*iam.DeleteRoleOutput, error)
}

// SchedulerDeleteAPI is the Scheduler call ResidueDeleter makes on a
// region's schedule group (and, for CanDelete, on one that cannot exist).
// *scheduler.Client satisfies it.
type SchedulerDeleteAPI interface {
	DeleteScheduleGroup(ctx context.Context, in *scheduler.DeleteScheduleGroupInput, optFns ...func(*scheduler.Options)) (*scheduler.DeleteScheduleGroupOutput, error)
}

// ResidueDeleter deletes the self-hosted reaper's teardown residue
// (Residue), and nothing else: a footprint.Deleter and a footprint.Prober,
// so libs/lastmile can check before it claims the global lease that the
// caller may make every delete (footprint.Finishable).
//
// Describe is Check's re-read (ResidueChecker: gone, in use, or the live
// resource). Delete is idempotent, and a resource already gone is success
// (an error wrapping footprint.ErrNotFound). It refuses, whatever it is
// given:
//
//   - any account but Check.Account, and spore.host's infra account
//     (footprintspawn.InfraAccountID) always;
//   - a resource that is not exactly one of the residue's (Owns: the invoke
//     role's ARN, a region's group ARN), so never the spawn-instance
//     permissions boundary, the user lifecycle policy, or anything else;
//   - one that has not just passed Describe and footprint.Deletable on what
//     it read: tagged spore-host:managed-by=spawn, not
//     spore-host:role=service, not permanent, claimed by no other tool
//     (libs v0.64.0), not in use (the reaper's role or function still
//     there, a self-removal job left, a policy someone else put on the
//     role).
//
// Each Describe that passes allows one Delete of that resource, which
// footprint.Execute makes right after it.
type ResidueDeleter struct {
	Check     *ResidueChecker
	IAM       IAMDeleteAPI
	Scheduler func(region string) SchedulerDeleteAPI

	mu     sync.Mutex
	passed map[string]bool
}

// NewResidueDeleter is a ResidueDeleter over cfg's credentials in account,
// regions being its enabled regions.
func NewResidueDeleter(cfg aws.Config, account string, regions []string) *ResidueDeleter {
	check := NewResidueChecker(cfg, account, regions)
	ic := iam.NewFromConfig(cfg)
	check.IAM = ic
	return &ResidueDeleter{
		Check: check,
		IAM:   ic,
		Scheduler: func(region string) SchedulerDeleteAPI {
			c := cfg.Copy()
			c.Region = region
			return scheduler.NewFromConfig(c)
		},
	}
}

// Owns reports whether r is one of the residue's resources.
func (d *ResidueDeleter) Owns(r footprint.Resource) bool { return d.Check != nil && d.Check.Owns(r) }

// Describe re-reads r (ResidueChecker.Describe), and allows the next Delete
// of it when what it read is deletable.
func (d *ResidueDeleter) Describe(ctx context.Context, r footprint.Resource) (footprint.Resource, error) {
	if d.Check == nil {
		return footprint.Resource{}, errors.New("no residue checker")
	}
	live, err := d.Check.Describe(ctx, r)
	ok := false
	if err == nil {
		ok, _ = footprint.Deletable(live, fs.Tool, Patterns())
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.passed == nil {
		d.passed = map[string]bool{}
	}
	if ok {
		d.passed[r.ARN] = true
	} else {
		delete(d.passed, r.ARN)
	}
	return live, err
}

// guard is every check Delete and CanDelete make before any call.
func (d *ResidueDeleter) guard(r footprint.Resource) error {
	if d.Check == nil {
		return errors.New("no residue checker")
	}
	if err := checkAccount(d.Check.Account); err != nil {
		return err
	}
	switch {
	case !d.Check.Owns(r):
		return fmt.Errorf("refusing %s %s: it is not the self-hosted reaper's teardown residue", r.Type, r.ARN)
	case footprint.IsBoundary(r), fs.IsUserLifecyclePolicy(r):
		return fmt.Errorf("refusing %s: every teardown keeps it", r.ARN)
	}
	return nil
}

// Delete deletes r, one of the residue's resources, once it has just passed
// Describe.
func (d *ResidueDeleter) Delete(ctx context.Context, r footprint.Resource) error {
	if err := d.guard(r); err != nil {
		return err
	}
	d.mu.Lock()
	ok := d.passed[r.ARN]
	delete(d.passed, r.ARN)
	d.mu.Unlock()
	if !ok {
		return fmt.Errorf("refusing %s: it was not re-checked and found deletable just before", r.ARN)
	}
	if r.Type == fs.TypeRole {
		return d.deleteRole(ctx, r)
	}
	return d.deleteGroup(ctx, r)
}

// deleteRole deletes the invoke role as reaperdeploy.Deployer.Teardown does:
// its one inline policy, then the role. Describe refused a role with any
// other policy on it.
func (d *ResidueDeleter) deleteRole(ctx context.Context, r footprint.Resource) error {
	if d.IAM == nil {
		return errors.New("no IAM client")
	}
	name := aws.String(reaperdeploy.TeardownInvokeRoleName)
	_, err := d.IAM.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: name, PolicyName: aws.String(reaperdeploy.TeardownInvokePolicyName)})
	var nse *iamtypes.NoSuchEntityException
	if err != nil && !errors.As(err, &nse) {
		return fmt.Errorf("delete the inline policy %s of role %s: %w", reaperdeploy.TeardownInvokePolicyName, reaperdeploy.TeardownInvokeRoleName, err)
	}
	_, err = d.IAM.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: name})
	switch {
	case errors.As(err, &nse):
		return fmt.Errorf("%s: %w", r.ARN, footprint.ErrNotFound)
	case err != nil:
		return fmt.Errorf("delete role %s: %w", reaperdeploy.TeardownInvokeRoleName, err)
	}
	return nil
}

// deleteGroup deletes r's schedule group, as reaperdeploy.Deployer.Teardown
// does. Describe refused a group that holds a job, and DeleteScheduleGroup
// would delete its jobs with it.
func (d *ResidueDeleter) deleteGroup(ctx context.Context, r footprint.Resource) error {
	api, err := d.schedulerIn(r.Region)
	if err != nil {
		return err
	}
	_, err = api.DeleteScheduleGroup(ctx, &scheduler.DeleteScheduleGroupInput{Name: aws.String(reaperdeploy.TeardownScheduleGroup)})
	var nf *schedulertypes.ResourceNotFoundException
	switch {
	case errors.As(err, &nf):
		return fmt.Errorf("%s: %w", r.ARN, footprint.ErrNotFound)
	case err != nil:
		return fmt.Errorf("delete schedule group %s in %s: %w", reaperdeploy.TeardownScheduleGroup, r.Region, err)
	}
	return nil
}

func (d *ResidueDeleter) schedulerIn(region string) (SchedulerDeleteAPI, error) {
	if d.Scheduler == nil {
		return nil, errors.New("no Scheduler client")
	}
	api := d.Scheduler(region)
	if api == nil {
		return nil, fmt.Errorf("no Scheduler client for %s", region)
	}
	return api, nil
}

// CanDelete checks, changing nothing, that the caller may make every call
// Delete makes on r (footprint.Prober, libs#79): each is sent on a resource
// that cannot exist, named with the real name as its prefix
// (permission.ProbeName), so a grant on spawn's names covers it as it
// covers the real one. nil: every one is allowed; an error wrapping
// permission.ErrDenied: IAM refused one; any other error: it cannot tell.
// What a probe by name cannot see (a grant on the exact name only refuses
// it, a Deny on the exact name or its tags lets it through) is in package
// permission's documentation; the second makes the claim, and the delete
// fails under it, which libs/lastmile gives back within its budget.
func (d *ResidueDeleter) CanDelete(ctx context.Context, r footprint.Resource) error {
	if err := d.guard(r); err != nil {
		return err
	}
	if r.Type == fs.TypeRole {
		if d.IAM == nil {
			return errors.New("no IAM client")
		}
		role := aws.String(permission.ProbeName(reaperdeploy.TeardownInvokeRoleName+"-", maxRoleName))
		if !permission.IsProbeName(aws.ToString(role)) {
			return errors.New("the probe's role name is not a probe name")
		}
		return probes(
			probe{"iam:DeleteRolePolicy", notFoundIAM, func() error {
				_, err := d.IAM.DeleteRolePolicy(ctx, &iam.DeleteRolePolicyInput{RoleName: role, PolicyName: aws.String(reaperdeploy.TeardownInvokePolicyName)})
				return err
			}},
			probe{"iam:DeleteRole", notFoundIAM, func() error {
				_, err := d.IAM.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: role})
				return err
			}},
		)
	}
	api, err := d.schedulerIn(r.Region)
	if err != nil {
		return err
	}
	group := aws.String(permission.ProbeName(reaperdeploy.TeardownScheduleGroup+"-", maxScheduleGroupName))
	if !permission.IsProbeName(aws.ToString(group)) {
		return errors.New("the probe's group name is not a probe name")
	}
	return probes(
		// The real DeleteScheduleGroup: it is also authorized as
		// scheduler:DeleteSchedule on the group's schedules (seen live,
		// libs#79), so only the real call is refused when a caller has
		// one action and not the other.
		probe{"scheduler:DeleteScheduleGroup", notFoundScheduler, func() error {
			_, err := api.DeleteScheduleGroup(ctx, &scheduler.DeleteScheduleGroupInput{Name: group})
			return err
		}},
	)
}

// probe is one call a delete makes, sent on a name that cannot exist.
type probe struct {
	action   string
	notFound string
	do       func() error
}

// probes sends ps in order and stops at the first that was not allowed
// (permission.Classify on its not-found code).
func probes(ps ...probe) error {
	for _, p := range ps {
		if err := permission.Classify(p.do(), p.notFound); err != nil {
			return fmt.Errorf("%s: %w", p.action, err)
		}
	}
	return nil
}

// ErrOnlyResidue is what ReapDeleter answers for anything but the residue,
// to CanDelete and Delete.
var ErrOnlyResidue = errors.New("spawn's last mile deletes only the self-hosted reaper's teardown residue; " +
	"the rest is `spawn teardown --mode reap`'s, or the reaper's account-idle sweep's")

// ReapDeleter is the last mile's Deleter in reap mode: the residue through
// Residue (ResidueDeleter), everything else re-checked through Plan
// (pkg/teardown.NewReportOnly, as in report mode) and never deleted.
//
// For anything but the residue CanDelete answers ErrOnlyResidue, which
// footprint.Finishable reads as "cannot tell", so libs/lastmile claims no
// teardown whose plan has a resource left to delete. A teardown whose holder
// died (`spawn teardown --mode reap` killed part-way, a stale lease) is then
// finished by the last mile only once nothing of its plan is left (each
// step gone, or kept for good): it takes the stale lease over, finishes it,
// and the empty table can be closed. One with anything left is reported, not
// taken: the last mile's plan is the whole scope's footprint at grace 0, not
// the plan the user reviewed, so its deletes stay with `spawn teardown`,
// whose plan is the user's.
type ReapDeleter struct {
	Residue *ResidueDeleter
	Plan    footprint.Deleter
}

// NewReapDeleter is ReapDeleter over cfg's credentials in account, regions
// being its enabled regions. RoleReferences are left uncollected, as for
// NewReportOnlyDeleter.
func NewReapDeleter(cfg aws.Config, account string, regions []string, now func() time.Time) ReapDeleter {
	return ReapDeleter{
		Residue: NewResidueDeleter(cfg, account, regions),
		Plan:    teardown.NewReportOnly(cfg, teardown.Options{Account: account, Now: now}),
	}
}

func (d ReapDeleter) residue(r footprint.Resource) bool { return d.Residue != nil && d.Residue.Owns(r) }

// Describe re-reads r.
func (d ReapDeleter) Describe(ctx context.Context, r footprint.Resource) (footprint.Resource, error) {
	if d.residue(r) {
		return d.Residue.Describe(ctx, r)
	}
	if d.Plan == nil {
		return footprint.Resource{}, errors.New("no deleter to re-check with")
	}
	return d.Plan.Describe(ctx, r)
}

// Delete deletes r if it is the residue, and refuses anything else.
func (d ReapDeleter) Delete(ctx context.Context, r footprint.Resource) error {
	if d.residue(r) {
		return d.Residue.Delete(ctx, r)
	}
	return &footprint.RefusalError{Reason: ErrOnlyResidue.Error(), Err: ErrOnlyResidue}
}

// CanDelete probes the residue's deletes, and answers ErrOnlyResidue for
// anything else.
func (d ReapDeleter) CanDelete(ctx context.Context, r footprint.Resource) error {
	if d.residue(r) {
		return d.Residue.CanDelete(ctx, r)
	}
	return ErrOnlyResidue
}
