package lastmilespawn

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	schedulertypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"
	"github.com/spore-host/libs/footprint"
	"github.com/spore-host/libs/tags"
	"github.com/spore-host/libs/tags/iamtags"
	"github.com/spore-host/libs/tags/schedulertags"

	fs "github.com/spore-host/spawn/pkg/footprintspawn"
	"github.com/spore-host/spawn/pkg/reaperdeploy"
	"github.com/spore-host/spawn/pkg/teardown"
)

// TypeScheduleGroup is the footprint type of an EventBridge Scheduler
// schedule group.
const TypeScheduleGroup = "AWS::Scheduler::ScheduleGroup"

// Residue is spawn's residue in account: what the self-hosted reaper's
// self-removal (spawn#1655) leaves once its one-shot jobs have deleted the
// reaper's function, role and log group. That is the role the jobs ran as
// (reaperdeploy.TeardownInvokeRoleName, account-wide, made by `spawn reaper
// deploy`) and, in each region, the schedule group they ran from
// (reaperdeploy.TeardownScheduleGroup). Each group depends on the role, so a
// group that still holds a job keeps the role too.
//
// It is exactly what `spawn reaper teardown` removes beyond the reaper itself
// (reaperdeploy.Deployer.Teardown: the group, then the role's one inline
// policy and the role), and ResidueDeleter deletes it with the same calls.
// Nothing else the self-removal plan names is left for "the CLI": its jobs
// delete the function, the reaper's role and the log group, and the reaper
// removes its artifact bucket, rules and invoke permissions itself.
//
// libs/lastmile judges them removable only once no spawn lifecycle item is
// left in any scope, so regions must be every region spawn can have used.
// The spore-host-lifecycle tables are not here: they are the suite's, and
// lastmile reports (and in reap mode closes) each empty one itself
// (CloseTableIfEmpty re-checks every tool's items under its sentinel).
func Residue(account string, regions []string) []footprint.Resource {
	managed := func() map[string]string { return map[string]string{tags.ManagedBy: string(fs.Tool)} }
	role := reaperdeploy.TeardownInvokeRoleARN(account)
	out := []footprint.Resource{{
		ARN: role, Type: fs.TypeRole, Region: fs.RegionGlobal, Name: reaperdeploy.TeardownInvokeRoleName,
		Ownership: footprint.OwnershipTagged, Class: footprint.ClassResidue, Tags: managed(),
	}}
	for _, r := range regions {
		out = append(out, footprint.Resource{
			ARN: reaperdeploy.TeardownScheduleGroupARN(r, account), Type: TypeScheduleGroup, Region: r,
			Name: reaperdeploy.TeardownScheduleGroup, Ownership: footprint.OwnershipTagged, Class: footprint.ClassResidue,
			DependsOn: []string{role}, Tags: managed(),
		})
	}
	return out
}

// Patterns are spawn's teardown patterns (footprintspawn.Patterns) and the
// residue's two exact names. pkg/teardown has no deleter for either (`spawn
// reaper teardown` removes them), so they are not in footprintspawn.Patterns,
// and only the last mile's plans, re-checked by ResidueChecker and deleted by
// ResidueDeleter, use them.
func Patterns() []footprint.NamePattern {
	return append(append([]footprint.NamePattern(nil), fs.Patterns...),
		footprint.MustPattern(fs.TypeRole, regexp.QuoteMeta(reaperdeploy.TeardownInvokeRoleName)),
		footprint.MustPattern(TypeScheduleGroup, regexp.QuoteMeta(reaperdeploy.TeardownScheduleGroup)),
	)
}

// IAMAPI are the IAM reads ResidueChecker makes. *iam.Client satisfies it.
type IAMAPI interface {
	GetRole(ctx context.Context, in *iam.GetRoleInput, optFns ...func(*iam.Options)) (*iam.GetRoleOutput, error)
	ListRolePolicies(ctx context.Context, in *iam.ListRolePoliciesInput, optFns ...func(*iam.Options)) (*iam.ListRolePoliciesOutput, error)
	ListAttachedRolePolicies(ctx context.Context, in *iam.ListAttachedRolePoliciesInput, optFns ...func(*iam.Options)) (*iam.ListAttachedRolePoliciesOutput, error)
}

// SchedulerAPI are the Scheduler reads ResidueChecker makes.
// *scheduler.Client satisfies it.
type SchedulerAPI interface {
	GetScheduleGroup(ctx context.Context, in *scheduler.GetScheduleGroupInput, optFns ...func(*scheduler.Options)) (*scheduler.GetScheduleGroupOutput, error)
	ListTagsForResource(ctx context.Context, in *scheduler.ListTagsForResourceInput, optFns ...func(*scheduler.Options)) (*scheduler.ListTagsForResourceOutput, error)
	ListSchedules(ctx context.Context, in *scheduler.ListSchedulesInput, optFns ...func(*scheduler.Options)) (*scheduler.ListSchedulesOutput, error)
}

// LambdaAPI is the Lambda read ResidueChecker makes: whether the self-hosted
// reaper's function is deployed in a region. *lambda.Client satisfies it.
type LambdaAPI interface {
	GetFunction(ctx context.Context, in *lambda.GetFunctionInput, optFns ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error)
}

// ResidueChecker re-reads the residue from the account, as a Deleter's
// Describe does: an error wrapping footprint.ErrNotFound when it is gone, and
// teardown.InUse's refusal (a footprint.RefusalError wrapping
// teardown.ErrInUse) when it is in use, which footprint.Execute records
// refused, not failed. It reads only these few resources, never a whole
// footprint.
//
// What keeps it, mirroring the self-removal plan's own "kept while" rules
// (pkg/reaperdeploy selfremoval.go, lambda/ttl-reaper selfremoval.go): the
// one-shot jobs run in a region's group, as the invoke role, and delete the
// reaper's function (+2 min), empty and delete its role (+4, +5 min; kept
// while another region's reaper shares it) and its log group (+15 min). So:
//
//   - a region's group is in use while it holds a job, and while the
//     reaper's function in its region exists: that reaper's self-removal
//     creates the group and its jobs (reaperdeploy.CreateOneShots), and
//     deleting the group would delete the jobs with it;
//   - the invoke role is in use while the reaper's role exists (the jobs
//     that remove it run as the invoke role, and a deployed reaper passes
//     it to them), while the reaper's function exists in any of Regions
//     (`spawn reaper deploy` makes the invoke role, never the
//     self-removal), and while any of Regions' groups holds a job (the log
//     group's runs last, at +15 min, after the reaper's role is gone);
//     every group also depends on it in Residue's plan, so a group in use
//     keeps it there too;
//   - the invoke role is kept, not deleted, while it holds any policy but
//     its own inline one (reaperdeploy.TeardownInvokePolicyName): `spawn
//     reaper teardown` removes exactly that one before the role, and a role
//     someone attached more to is not taken apart.
//
// A read it cannot make is an error, never in use and never gone, so the
// step fails, and lastmile claims nothing on it.
type ResidueChecker struct {
	Account string
	// Regions are every region the reaper's function may be deployed in:
	// the account's enabled regions, the regions Residue was given.
	Regions   []string
	IAM       IAMAPI
	Scheduler func(region string) SchedulerAPI
	Lambda    func(region string) LambdaAPI

	iamLatch    Latch
	schedLatch  Latch
	lambdaLatch Latch
}

// NewResidueChecker is a ResidueChecker over cfg's credentials, regions
// being the account's enabled regions.
func NewResidueChecker(cfg aws.Config, account string, regions []string) *ResidueChecker {
	return &ResidueChecker{
		Account:     account,
		Regions:     append([]string(nil), regions...),
		iamLatch:    Latch{What: "IAM read"},
		schedLatch:  Latch{What: "Scheduler read"},
		lambdaLatch: Latch{What: "Lambda read"},
		IAM:         iam.NewFromConfig(cfg),
		Scheduler: func(region string) SchedulerAPI {
			c := cfg.Copy()
			c.Region = region
			return scheduler.NewFromConfig(c)
		},
		Lambda: func(region string) LambdaAPI {
			c := cfg.Copy()
			c.Region = region
			return lambda.NewFromConfig(c)
		},
	}
}

// Owns reports whether r is one of the residue's resources (by its ARN and
// type), which Describe re-checks.
func (c *ResidueChecker) Owns(r footprint.Resource) bool {
	switch r.Type {
	case fs.TypeRole:
		return r.ARN == reaperdeploy.TeardownInvokeRoleARN(c.Account)
	case TypeScheduleGroup:
		return r.Region != "" && r.ARN == reaperdeploy.TeardownScheduleGroupARN(r.Region, c.Account)
	}
	return false
}

// checkAccount refuses to read or touch anything in spore.host's infra
// account (footprintspawn.InfraAccountID, the guard `spawn teardown --mode
// reap` applies), or in an account it was not given: whatever the residue's
// tags say there, it is not litter.
func checkAccount(account string) error {
	switch account {
	case "":
		return errors.New("refusing: the account is not known")
	case fs.InfraAccountID:
		return fmt.Errorf("refusing: %s is spore.host's infra account, where the last mile never deletes anything", account)
	}
	return nil
}

// Describe re-reads r, one of the residue's resources.
func (c *ResidueChecker) Describe(ctx context.Context, r footprint.Resource) (footprint.Resource, error) {
	if err := checkAccount(c.Account); err != nil {
		return footprint.Resource{}, err
	}
	switch {
	case !c.Owns(r):
		return footprint.Resource{}, fmt.Errorf("%s is not the reaper's teardown residue", r.ARN)
	case r.Type == fs.TypeRole:
		return c.describeRole(ctx, r)
	}
	return c.describeGroup(ctx, r)
}

func (c *ResidueChecker) describeRole(ctx context.Context, r footprint.Resource) (footprint.Resource, error) {
	if c.IAM == nil {
		return footprint.Resource{}, errors.New("no IAM client")
	}
	if err := c.iamLatch.Err(); err != nil {
		return footprint.Resource{}, err
	}
	name := aws.String(reaperdeploy.TeardownInvokeRoleName)
	out, err := c.IAM.GetRole(ctx, &iam.GetRoleInput{RoleName: name})
	var nse *iamtypes.NoSuchEntityException
	switch {
	case errors.As(err, &nse):
		return footprint.Resource{}, fmt.Errorf("%s: %w", r.ARN, footprint.ErrNotFound)
	case err != nil:
		c.iamLatch.Note(err)
		return footprint.Resource{}, fmt.Errorf("read role %s: %w", reaperdeploy.TeardownInvokeRoleName, err)
	}
	var t map[string]string
	if out != nil && out.Role != nil {
		t = iamtags.ToMap(out.Role.Tags)
	}
	inUse := func(why string) (footprint.Resource, error) {
		return residueLive(r, t, c.Account, why), teardown.InUse(why)
	}

	// The jobs that remove the reaper's own role run as this one, so it is
	// in use while that role is there: a reaper still deployed, or a
	// self-removal that has not finished.
	_, err = c.IAM.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(reaperdeploy.RoleName)})
	switch {
	case err == nil:
		return inUse(fmt.Sprintf("the self-hosted reaper's role %s still exists, and the jobs that remove it run as this role "+
			"('spawn reaper teardown' removes both)", reaperdeploy.RoleName))
	case !errors.As(err, &nse):
		c.iamLatch.Note(err)
		return footprint.Resource{}, fmt.Errorf("read role %s: %w", reaperdeploy.RoleName, err)
	}

	// Only its own inline policy: the delete removes exactly that one, as
	// `spawn reaper teardown` does, and never takes apart a role someone
	// attached more to.
	if foreign, err := c.foreignPolicies(ctx, name); err != nil {
		return footprint.Resource{}, err
	} else if foreign != "" {
		return residueLive(r, t, c.Account, ""), footprint.Refuse("it holds " + foreign + ", which spawn did not put there; " +
			"'spawn reaper teardown' removes it with the role, or remove it by hand")
	}

	// A reaper deployed anywhere passes this role to its self-removal jobs,
	// and a job left in any region's group runs as it. Read here, not left
	// to the groups' plan steps (each depends on the role): a resumed
	// teardown of the global scope plans the role from the footprint, with
	// no group in its plan.
	if uses, err := c.regionsInUse(ctx); err != nil {
		return footprint.Resource{}, err
	} else if len(uses) > 0 {
		return inUse("the self-hosted reaper's self-removal runs as this role, and it is still needed: " + strings.Join(uses, "; "))
	}
	return residueLive(r, t, c.Account, ""), nil
}

// foreignPolicies describes the policies on the invoke role other than its
// own inline one, or "" when it holds none.
func (c *ResidueChecker) foreignPolicies(ctx context.Context, role *string) (string, error) {
	inline, err := c.IAM.ListRolePolicies(ctx, &iam.ListRolePoliciesInput{RoleName: role})
	if err != nil {
		c.iamLatch.Note(err)
		return "", fmt.Errorf("list the inline policies of role %s: %w", reaperdeploy.TeardownInvokeRoleName, err)
	}
	var other []string
	for _, p := range inline.PolicyNames {
		if p != reaperdeploy.TeardownInvokePolicyName {
			other = append(other, "the inline policy "+p)
		}
	}
	if inline.IsTruncated {
		other = append(other, "more inline policies than one page lists")
	}
	attached, err := c.IAM.ListAttachedRolePolicies(ctx, &iam.ListAttachedRolePoliciesInput{RoleName: role})
	if err != nil {
		c.iamLatch.Note(err)
		return "", fmt.Errorf("list the managed policies attached to role %s: %w", reaperdeploy.TeardownInvokeRoleName, err)
	}
	for _, p := range attached.AttachedPolicies {
		other = append(other, "the managed policy "+aws.ToString(p.PolicyArn))
	}
	if attached.IsTruncated {
		other = append(other, "more managed policies than one page lists")
	}
	return strings.Join(other, ", "), nil
}

// regionsInUse says, for each region of c.Regions where the invoke role is
// still needed, why ("" for none), sorted by region: the self-hosted
// reaper's function is deployed there, or the region's group still holds a
// self-removal job. The first region is asked alone, so a caller without a
// grant costs one refused request (Latch); the rest at once, a few at a
// time, to keep inside the last mile's budget.
func (c *ResidueChecker) regionsInUse(ctx context.Context) ([]string, error) {
	if len(c.Regions) == 0 {
		return nil, errors.New("no regions to look for the self-hosted reaper in")
	}
	// Each region's answer has its own slot: no slice is appended to from
	// more than one goroutine.
	whys := make([]string, len(c.Regions))
	errs := make([]error, len(c.Regions))
	if whys[0], errs[0] = c.regionInUse(ctx, c.Regions[0]); errs[0] != nil {
		return nil, errs[0]
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for i := 1; i < len(c.Regions); i++ {
		wg.Add(1)
		slots <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-slots }()
			whys[i], errs[i] = c.regionInUse(ctx, c.Regions[i])
		}(i)
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	var uses []string
	for _, why := range whys {
		if why != "" {
			uses = append(uses, why)
		}
	}
	sort.Strings(uses)
	return uses, nil
}

// regionInUse says why region still needs the invoke role, or "": the
// reaper's function is deployed there (its self-removal would run as the
// role), or the region's group holds a job (one that runs as it).
func (c *ResidueChecker) regionInUse(ctx context.Context, region string) (string, error) {
	there, err := c.reaperFunctionIn(ctx, region)
	switch {
	case err != nil:
		return "", err
	case there:
		return fmt.Sprintf("%s: the self-hosted reaper's function %s is deployed there", region, reaperdeploy.FunctionName), nil
	}
	job, err := c.groupJob(ctx, region)
	switch {
	case err != nil:
		return "", err
	case job != "":
		return fmt.Sprintf("%s: schedule group %s still holds the self-removal job %s", region, reaperdeploy.TeardownScheduleGroup, job), nil
	}
	return "", nil
}

// groupJob is the name of a job in region's schedule group, or "" when it
// holds none or is not there.
func (c *ResidueChecker) groupJob(ctx context.Context, region string) (string, error) {
	if c.Scheduler == nil {
		return "", errors.New("no Scheduler client")
	}
	if err := c.schedLatch.Err(); err != nil {
		return "", err
	}
	api := c.Scheduler(region)
	if api == nil {
		return "", fmt.Errorf("no Scheduler client for %s", region)
	}
	jobs, err := api.ListSchedules(ctx, &scheduler.ListSchedulesInput{GroupName: aws.String(reaperdeploy.TeardownScheduleGroup), MaxResults: aws.Int32(1)})
	var nf *schedulertypes.ResourceNotFoundException
	switch {
	case errors.As(err, &nf):
		return "", nil
	case err != nil:
		c.schedLatch.Note(err)
		return "", fmt.Errorf("list the jobs in schedule group %s in %s: %w", reaperdeploy.TeardownScheduleGroup, region, err)
	case jobs == nil || len(jobs.Schedules) == 0:
		return "", nil
	}
	return aws.ToString(jobs.Schedules[0].Name), nil
}

// reaperFunctionIn reports whether the self-hosted reaper's function is
// deployed in region.
func (c *ResidueChecker) reaperFunctionIn(ctx context.Context, region string) (bool, error) {
	if c.Lambda == nil {
		return false, errors.New("no Lambda client")
	}
	if err := c.lambdaLatch.Err(); err != nil {
		return false, err
	}
	api := c.Lambda(region)
	if api == nil {
		return false, fmt.Errorf("no Lambda client for %s", region)
	}
	_, err := api.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(reaperdeploy.FunctionName)})
	var nf *lambdatypes.ResourceNotFoundException
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &nf):
		return false, nil
	}
	c.lambdaLatch.Note(err)
	return false, fmt.Errorf("read function %s in %s: %w", reaperdeploy.FunctionName, region, err)
}

func (c *ResidueChecker) describeGroup(ctx context.Context, r footprint.Resource) (footprint.Resource, error) {
	if c.Scheduler == nil {
		return footprint.Resource{}, errors.New("no Scheduler client")
	}
	if err := c.schedLatch.Err(); err != nil {
		return footprint.Resource{}, err
	}
	api := c.Scheduler(r.Region)
	name := aws.String(reaperdeploy.TeardownScheduleGroup)
	g, err := api.GetScheduleGroup(ctx, &scheduler.GetScheduleGroupInput{Name: name})
	var nf *schedulertypes.ResourceNotFoundException
	switch {
	case errors.As(err, &nf):
		return footprint.Resource{}, fmt.Errorf("%s: %w", r.ARN, footprint.ErrNotFound)
	case err != nil:
		c.schedLatch.Note(err)
		return footprint.Resource{}, fmt.Errorf("read schedule group %s in %s: %w", reaperdeploy.TeardownScheduleGroup, r.Region, err)
	case g != nil && g.State == schedulertypes.ScheduleGroupStateDeleting:
		// Already going: DeleteScheduleGroup is asynchronous.
		return footprint.Resource{}, fmt.Errorf("%s is being deleted: %w", r.ARN, footprint.ErrNotFound)
	}
	tg, err := api.ListTagsForResource(ctx, &scheduler.ListTagsForResourceInput{ResourceArn: aws.String(r.ARN)})
	if err != nil {
		c.schedLatch.Note(err)
		return footprint.Resource{}, fmt.Errorf("read the tags of schedule group %s in %s: %w", reaperdeploy.TeardownScheduleGroup, r.Region, err)
	}
	t := schedulertags.ToMap(tg.Tags)
	inUse := func(why string) (footprint.Resource, error) {
		return residueLive(r, t, c.Account, why), teardown.InUse(why)
	}
	jobs, err := api.ListSchedules(ctx, &scheduler.ListSchedulesInput{GroupName: name, MaxResults: aws.Int32(1)})
	switch {
	case err != nil:
		c.schedLatch.Note(err)
		return footprint.Resource{}, fmt.Errorf("list the jobs in schedule group %s in %s: %w", reaperdeploy.TeardownScheduleGroup, r.Region, err)
	case len(jobs.Schedules) > 0:
		return inUse("it still holds the reaper's self-removal job " + aws.ToString(jobs.Schedules[0].Name))
	}
	// The reaper in this region creates its self-removal's jobs here, and
	// its function is the first thing they delete.
	there, err := c.reaperFunctionIn(ctx, r.Region)
	switch {
	case err != nil:
		return footprint.Resource{}, err
	case there:
		return inUse(fmt.Sprintf("the self-hosted reaper's function %s is deployed in %s, and its self-removal creates its jobs in this group",
			reaperdeploy.FunctionName, r.Region))
	}
	return residueLive(r, t, c.Account, ""), nil
}

// residueLive is r as the account lists it now: its live tags, the ownership
// they give it, and its class by footprintspawn's own rules (Classify: the
// boundary and the user lifecycle policy, spore-host:role=service,
// spore-host:permanent=true and spore.host's infra account are permanent; in
// use, active; else residue).
func residueLive(r footprint.Resource, t map[string]string, account, inUse string) footprint.Resource {
	live := r
	live.Tags = t
	live.Ownership = fs.OwnershipOf(r.Name, t)
	live.Class, _ = fs.Classify(live, fs.Facts{Account: account, InUse: inUse, Residue: "the self-hosted reaper's teardown residue"})
	return live
}

// ReportOnlyDeleter re-checks a plan as spawn's teardown would and deletes
// nothing: the residue through Residue, everything else through Plan
// (pkg/teardown.NewReportOnly, the deleter the reaper's account-idle sweep
// plans with). Delete always returns ErrReportOnly.
type ReportOnlyDeleter struct {
	Residue *ResidueChecker
	Plan    footprint.Deleter
}

// NewReportOnlyDeleter is ReportOnlyDeleter over cfg's credentials in
// account, regions being its enabled regions. RoleReferences are left
// uncollected (they are in the infra account), so no per-task role or
// profile is ever planned for deletion.
func NewReportOnlyDeleter(cfg aws.Config, account string, regions []string, now func() time.Time) ReportOnlyDeleter {
	return ReportOnlyDeleter{
		Residue: NewResidueChecker(cfg, account, regions),
		Plan:    teardown.NewReportOnly(cfg, teardown.Options{Account: account, Now: now}),
	}
}

// Describe re-reads r.
func (d ReportOnlyDeleter) Describe(ctx context.Context, r footprint.Resource) (footprint.Resource, error) {
	if d.Residue != nil && d.Residue.Owns(r) {
		return d.Residue.Describe(ctx, r)
	}
	if d.Plan == nil {
		return footprint.Resource{}, errors.New("no deleter to re-check with")
	}
	return d.Plan.Describe(ctx, r)
}

// Delete refuses.
func (ReportOnlyDeleter) Delete(context.Context, footprint.Resource) error { return ErrReportOnly }
